package iqlog

import (
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	// destinationRoomWait is how long a log call waits for room in the queues of
	// all destinations together. If one that hangs has used that up, a busy one
	// still gets destinationLeastWait.
	destinationRoomWait  = time.Second
	destinationLeastWait = 100 * time.Millisecond
	// destinationDrainWait is the longest Flush, Close, SetConfig, Panic and
	// Fatal wait for what is queued, for all destinations together.
	destinationDrainWait = 5 * time.Second
)

// destinationErrors reports what goes wrong with one destination, along with
// its place in Config.Destinations.
type destinationErrors struct {
	report func(error)
	index  atomic.Int32
	// full is ErrWriteDropped with that place, made in advance because a stuck
	// destination reports it for every record.
	full atomic.Pointer[error]
}

func (e *destinationErrors) setIndex(index int) {
	e.index.Store(int32(index))
	full := e.named(ErrWriteDropped)
	e.full.Store(&full)
}

func (e *destinationErrors) named(err error) error {
	return destinationError(int(e.index.Load()), err)
}

func (e *destinationErrors) reportDropped() { e.report(*e.full.Load()) }

// destinationError says which entry of Config.Destinations err is about.
func destinationError(index int, err error) error {
	return fmt.Errorf("%w (Destinations[%d])", err, index)
}

// destinationQueue writes the records of one destination from a goroutine of
// its own. It is not an asyncWriter because that one waits for as long as its
// writer takes, and a destination must not be able to stop the program: here,
// every wait has a limit.
type destinationQueue struct {
	destinationErrors
	records chan asyncItem
	// stuck is set when a record found no room in time. If the next ones all
	// waited as well, a program that logs a lot would come to a near halt.
	stuck atomic.Bool
	// timers holds spare *time.Timer values for waitForRoom. Each queue has its
	// own, because a timer made in a testing/synctest bubble panics outside it.
	timers sync.Pool

	writer io.Writer
	// leveled is writer when it takes a record's level along with it.
	leveled levelWriter

	// previous are replaced queues that have the same writer, or may have it.
	// This one starts after them: records stay in order, and the writer never
	// gets two calls at once.
	previous []*destinationQueue

	// markMu is held for reading while a flush mark is sent to records, so that
	// close cannot close the channel under it. Records need no lock, as they
	// come before close.
	markMu  sync.RWMutex
	closing chan struct{} // closed when close begins
	closed  chan struct{} // closed when close is done, which has a time limit
	ended   chan struct{} // closed when the goroutine has ended

	marks atomic.Int32 // flush marks in records
	// overdue is the mark of a flush that ran out of time. It takes the place of
	// a record, so no other is added before it is reached.
	overdue  atomic.Pointer[chan struct{}]
	rejected atomic.Uint64 // records that were never written
	// Only run changes the ones below.
	writing atomic.Int32 // 1 while a record is being written
	sent    atomic.Uint64
	failed  atomic.Uint64
}

func newDestinationQueue(w io.Writer, size int, report func(error)) *destinationQueue {
	leveled, _ := w.(levelWriter)
	return &destinationQueue{
		destinationErrors: destinationErrors{report: report},
		records:           make(chan asyncItem, size), writer: w, leveled: leveled,
		closing: make(chan struct{}), closed: make(chan struct{}), ended: make(chan struct{}),
	}
}

// startAfter makes q wait for those of the replaced outputs that may have its
// writer.
func (q *destinationQueue) startAfter(replaced []destinationOutput) {
	for _, output := range replaced {
		if old, ok := output.(*destinationQueue); ok && old.mayWriteTo(q.writer) {
			q.previous = append(q.previous, old)
		}
	}
}

// writesTo reports whether w is the writer of q. Writers that cannot be
// compared, such as funcs, have to be the same interface value, as they are when
// they come from Logger.Config.
func (q *destinationQueue) writesTo(w io.Writer) bool {
	return sameWriter(q.writer, w) || *interfaceWords(&q.writer) == *interfaceWords(&w)
}

// mayWriteTo is also true where nobody can tell: a func that was made anew for
// each configuration can be the same writer as before.
func (q *destinationQueue) mayWriteTo(w io.Writer) bool {
	return q.writesTo(w) || !reflect.ValueOf(w).Comparable() && reflect.TypeOf(w) == reflect.TypeOf(q.writer)
}

// interfaceWords returns the type and the data pointer that an interface value
// consists of. What the pointer leads to is never modified, so two values with
// equal words are the same.
func interfaceWords(w *io.Writer) *[2]unsafe.Pointer { return (*[2]unsafe.Pointer)(unsafe.Pointer(w)) }

// add reports whether the queue has taken over the buffer of item. wait is for
// a full queue, in which a Fatal or Panic record waits in any case, as it is the
// one that says why the program ended. patience is how long the log call can
// still wait.
func (q *destinationQueue) add(item asyncItem, wait bool, patience *time.Duration) bool {
	select {
	case q.records <- item:
		return true
	default:
	}
	if (item.level.terminal() || wait && !q.stuck.Load()) && q.waitForRoom(item, patience) {
		return true
	}
	q.rejected.Add(1)
	q.reportDropped()
	return false
}

