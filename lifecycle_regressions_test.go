package iqlog

// Regression coverage for replacing, sharing and closing writers: records and
// flushes that overlap a reconfiguration, loggers that share a queue or a
// connection, what logger copies know about the writer they share, colour
// detection, and the errors Flush reports.

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// writerFunc is a writer whose type cannot be compared.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func newGatedWriter() *gatedWriter {
	return &gatedWriter{entered: make(chan struct{}), release: make(chan struct{})}
}

// startsColored reports whether the encoder colours the records of l.
func startsColored(l *Logger) bool {
	e := l.InfoEvent()
	defer e.Discard()
	return strings.Contains(string(e.output), "\x1b[")
}

// --- records and flushes during a reconfiguration ---------------------------

// A record that waits for its turn while the writer is replaced goes to the
// replacement: the old destination is the caller's again once the setter has
// returned, and a log rotation closes it there.
func TestWaitingRecordFollowsReplacedWriter(t *testing.T) {
	for name, replace := range map[string]func(*Logger, io.Writer) error{
		"SetWriter":      func(l *Logger, w io.Writer) error { return l.SetWriter(w) },
		"SetConfig":      func(l *Logger, w io.Writer) error { return l.SetConfig(Config{Writer: w}) },
		"SetAsyncWriter": func(l *Logger, w io.Writer) error { return l.SetAsyncWriter(w) },
		"Close":          func(l *Logger, _ io.Writer) error { return l.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			old, next := newGatedWriter(), &syncBuffer{}
			stamped := make(chan struct{}, 2)
			l := MustNew(Config{Writer: old, IncludeTime: true, Now: func() time.Time {
				stamped <- struct{}{}
				return time.Now()
			}})
			var wg sync.WaitGroup
			wg.Go(func() { l.Info("in progress") })
			<-stamped
			<-old.entered
			wg.Go(func() { l.Info("waiting") })
			<-stamped
			time.Sleep(20 * time.Millisecond) // it now waits for the first write
			if err := replace(l, next); err != nil {
				t.Fatal(err)
			}
			close(old.release)
			wg.Wait()
			if name != "Close" {
				if err := l.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if got := old.output(); strings.Contains(got, "waiting") {
				t.Errorf("written to the old destination after %s had returned: %q", name, got)
			}
			if got := next.String(); strings.Contains(got, "waiting") != (name != "Close") {
				t.Errorf("the new destination received %q", got)
			}
		})
	}
}

// A writer that was replaced just before the write may already be closed, as
// a syslog connection is. The record is then written to the replacement.
func TestFailedRecordFollowsReplacedWriter(t *testing.T) {
	var l *Logger
	next := &syncBuffer{}
	l = MustNew(Config{Writer: writerFunc(func([]byte) (int, error) {
		if err := l.SetWriter(next); err != nil {
			t.Error(err)
		}
		return 0, ErrClosed
	})})
	l.Info("moved")
	if got := next.String(); strings.Count(got, "moved") != 1 {
		t.Errorf("the replacement received %q", got)
	}
	if err := l.LastWriteError(); err != nil {
		t.Errorf("a record that reached the replacement reports %v", err)
	}

	// a destination that replaces itself whenever it fails gets one more try
	errBroken := errors.New("still broken")
	writes := 0
	var broken func() io.Writer
	broken = func() io.Writer {
		return writerFunc(func([]byte) (int, error) {
			if writes++; writes < 10 {
				_ = l.SetWriter(broken())
			}
			return 0, errBroken
		})
	}
	if err := l.SetWriter(broken()); err != nil {
		t.Fatal(err)
	}
	l.Info("lost")
	if writes != 2 || l.LastWriteError() != errBroken {
		t.Errorf("%d writes and last error %v, want 2 and %v", writes, l.LastWriteError(), errBroken)
	}
}

