package iqlog

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type asyncItem struct {
	buf   []byte
	done  chan struct{}
	level Level
}

type asyncWriter struct {
	ch  chan asyncItem
	out io.Writer
	// leveled is out when out takes a record's level along with it.
	leveled levelWriter
	onErr   func(error)
	policy  OverflowPolicy
	closed  atomic.Bool
	sendMu  sync.RWMutex
	// writeMu is the logger's shared write mutex, not one of our own: a
	// retiring async writer drains to the same destination the replacement is
	// already writing to, so both -- and any synchronous write -- have to
	// serialize on the same lock.
	writeMu *sync.Mutex
	wg      sync.WaitGroup
}

func newAsyncWriter(out io.Writer, bufferCount int, policy OverflowPolicy, onErr func(error), writeMu *sync.Mutex) *asyncWriter {
	// A queue handed back to its owner through GetWriter is about to be
	// retired. Reuse its destination so retireWriter knows it is still in use.
	out = unwrapQueue(out, writeMu)
	leveled, _ := out.(levelWriter)
	aw := &asyncWriter{ch: make(chan asyncItem, bufferCount), out: out, leveled: leveled, onErr: onErr, policy: policy, writeMu: writeMu}
	aw.wg.Add(1)
	go aw.loop()
	return aw
}

// unwrapQueue returns the destination underneath the queues of the logger that
// owns writeMu. A queue another logger opened is an ordinary destination: that
// logger is still writing through it, so going around it would let two
// goroutines write to the destination underneath at once.
func unwrapQueue(w io.Writer, writeMu *sync.Mutex) io.Writer {
	for {
		aw, ok := w.(*asyncWriter)
		if !ok || aw.writeMu != writeMu {
			return w
		}
		w = aw.out
	}
}

// behindQueues returns the destination underneath every queue, whichever
// logger opened it.
func behindQueues(w io.Writer) io.Writer {
	for {
		aw, ok := w.(*asyncWriter)
		if !ok {
			return w
		}
		w = aw.out
	}
}

func (aw *asyncWriter) loop() {
	defer aw.wg.Done()
	for item := range aw.ch {
		if item.done != nil {
			close(item.done)
			continue
		}
		aw.writeRecovered(item.buf, item.level)
		releaseEventBuffer(item.buf)
	}
}

// writeRecovered turns a panic from the destination into a reported error.
// A synchronous write propagates such a panic to the call site that chose to
// log, but a background write has no call site to propagate to, and an
// unrecovered panic on this goroutine would take the host process down
// because a log sink misbehaved.
func (aw *asyncWriter) writeRecovered(buf []byte, level Level) {
	defer func() {
		if r := recover(); r != nil && aw.onErr != nil {
			aw.onErr(writerPanic(r))
		}
	}()
	aw.write(buf, level)
}

func writerPanic(value any) error { return fmt.Errorf("iqlog: log writer panicked: %v", value) }

func (aw *asyncWriter) write(buf []byte, level Level) {
	n, err := aw.writeSerialized(buf, level)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err != nil && aw.onErr != nil {
		aw.onErr(err)
	}
}

// Only the queue in front of the destination takes its owner's write mutex.
// A downstream queue serializes its own writes, even after it closes. Holding
// the outer lock while forwarding could take that same lock again through a
// previous queue of this logger, or deadlock two loggers in opposite order.
func (aw *asyncWriter) writeSerialized(buf []byte, level Level) (int, error) {
	if _, queued := aw.out.(*asyncWriter); !queued {
		aw.writeMu.Lock()
		defer aw.writeMu.Unlock()
	}
	return aw.writeOut(buf, level)
}

// writeOut writes to another queue or, under the shared mutex, to the destination.
func (aw *asyncWriter) writeOut(buf []byte, level Level) (int, error) {
	if aw.leveled != nil {
		return aw.leveled.writeLevel(level, buf)
	}
	return aw.out.Write(buf)
}

// Write satisfies io.Writer. The logging hot path uses WriteOwned to avoid a copy.
func (aw *asyncWriter) Write(p []byte) (int, error) {
	return aw.writeLevel(LevelUnknown, p)
}