func (q *destinationQueue) waitForRoom(item asyncItem, patience *time.Duration) bool {
	start, limit := time.Now(), max(*patience, destinationLeastWait)
	timer, _ := q.timers.Get().(*time.Timer)
	if timer == nil {
		timer = time.NewTimer(limit)
	} else {
		timer.Reset(limit)
	}
	taken := false
	select {
	case q.records <- item:
		taken = true
	case <-timer.C:
		q.stuck.Store(true)
	}
	timer.Stop()
	q.timers.Put(timer)
	*patience -= time.Since(start)
	return taken
}

func (q *destinationQueue) run() {
	defer close(q.ended)
	q.awaitPrevious()
	for item := range q.records {
		if item.done != nil {
			q.passOn()
			q.marks.Add(-1)
			close(item.done)
			continue
		}
		q.writing.Store(1)
		err := q.write(item)
		releaseEventBuffer(item.buf)
		if err == nil {
			q.sent.Add(1)
		} else {
			q.failed.Add(1)
			q.report(q.named(err))
		}
		q.writing.Store(0)
		// Not at the first free place: a destination that frees one now and
		// then would make the program wait again each time.
		if q.stuck.Load() && len(q.records) <= cap(q.records)/2 {
			q.stuck.Store(false)
		}
	}
	q.passOn()
}

// awaitPrevious waits for the end of queues with the same writer, however long
// that takes, as one that hangs would not take records from this queue either.
// Where it is not certain that the writer is the same, the time limit of close
// has to do.
func (q *destinationQueue) awaitPrevious() {
	for _, previous := range q.previous {
		if previous.writesTo(q.writer) {
			<-previous.ended
			continue
		}
		<-previous.closed
	}
	q.previous = nil
}

// write turns a panic of the destination into an error. Nobody called this
// goroutine who could handle it, and it must not end the program.
func (q *destinationQueue) write(item asyncItem) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = writerPanic(r)
		}
	}()
	n := 0
	if q.leveled != nil {
		n, err = q.leveled.writeLevel(item.level, item.buf)
	} else {
		n, err = q.writer.Write(item.buf)
	}
	if err == nil && n != len(item.buf) {
		err = io.ErrShortWrite
	}
	return err
}

// passOn is for a destination that is the queue of another logger, where the
// records would otherwise still be waiting when Fatal ends the program.
func (q *destinationQueue) passOn() {
	if other, ok := q.writer.(*asyncWriter); ok {
		other.Flush()
	}
}

// flush waits until what was queued before is written, but not past deadline.
func (q *destinationQueue) flush(deadline time.Time) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	if !q.written(timer.C) {
		q.report(q.named(errUnwritten(q.waiting())))
	}
}

// written reports whether everything that was queued before the call has been
// written when timeout fires. Once close has begun, it is close that reports
// what was not.
func (q *destinationQueue) written(timeout <-chan time.Time) bool {
	if overdue := q.overdue.Load(); overdue != nil && !inTime(*overdue, timeout) {
		return false
	}
	q.markMu.RLock()
	if isClosed(q.closing) {
		q.markMu.RUnlock()
		return inTime(q.closed, timeout)
	}
	reached := make(chan struct{})
	select {
	case q.records <- asyncItem{done: reached}:
		q.marks.Add(1)
	case <-q.closing:
		reached = q.closed
	case <-timeout:
		q.markMu.RUnlock()
		return false
	}
	q.markMu.RUnlock()
	if inTime(reached, timeout) {
		return true
	}
	q.overdue.Store(&reached)
	return false
}

func inTime(event <-chan struct{}, timeout <-chan time.Time) bool {
	select {
	case <-event:
		return true
	case <-timeout:
		return false
	}
}

// close ends the queue when everything in it is written, and at the deadline
// drops the rest. Nothing can end a Write that does not return, so the
// goroutine then stays until it does.
func (q *destinationQueue) close(deadline time.Time) {
	defer close(q.closed)
	close(q.closing)
	q.markMu.Lock()
	close(q.records)
	q.markMu.Unlock()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	if inTime(q.ended, timer.C) {
		return
	}
	q.report(q.named(errUnwritten(q.waiting())))
	for item := range q.records {
		if item.done != nil {
			q.marks.Add(-1)
			close(item.done) // there is nothing left to wait for
			continue
		}
		releaseEventBuffer(item.buf)
		q.rejected.Add(1)
	}
}

func (q *destinationQueue) hasEnded() bool { return isClosed(q.ended) }

func errUnwritten(records int) error {
	return fmt.Errorf("iqlog: records not written in time: %d", records)
}

func (q *destinationQueue) waiting() int {
	return max(len(q.records)-int(q.marks.Load()), 0) + int(q.writing.Load())
}

func (q *destinationQueue) stats() DestinationStats {
	return DestinationStats{Waiting: q.waiting(), Sent: q.sent.Load(), Dropped: q.rejected.Load() + q.failed.Load()}
}