// The same for a logger that writes past another logger's queue, because that
// logger has closed it: the file underneath can be closed once both have moved.
func TestWaitingRecordLeavesSharedQueue(t *testing.T) {
	slow, next := newGatedWriter(), &syncBuffer{}
	var rotated, late atomic.Bool
	old := writerFunc(func(p []byte) (int, error) {
		if rotated.Load() {
			late.Store(true)
			return 0, os.ErrClosed
		}
		return len(p), nil
	})
	first := MustNew(Config{Writer: old, WriterMode: WriterAsync})
	stamped := make(chan struct{}, 1)
	second := MustNew(Config{Writer: first.GetWriter(), IncludeTime: true, Now: func() time.Time {
		stamped <- struct{}{}
		return time.Now()
	}})
	if err := first.SetWriter(slow); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() { first.Info("holds the lock") })
	<-slow.entered
	wg.Go(func() { second.Info("waiting") })
	<-stamped
	time.Sleep(20 * time.Millisecond) // it now waits for the lock
	if err := second.SetWriter(next); err != nil {
		t.Fatal(err)
	}
	rotated.Store(true)
	close(slow.release)
	wg.Wait()
	if got := next.String(); !strings.Contains(got, "waiting") {
		t.Errorf("the new destination received %q; last error %v", got, second.LastWriteError())
	}
	if late.Load() {
		t.Error("the old destination was written to after both loggers had left it")
	}
}

// LastWriteError is nil only when every write has succeeded, so the error of a
// write that Close overtakes is kept.
func TestCloseKeepsErrorOfWriteInProgress(t *testing.T) {
	errFull := errors.New("disk full")
	entered, release := make(chan struct{}), make(chan struct{})
	l := MustNew(Config{Writer: writerFunc(func([]byte) (int, error) {
		close(entered)
		<-release
		return 0, errFull
	})})
	var wg sync.WaitGroup
	wg.Go(func() { l.Info("lost") })
	<-entered
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)
	wg.Wait()
	if err := l.LastWriteError(); err != errFull {
		t.Errorf("LastWriteError() = %v, want %v", err, errFull)
	}
}