// writeLevel satisfies levelWriter for a queue in front of another logger's
// queue, which has to know a terminal record in order not to drop it.
func (aw *asyncWriter) writeLevel(level Level, p []byte) (int, error) {
	buf := acquireEventBuffer()
	buf = append(buf, p...)
	if !aw.WriteOwned(buf, level) {
		releaseEventBuffer(buf)
		// the queue is closed, so the write and its error are the caller's
		return aw.writeSerialized(p, level)
	}
	return len(p), nil
}

// WriteOwned transfers ownership of buf to the writer. The buffer must not be
// accessed after this call, unless it reports false: the queue is closed, and
// buf is still the caller's.
func (aw *asyncWriter) WriteOwned(buf []byte, level Level) bool {
	// The unlock is deferred because two paths below write to the
	// caller-supplied destination while this lock is held, and a panic there
	// would otherwise leave it read-locked forever, wedging Close. Holding it
	// across those writes is harmless: Close publishes closed under the write
	// lock, so anything that observes it has already let Close through.
	aw.sendMu.RLock()
	defer aw.sendMu.RUnlock()
	if aw.closed.Load() {
		return false
	}
	item := asyncItem{buf: buf, level: level}
	switch aw.policy {
	case OverflowDrop:
		select {
		case aw.ch <- item:
		default:
			// Terminal records are never dropped: preserve order by draining
			// the already-accepted records, then write directly (the same
			// fallback OverflowSync uses).
			if level.terminal() {
				done := make(chan struct{})
				aw.ch <- asyncItem{done: done}
				<-done
				aw.write(buf, level)
				releaseEventBuffer(buf)
				return true
			}
			releaseEventBuffer(buf)
			if aw.onErr != nil {
				aw.onErr(ErrWriteDropped)
			}
		}
	case OverflowSync:
		select {
		case aw.ch <- item:
		default:
			// Preserve record order: wait for all already accepted records before
			// falling back to a synchronous write.
			done := make(chan struct{})
			aw.ch <- asyncItem{done: done}
			<-done
			aw.write(buf, level)
			releaseEventBuffer(buf)
		}
	default:
		aw.ch <- item
	}
	return true
}

// Flush waits for the records the queue has accepted, including those it has
// passed on to another logger's queue.
func (aw *asyncWriter) Flush() {
	aw.flushOwn()
	if next, ok := aw.out.(*asyncWriter); ok {
		next.Flush()
	}
}

func (aw *asyncWriter) flushOwn() {
	done := make(chan struct{})
	aw.sendMu.RLock()
	if aw.closed.Load() {
		// closed since the caller loaded it as the active writer; what it
		// accepted may still be draining
		aw.sendMu.RUnlock()
		aw.wg.Wait()
		return
	}
	aw.ch <- asyncItem{done: done}
	aw.sendMu.RUnlock()
	<-done
}

func (aw *asyncWriter) Close() error {
	aw.sendMu.Lock()
	if aw.closed.Swap(true) {
		aw.sendMu.Unlock()
		return nil
	}
	close(aw.ch)
	aw.sendMu.Unlock()
	aw.wg.Wait()
	return nil
}

// Flush waits for every record the writer had accepted when Flush was called,
// and up to 5 seconds for those the destinations had. It does not wait for
// syslog servers, because each Flush would take that long while one is away.
func (l *Logger) Flush() error { return l.flush(false) }

// flush is Flush, and waits for the servers as well if the program is about to
// end. The state is read under writer.mu: a reconfiguration drains the writer it
// retires while holding that lock, so records queued on the previous writer have
// been written by the time the new one is observed here. It does not do so for
// destinations, and outputs includes those that it is still draining.
func (l *Logger) flush(ending bool) error {
	l.writer.mu.Lock()
	closed := l.writer.closed.Load()
	state := l.writer.active.Load()
	outputs := l.writer.outputs()
	l.writer.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if aw, ok := state.out.(*asyncWriter); ok {
		aw.Flush()
	}
	if len(outputs) > 0 {
		if !ending {
			outputs = slices.DeleteFunc(outputs, isServer)
		}
		drain(outputs, time.Now().Add(destinationDrainWait), destinationOutput.flush)
	}
	return l.takeWriteError()
}