// Every record is written once, whichever kinds of writer it meets.
func TestNoRecordLostAcrossReconfiguration(t *testing.T) {
	sink := &syncBuffer{}
	l := MustNew(Config{Format: FormatJSON, Writer: sink})
	installs := []func() error{
		func() error { return l.SetAsyncWriter(sink) },
		func() error { return l.SetWriter(sink) },
		func() error { return l.SetRingBufferWriter(sink) },
		func() error { return l.SetConfig(Config{Format: FormatJSON, Writer: sink, ConcurrentWriter: true}) },
		func() error { return l.SetConfig(Config{Format: FormatJSON, Writer: sink}) },
	}
	const goroutines, records = 4, 1000
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range records {
				l.Info("counted")
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for i, running := 0, true; running; i++ {
		if err := installs[i%len(installs)](); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
			running = false
		default:
			if i%100 == 99 {
				// on one processor the others hardly run otherwise
				runtime.Gosched()
			}
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(sink.String(), "\n"); got != goroutines*records {
		t.Errorf("%d records written, want %d", got, goroutines*records)
	}
}

// Logger.Flush reads the active writer first and then waits for its queue. A
// setter that retires the queue in between must not cut the wait short.
func TestFlushWaitsForQueueRetiredMeanwhile(t *testing.T) {
	g := newGatedWriter()
	l := MustNew(Config{Writer: g, WriterMode: WriterAsync})
	l.Info("accepted")
	<-g.entered
	queue := l.GetWriter().(*asyncWriter)
	replaced := make(chan error, 1)
	go func() { replaced <- l.SetWriter(io.Discard) }()
	for !queue.closed.Load() {
		time.Sleep(time.Millisecond)
	}
	time.AfterFunc(20*time.Millisecond, func() { close(g.release) })
	queue.Flush()
	if g.count() != 1 {
		t.Error("Flush returned before the accepted record was written")
	}
	if err := <-replaced; err != nil {
		t.Fatal(err)
	}
}

// saved := GetWriter(), SetWriter(other), SetWriter(saved) redirects output for
// a while. The first setter stops the queue, so the second has to start it.
func TestRestoredQueueRuns(t *testing.T) {
	stalled := newGatedWriter()
	l := MustNew(Config{Writer: stalled, WriterMode: WriterAsync, BufferSize: 8, OverflowPolicy: OverflowDrop})
	saved, before := l.GetWriter(), l.Config()
	if err := l.SetWriter(io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := l.SetWriter(saved); err != nil {
		t.Fatal(err)
	}
	if got := l.Config(); got.Writer != before.Writer || got.WriterMode != before.WriterMode ||
		got.BufferSize != before.BufferSize || got.OverflowPolicy != before.OverflowPolicy {
		t.Errorf("Config() = %+v, want the writer settings of %+v", got, before)
	}
	logged := make(chan struct{})
	go func() { l.Info("queued"); close(logged) }()
	select {
	case <-logged:
	case <-time.After(10 * time.Second):
		t.Error("the record waits for the destination, so there is no queue")
	}
	close(stalled.release)
	<-logged
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := l.SetWriter(saved); err != ErrClosed {
		t.Errorf("SetWriter on a closed logger = %v, want ErrClosed", err)
	}
}

// Another goroutine's SetWriter can stop the queue while it is being put back.
func TestQueueStoppedWhilePutBackRuns(t *testing.T) {
	l := MustNew(Config{Writer: io.Discard, WriterMode: WriterAsync})
	queue := l.GetWriter().(*asyncWriter)
	l.writer.mu.Lock() // the other SetWriter holds it while it stops the queue
	done := make(chan error)
	go func() { done <- l.SetWriter(queue) }()
	time.Sleep(20 * time.Millisecond) // it now waits for the lock
	if err := queue.Close(); err != nil {
		t.Fatal(err)
	}
	l.writer.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, ok := l.GetWriter().(*asyncWriter); !ok || got.closed.Load() {
		t.Errorf("the logger was left with a stopped queue (%T)", l.GetWriter())
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// log/syslog dials again when it is written to after Close, and nobody would
// close that connection, so release waits for a write in progress.
func TestReleaseWaitsForWriteInProgress(t *testing.T) {
	g := newGatedWriter()
	writtenAtClose := -1
	conn := &ownedWriter{Writer: g, closer: closerFunc(func() error {
		writtenAtClose = g.count()
		return nil
	})}
	wrote := make(chan error, 1)
	go func() { _, err := conn.Write([]byte("x")); wrote <- err }()
	<-g.entered
	time.AfterFunc(20*time.Millisecond, func() { close(g.release) })
	conn.release()
	if err := <-wrote; err != nil {
		t.Error(err)
	}
	if writtenAtClose != 1 {
		t.Error("the connection was closed under a write in progress")
	}
}

// A struct type with an interface field counts as comparable, but comparing
// two values panics when the field holds one that is not.
func TestWriterHoldingIncomparableValue(t *testing.T) {
	type wrapper struct{ io.Writer }
	discard := func() io.Writer { return wrapper{writerFunc(func(p []byte) (int, error) { return len(p), nil })} }
	l := MustNew(Config{Writer: discard()})
	if err := l.SetWriter(discard()); err != nil {
		t.Fatal(err)
	}
	if err := l.SetWriter(l.GetWriter()); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// --- a writer shared by two loggers ----------------------------------------

// Config().Writer and GetWriter() hand out what a logger opened itself. The
// logger that is given it uses it, and must not close it.
func TestSharedWriterOutlivesSecondLogger(t *testing.T) {
	for name, retire := range map[string]func(*Logger) error{
		"Close":     (*Logger).Close,
		"SetWriter": func(l *Logger) error { return l.SetWriter(io.Discard) },
		"SetConfig": func(l *Logger) error { return l.SetConfig(Config{Writer: io.Discard}) },
	} {
		t.Run(name+"/queue", func(t *testing.T) {
			first := MustNew(Config{Writer: io.Discard, WriterMode: WriterAsync})
			defer first.Close()
			second := MustNew(Config{Writer: first.GetWriter()})
			if err := retire(second); err != nil {
				t.Fatal(err)
			}
			if first.GetWriter().(*asyncWriter).closed.Load() {
				t.Error("the queue is stopped, though the logger that opened it still uses it")
			}
		})
		t.Run(name+"/connection", func(t *testing.T) {
			rc := &recordingCloser{}
			conn := &ownedWriter{Writer: rc, closer: rc}
			first := MustNew(Config{Writer: conn})
			conn.state = first.writer
			second := MustNew(Config{Writer: first.Config().Writer, WriterMode: WriterAsync})
			if err := retire(second); err != nil {
				t.Fatal(err)
			}
			if rc.closed != 0 {
				t.Error("the connection is closed, though the logger that opened it still uses it")
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			if rc.closed != 1 {
				t.Errorf("closing the logger that opened the connection closed it %d times", rc.closed)
			}
		})
	}
}

// A logger that is given another logger's queue writes through it. Going
// around it would let both write to the destination at once.
func TestQueueSharedByTwoLoggers(t *testing.T) {
	for name, mode := range map[string]WriterMode{"direct": WriterSync, "behind its own queue": WriterAsync} {
		t.Run(name, func(t *testing.T) {
			g := newGatedWriter()
			first := MustNew(Config{Format: FormatJSON, Writer: g, WriterMode: WriterAsync, BufferSize: 1, OverflowPolicy: OverflowDrop})
			second := MustNew(Config{Format: FormatJSON, Writer: first.GetWriter(), WriterMode: mode})
			if got := second.Config().Writer; got != first.GetWriter() {
				t.Fatalf("Config().Writer = %T, want the queue it was given", got)
			}
			first.Info("being written")
			<-g.entered
			for first.Dropped() == 0 {
				first.Info("fills the queue")
			}
			// the full queue drops records, but never one that ends the process
			time.AfterFunc(20*time.Millisecond, func() { close(g.release) })
			func() {
				defer func() { _ = recover() }()
				second.PanicEvent().Msg("last words")
			}()
			// the queue has no room, so it was written before the panic went on
			if got := g.output(); !strings.Contains(got, "last words") {
				t.Errorf("the panic record was not written: %q", got)
			}

			// the queue its opener has closed still accepts records
			if err := first.Close(); !errors.Is(err, ErrWriteDropped) {
				t.Fatalf("Close = %v, want the dropped records", err)
			}
			second.Info("after the first logger closed")
			if err := second.Close(); err != nil {
				t.Fatal(err)
			}
			if got := g.output(); !strings.Contains(got, "after the first logger closed") {
				t.Errorf("a record was lost once the queue's opener had closed it: %q", got)
			}
		})
	}
}

// Forwarding through another logger's queue can lead back to an older
// queue of the same logger. Once the inner queues are closed, the whole
// chain writes synchronously on the outer worker.
func TestSharedQueueLeadingBackToItsOwner(t *testing.T) {
	sink := &syncBuffer{}
	first := MustNew(Config{Writer: sink, WriterMode: WriterAsync})
	second := MustNew(Config{Writer: first.GetWriter(), WriterMode: WriterAsync})
	if err := first.SetConfig(Config{Writer: second.GetWriter(), WriterMode: WriterAsync}); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	third := MustNew(Config{Writer: first.GetWriter()})
	done := make(chan error, 1)
	go func() {
		first.Info("from worker")
		if err := first.Flush(); err != nil {
			done <- err
			return
		}
		if err := first.Close(); err != nil {
			done <- err
			return
		}
		// With the outer queue closed as well, this takes writePastQueue.
		third.Info("from caller")
		done <- third.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writing through the old queue deadlocked")
	}
	if got := sink.String(); got != "INFO from worker\nINFO from caller\n" {
		t.Fatalf("got %q", got)
	}
}

// Flush waits for a record that has moved on to another logger's queue.
func TestFlushReachesQueueUnderneath(t *testing.T) {
	g := newGatedWriter()
	first := MustNew(Config{Writer: g, WriterMode: WriterAsync})
	second := MustNew(Config{Writer: first.GetWriter(), WriterMode: WriterAsync})
	second.Info("queued twice")
	<-g.entered
	time.AfterFunc(20*time.Millisecond, func() { close(g.release) })
	if err := second.Flush(); err != nil {
		t.Fatal(err)
	}
	if g.count() != 1 {
		t.Error("Flush returned before the record was written")
	}
	if err := errors.Join(second.Close(), first.Close()); err != nil {
		t.Fatal(err)
	}
}

// A record can reach another logger's queue just after its own logger has left
// that queue. Flush, and with it Fatal, looks only at the new writer from then
// on, so the record is written before the log call returns.
func TestRecordInQueueLeftBehindIsWritten(t *testing.T) {
	g, sink := newGatedWriter(), &syncBuffer{}
	first := MustNew(Config{Writer: g, WriterMode: WriterAsync})
	queue := first.GetWriter().(*asyncWriter)
	second := MustNew(Config{Writer: queue})
	queue.sendMu.Lock()
	returned := make(chan struct{})
	go func() { second.Info("late"); close(returned) }()
	time.Sleep(20 * time.Millisecond) // it now waits for the lock
	next := second.newOutputState(sink, WriterSync, "")
	next.keepSettings(second.writer.active.Load())
	second.writer.active.Store(next) // as SetWriter does, which then finds the queue empty
	queue.sendMu.Unlock()
	select {
	case <-returned:
		// a goroutine that started late has used the new writer
		if sink.String() == "" {
			t.Error("Info returned before its record was written, and Flush does not wait for it")
		}
	case <-time.After(20 * time.Millisecond):
	}
	close(g.release)
	<-returned
	if err := errors.Join(second.Close(), first.Close()); err != nil {
		t.Fatal(err)
	}
}

// The first logger has moved to another destination. What the second one loses
// on the old one is for the second one to report.
func TestErrorBehindClosedQueueIsReported(t *testing.T) {
	errFull := errors.New("disk full")
	for name, mode := range map[string]WriterMode{"direct": WriterSync, "behind its own queue": WriterAsync} {
		first := MustNew(Config{Writer: writerFunc(func([]byte) (int, error) { return 0, errFull }), WriterMode: WriterAsync})
		second := MustNew(Config{Writer: first.GetWriter(), WriterMode: mode})
		if err := first.SetWriter(io.Discard); err != nil {
			t.Fatal(err)
		}
		second.Info("lost")
		if err := second.Close(); err != errFull {
			t.Errorf("%s: Close() = %v on the logger that lost the record, want %v", name, err, errFull)
		}
		if err := first.Close(); err != nil {
			t.Errorf("%s: Close() = %v on the logger that no longer uses the destination", name, err)
		}
	}
}

// --- logger copies ----------------------------------------------------------

// Copies from WithFields share the writer, so they report and act on the
// settings of the writer in use, whichever of them installed it.
func TestCopiesKnowTheSharedWriter(t *testing.T) {
	sink := &syncBuffer{}
	base := MustNew(Config{Writer: io.Discard, ConcurrentWriter: true})
	defer base.Close()
	copied := base.WithFields(map[string]any{"copy": true})

	if err := base.SetAsyncWriter(sink); err != nil {
		t.Fatal(err)
	}
	cfg := copied.Config()
	if cfg.Writer != sink || cfg.WriterMode != WriterAsync || cfg.BufferSize != 1000 {
		t.Errorf("the copy reports a %T, mode %d, size %d, after SetAsyncWriter on the original", cfg.Writer, cfg.WriterMode, cfg.BufferSize)
	}
	if err := copied.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, queued := base.GetWriter().(*asyncWriter); !queued {
		t.Error("feeding the copy's configuration back removed the queue")
	}

	// the copy must not bring back a setting the original has switched off
	if err := base.SetConfig(Config{Writer: sink}); err != nil {
		t.Fatal(err)
	}
	if err := copied.SetWriter(&syncBuffer{}); err != nil {
		t.Fatal(err)
	}
	if state := base.writer.active.Load(); state.concurrentWriter || state.concurrent {
		t.Error("SetWriter on the copy stopped serializing the writer")
	}
}

// Redirected output is not coloured unless colour is forced, for a copy made
// while the output was a terminal as well.
func TestColorFollowsSharedWriter(t *testing.T) {
	pty := openPTY(t)
	for name, redirect := range map[string]func(*Logger, io.Writer) error{
		"SetWriter": func(l *Logger, w io.Writer) error { return l.SetWriter(w) },
		"SetConfig": func(l *Logger, w io.Writer) error { return l.SetConfig(Config{Writer: w}) },
	} {
		base := MustNew(Config{Writer: pty})
		copied := base.WithFields(map[string]any{"copy": true})
		if !startsColored(base) || !startsColored(copied) {
			t.Fatal("records for a terminal are not coloured")
		}
		if err := redirect(base, &syncBuffer{}); err != nil {
			t.Fatal(err)
		}
		if startsColored(base) || startsColored(copied) {
			t.Errorf("%s to a buffer: coloured original=%v copy=%v", name, startsColored(base), startsColored(copied))
		}
	}

	base := MustNew(Config{Writer: pty, Color: true})
	copied := base.WithFields(map[string]any{"copy": true})
	if err := base.SetWriter(&syncBuffer{}); err != nil {
		t.Fatal(err)
	}
	if !startsColored(base) || !startsColored(copied) {
		t.Errorf("forced colour was lost: original=%v copy=%v", startsColored(base), startsColored(copied))
	}
}

// A terminal is one for every logger that writes to it, whatever colour and
// format settings the copy has that installed it.
func TestCopySettingsKeepTerminalColor(t *testing.T) {
	pty := openPTY(t)
	for name, install := range map[string]func(*Logger) error{
		"SetUseColor(false), SetWriter": func(l *Logger) error { l.SetUseColor(false); return l.SetWriter(pty) },
		"SetUseColor(true), SetWriter":  func(l *Logger) error { l.SetUseColor(true); return l.SetWriter(pty) },
		"SetJSONTimeMode, SetWriter":    func(l *Logger) error { l.SetJSONTimeMode(JSONTimeUTC); return l.SetWriter(pty) },
		"SetConfig(JSON)":               func(l *Logger) error { return l.SetConfig(Config{Writer: pty, Format: FormatJSON}) },
		"SetConfig(DisableColor)":       func(l *Logger) error { return l.SetConfig(Config{Writer: pty, DisableColor: true}) },
	} {
		for from, w := range map[string]io.Writer{"terminal": pty, "buffer": &syncBuffer{}} {
			base := MustNew(Config{Writer: w})
			if err := install(base.WithFields(nil)); err != nil {
				t.Fatal(err)
			}
			if !startsColored(base) {
				t.Errorf("%s on a copy, coming from a %s: the original does not colour the terminal", name, from)
			}
		}
	}

	first := MustNew(Config{Writer: pty, WriterMode: WriterAsync})
	defer first.Close()
	if !startsColored(MustNew(Config{Writer: first.GetWriter()})) {
		t.Error("no colour for a terminal behind another logger's queue")
	}
}

// lazySink stands for a destination that dials in its first Write.
type lazySink struct {
	*net.TCPConn
	records int
}

func (s *lazySink) Write(p []byte) (int, error) { s.records++; return len(p), nil }

// Detection must not call a method that such a destination has from the
// connection it has not opened yet.
func TestUnconnectedDestination(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	sink := &lazySink{}
	MustNew(Config{Writer: sink}).Info("x")
	if sink.records != 1 {
		t.Errorf("%d records written, want 1", sink.records)
	}
}

// SetUseColor(false) switches colour off until SetUseColor(true), whatever
// writer is installed in between.
func TestSetUseColorFalseIsKept(t *testing.T) {
	pty := openPTY(t)
	for name, then := range map[string]func(*Logger) error{
		"nothing":             func(*Logger) error { return nil },
		"SetConfig(Config())": func(l *Logger) error { return l.SetConfig(l.Config()) },
		"SetWriter":           func(l *Logger) error { return l.SetWriter(pty) },
		"SetAsyncWriter":      func(l *Logger) error { return l.SetAsyncWriter(pty) },
	} {
		l := MustNew(Config{Writer: pty})
		l.SetUseColor(false)
		if err := then(l); err != nil {
			t.Fatal(err)
		}
		rebuilt := MustNew(l.Config())
		if startsColored(l) || startsColored(rebuilt) {
			t.Errorf("SetUseColor(false), then %s: colour is on again", name)
		}
		l.SetUseColor(true)
		rebuilt.SetUseColor(true)
		if !startsColored(l) || !startsColored(rebuilt) {
			t.Errorf("SetUseColor(false), then %s: SetUseColor(true) has no effect", name)
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// a DisableColor the program has set itself still wins
	l := MustNew(Config{Writer: pty, DisableColor: true})
	if err := l.SetConfig(l.Config()); err != nil {
		t.Fatal(err)
	}
	l.SetUseColor(true)
	if startsColored(l) {
		t.Error("SetUseColor(true) overrode DisableColor")
	}
}

// Detecting a terminal must not change the caller's file. File.Fd puts a pipe
// into blocking mode, after which its write deadline is ignored.
func TestColorDetectionKeepsWriteDeadline(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	r, w, err := os.Pipe()
	if err != nil {
		t.Skip(err)
	}
	defer r.Close()
	defer w.Close()
	if err := w.SetWriteDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Skip("pipes have no deadlines here:", err)
	}
	MustNew(Config{Writer: w})
	if err := w.SetWriteDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() { _, err := w.Write(make([]byte, 1<<20)); wrote <- err }() // nobody reads
	select {
	case err := <-wrote:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("the write returned %v, want the deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a write with a 20ms deadline is still blocked after 5s")
		go func() { _, _ = io.Copy(io.Discard, r) }()
		<-wrote
	}
}

// --- errors and limits ------------------------------------------------------

type panickingError struct{}

func (panickingError) Error() string { panic("no text") }

// Flush joins a bounded number of errors, so repeats of one must not push a
// different one out of the result, and a dropped record is always reported.
func TestFlushReportsEveryKindOfError(t *testing.T) {
	errFull, errDenied := errors.New("disk full"), errors.New("permission denied")
	l := MustNew(Config{Writer: io.Discard})
	for range 2 * maxPendingWriteErrors {
		// a destination usually returns a new value for every record
		l.recordWriteErr(&os.PathError{Op: "write", Path: "app.log", Err: errFull})
	}
	l.recordWriteErr(errDenied)
	l.recordWriteErr(ErrWriteDropped)
	err := l.Flush()
	if !errors.Is(err, errFull) || !errors.Is(err, errDenied) || !errors.Is(err, ErrWriteDropped) {
		t.Errorf("Flush does not report all three errors: %v", err)
	}
	if want := fmt.Sprintf("(and %d further write errors)", 2*maxPendingWriteErrors-1); err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("Flush = %q, want the suffix %q", err, want)
	}
	if err := l.Flush(); err != nil {
		t.Errorf("a second Flush repeats %v", err)
	}

	for i := range 2 * maxPendingWriteErrors {
		l.recordWriteErr(fmt.Errorf("failure %d", i))
	}
	for range 3 {
		l.recordWriteErr(ErrWriteDropped)
	}
	err = l.Flush()
	if !errors.Is(err, ErrWriteDropped) {
		t.Errorf("Flush does not report the dropped records: %v", err)
	}
	if want := fmt.Sprintf("(and %d further write errors)", maxPendingWriteErrors+2); err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("Flush = %q, want the suffix %q", err, want)
	}

	l.recordWriteErr(errDenied)
	if err := l.Flush(); err != errDenied {
		t.Errorf("Flush = %v, want the single error as it is", err)
	}
	// a queue records errors on its own goroutine, where a panic would end
	// the process
	l.recordWriteErr(panickingError{})
	if err := l.Flush(); err != (panickingError{}) {
		t.Errorf("Flush lost an error whose text cannot be read")
	}
}

// A queue no machine can hold is a configuration error, not a panic.
func TestBufferSizeLimit(t *testing.T) {
	l := MustNew(Config{Writer: io.Discard})
	for _, size := range []int{maxBufferSize + 1, math.MaxInt} {
		cfg := Config{Writer: io.Discard, WriterMode: WriterAsync, BufferSize: size}
		if _, err := New(cfg); err == nil {
			t.Errorf("New accepted a buffer of %d records", size)
		}
		if err := l.SetConfig(cfg); err == nil {
			t.Errorf("SetConfig accepted a buffer of %d records", size)
		}
	}
	if err := validateConfig(normalizeConfig(Config{BufferSize: maxBufferSize})); err != nil {
		t.Error(err)
	}
}