// Close drains and stops the writer. The drain happens under writer.mu so a
// concurrent Flush cannot return before the accepted records are written.
// Destinations have 5 seconds to write or send what they have queued.
func (l *Logger) Close() error {
	l.writer.mu.Lock()
	if l.writer.closed.Load() {
		l.writer.mu.Unlock()
		return nil
	}
	// before the writer, which has to say what could not be sent to a server
	l.writer.closeDestinations()
	l.writer.closed.Store(true)
	// Writes go to io.Discard from here on, but Config() keeps reporting the
	// caller-owned destination, which Close does not touch, so a logger can be
	// rebuilt from a closed one's configuration.
	old := l.writer.active.Load()
	next := *old
	next.out, next.native, next.concurrent = io.Discard, nil, true
	l.writer.active.Store(&next)
	err := l.writer.retireWriter(old.out, nil)
	l.writer.mu.Unlock()
	if err != nil {
		return err
	}
	return l.takeWriteError()
}

func (l *Logger) setWriter(w io.Writer) error { return l.replaceWriter(w, WriterSync, "") }

// replaceWriter makes w the logger's output and retires the previous writer
// when it is one of our wrapper types, so its goroutine exits and queued lines
// are drained instead of leaking. mode is the writer mode w represents, and
// syslogHost the address when w is a connection SetSyslogHost dialled; both
// are recorded so a Config() round trip reproduces them. Callers that built w
// (a queue or a dialled connection) retire it themselves when this returns an
// error.
func (l *Logger) replaceWriter(w io.Writer, mode WriterMode, syslogHost string) error {
	if nilWriter(w) {
		return errNilWriter
	}
	// before the lock is taken, because it probes the caller's writer
	next := l.newOutputState(w, mode, syslogHost)
	l.writer.mu.Lock()
	if l.writer.closed.Load() {
		l.writer.mu.Unlock()
		return ErrClosed
	}
	if aw, ok := w.(*asyncWriter); ok && aw.writeMu == &l.writer.writeMu && aw.closed.Load() {
		// A queue that was saved with GetWriter has been stopped by the writer
		// that replaced it, so its destination is given a new one like it. Only
		// under writer.mu is it certain that no other setter is stopping it.
		w = newAsyncWriter(aw.out, cap(aw.ch), aw.policy, l.queueError, aw.writeMu)
		next.out = w
	}
	old := l.writer.active.Load()
	next.keepSettings(old)
	l.writer.active.Store(next)
	var err error
	if !sameWriter(old.out, w) {
		// drained under writer.mu so a concurrent Flush waits for it
		err = l.writer.retireWriter(old.out, w)
	}
	l.writer.mu.Unlock()
	return err
}

// newOutputState describes w as the explicit destination a writer-replacement
// method installs, so a Config() round trip through SetConfig reproduces it
// instead of resurrecting whatever it replaced. The configured writer is the
// destination underneath our own queue wrapper, as it is for a Config-built
// async logger, so Config().Writer never hands the live wrapper back to a
// SetConfig that would retire it, and the writer mode follows the wrapper so
// the round trip keeps queueing. nativeLog stays unset, because w is given
// explicitly, but a system log writer that is handed back still gets levels.
func (l *Logger) newOutputState(w io.Writer, mode WriterMode, syslogHost string) *outputState {
	configured := unwrapQueue(w, &l.writer.writeMu)
	aw, queue := w.(*asyncWriter)
	native, _ := w.(nativeLogWriter)
	next := &outputState{
		out:        w,
		configured: configured,
		native:     native,
		concurrent: queue || w == io.Discard,
		syslogHost: syslogHost,
		terminal:   l.colorsTerminal(l.config.Load(), configured),
	}
	if queue && aw.writeMu == &l.writer.writeMu {
		if mode == WriterSync {
			// SetWriter(GetWriter()) installs the live queue as it is
			mode = WriterAsync
		}
		next.writerMode, next.bufferSize, next.overflowPolicy = mode, cap(aw.ch), aw.policy
	}
	return next
}

// keepSettings carries over the settings a writer-replacement method does not
// change. ConcurrentWriter is one of them, so SetWriter does not silently
// serialize a writer the caller declared concurrent.
func (s *outputState) keepSettings(old *outputState) {
	s.concurrentWriter = old.concurrentWriter
	s.concurrent = s.concurrent || old.concurrentWriter
	if s.writerMode == WriterSync {
		s.bufferSize, s.overflowPolicy = old.bufferSize, old.overflowPolicy
	}
}
