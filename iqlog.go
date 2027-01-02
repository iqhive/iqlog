package iqlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
)

var defaultLogger atomic.Pointer[Logger]

// maxLineLen is the initial capacity of the pooled format appender.
const maxLineLen = 1024

// Logger is an independently configurable logger. Its fields are private;
// construct one with New.
type Logger struct {
	ctx context.Context
	err error
	// level is the lowest level that the logger or a destination wants. The
	// logger's own is in config.
	level  atomic.Int32
	config atomic.Pointer[loggerConfig]
	writer *writerState
	// writeErr records the most recent error returned by the output
	// writer; shared between logger copies and background writers
	writeErr *writeErrBox

	fields []field

	// cfgMu serializes configuration updates so the config snapshot and the
	// level fast path can never be left disagreeing by interleaved writers.
	// Kept last: it is touched only by reconfiguration, never by logging, so
	// it must not push the level and config fields off the hot cache line.
	cfgMu sync.Mutex
}

type field struct {
	key   string
	value any
}

type writerState struct {
	// mu guards writer replacement.
	mu sync.Mutex
	// writeMu serializes writes to a writer that is not safe for concurrent
	// use. It lives here rather than in outputState because a reconfiguration
	// installs a new outputState: a per-state mutex would let a write holding
	// the old state run concurrently with one holding the new state, against
	// the same underlying writer. Logger copies share this writerState, so
	// they serialize against each other too.
	writeMu sync.Mutex
	active  atomic.Pointer[outputState]
	closed  atomic.Bool
	dropped atomic.Uint64
	// detectColor is set once a logger that writes here colours terminals by
	// itself. From then on every writer is probed, whichever copy installs it.
	detectColor atomic.Bool
	// destinations is nil without any. It is not part of the configuration
	// snapshot, of which each logger copy has its own, so that the copies follow
	// a change as they do for the writer.
	destinations atomic.Pointer[destinationSet]
	// leaving are the outputs that SetConfig has replaced, for as long as their
	// goroutines run. mu guards it.
	leaving []destinationOutput
}

// outputState is the writer in use and the settings it was installed with. It
// is replaced as a whole and not modified once it is active.
type outputState struct {
	out        io.Writer
	configured io.Writer
	concurrent bool
	// native is set when the platform system log is the writer, whether
	// Config.NativeLog selected it or a logger's own writer was handed back. It
	// keeps the level-aware branch off the default path.
	native nativeLogWriter

	// The settings below describe the writer. Logger copies share it but keep
	// a configuration snapshot each, so a setting stored there would go stale
	// on every other copy when one of them replaces the writer.
	syslogHost       string
	nativeLog        bool
	writerMode       WriterMode
	bufferSize       int
	overflowPolicy   OverflowPolicy
	concurrentWriter bool
	// terminal is set when the writer was detected to be a terminal that
	// shows colour.
	terminal bool
}

// New creates an independently configured logger.
func New(input Config) (*Logger, error) {
	base := normalizeConfig(Config{})
	ws := &writerState{}
	ws.active.Store(&outputState{out: io.Discard, configured: io.Discard, concurrent: true})
	l := &Logger{writer: ws, writeErr: &writeErrBox{}}
	l.config.Store(base.snapshot())
	l.level.Store(int32(base.Level))
	if err := l.setConfig(input); err != nil {
		return nil, err
	}
	return l, nil
}

// MustNew is New but panics if configuration is invalid.
func MustNew(input Config) *Logger {
	l, err := New(input)
	if err != nil {
		panic(err)
	}
	return l
}

// Default returns the logger used by package-level functions.
func Default() *Logger {
	if l := defaultLogger.Load(); l != nil {
		return l
	}
	l := MustNew(Config{CallerDepth: 1, IncludeTime: true})
	if defaultLogger.CompareAndSwap(nil, l) {
		return l
	}
	return defaultLogger.Load()
}

// SetDefault changes the logger used by package-level functions.
func SetDefault(l *Logger) {
	if l == nil {
		panic("iqlog: nil default logger")
	}
	defaultLogger.Store(l)
}

// maxPendingWriteErrors bounds how many distinct write errors a single Flush
// joins together. A destination that fails for every record would otherwise
// extend the pending chain without limit, turning a broken log sink into
// unbounded memory growth in the host process. Repeats and errors past the cap
// are counted instead of retained.
const maxPendingWriteErrors = 8

// writeErrBox holds the most recent writer error behind its own lock so
// background writer goroutines can record errors without touching the
// logger mutex.
type writeErrBox struct {
	mu sync.Mutex
	// err is the most recent error, reported by LastWriteError.
	err error
	// pending holds the errors since the last Flush that differ in their text,
	// and texts that text: a failing destination usually returns a new error
	// value for every record.
	pending    []error
	texts      []string
	suppressed uint64
}

// errReplaced reports that a record was not written because its writer had
// been replaced, or its queue closed.
var errReplaced = errors.New("iqlog: writer replaced")

// writeRecord hands line to the active writer and reports whether that writer
// took ownership of the buffer. Everything but the healthy path is left to
// writeFailed, so this one stays compact. retried is for writeFailed alone.
func (l *Logger) writeRecord(line []byte, level Level, retried bool) bool {
	state := l.writer.active.Load()
	if async, ok := state.out.(*asyncWriter); ok {
		if !async.WriteOwned(line, level) {
			return l.writeFailed(state, line, level, retried, 0, errReplaced)
		}
		if async.writeMu != &l.writer.writeMu && l.writer.active.Load() != state {
			// another logger's queue stays open when this one leaves it, and
			// Flush and Fatal look only at the writer in use
			async.Flush()
		}
		return true
	}
	var n int
	var err error
	switch {
	case state.native != nil:
		// native writers are safe for concurrent use and frame records
		// themselves
		n, err = state.native.writeLevel(level, line)
	case state.concurrent:
		n, err = state.out.Write(line)
	default:
		n, err = l.writeSerialized(state, line)
	}
	if err == nil && n == len(line) {
		return false
	}
	return l.writeFailed(state, line, level, retried, n, err)
}

// writeFailed deals with a record that the writer in state did not take, or
// not whole, and returns what writeRecord does.
//
// A writer that has been replaced in the meantime may have been closed before
// it saw the record, which then goes to the replacement. A destination that
// replaces itself from its own Write gets one retry, not an endless chain. In
// a closed logger the replacement discards records, so the error is kept.
func (l *Logger) writeFailed(state *outputState, line []byte, level Level, retried bool, n int, err error) bool {
	if async, ok := state.out.(*asyncWriter); ok && l.writer.active.Load() == state {
		// closed by the logger that opened it, while this one still uses it
		n, err = l.writePastQueue(state, async, line, level)
	}
	switch {
	case err == errReplaced:
		return l.writeRecord(line, level, retried)
	case n == 0 && !retried && l.writer.active.Load() != state && !l.writer.closed.Load():
		return l.writeRecord(line, level, true)
	case err == nil && n != len(line):
		err = io.ErrShortWrite
	}
	l.recordWriteErr(err)
	return false
}

// writeSerialized writes through the logger's shared write mutex. The unlock
// is deferred because the destination is caller-supplied and may panic:
// releasing the lock only on the happy path would wedge every later record on
// this logger and all of its copies.
//
// The writer can be replaced while a record waits for the mutex. The old
// destination belongs to its owner again by then, who may have closed it, so
// such a record is not written to it.
func (l *Logger) writeSerialized(state *outputState, line []byte) (int, error) {
	l.writer.writeMu.Lock()
	defer l.writer.writeMu.Unlock()
	if l.writer.active.Load() != state {
		return 0, errReplaced
	}
	return state.out.Write(line)
}

// writePastQueue is writeSerialized for a closed queue. As in
// asyncWriter.writeSerialized, only the last queue takes the write mutex.
func (l *Logger) writePastQueue(state *outputState, async *asyncWriter, line []byte, level Level) (int, error) {
	if _, queued := async.out.(*asyncWriter); !queued {
		async.writeMu.Lock()
		defer async.writeMu.Unlock()
	}
	if l.writer.active.Load() != state {
		return 0, errReplaced
	}
	return async.writeOut(line, level)
}

// recordWriteErr stores a writer error for later inspection via
// LastWriteError. Safe to call from background writer goroutines.
func (l *Logger) recordWriteErr(err error) {
	if err == nil || l.writeErr == nil {
		return
	}
	text := errorText(err) // before locking: the method is the destination's
	box := l.writeErr
	box.mu.Lock()
	box.err = err
	// ErrWriteDropped is always reported, so the cap does not apply to it. It
	// has one text, so it adds one entry at most.
	full := len(box.pending) >= maxPendingWriteErrors && err != ErrWriteDropped
	if full || slices.Contains(box.texts, text) {
		box.suppressed++
	} else {
		box.pending, box.texts = append(box.pending, err), append(box.texts, text)
	}
	box.mu.Unlock()
}

func (l *Logger) takeWriteError() error {
	if l.writeErr == nil {
		return nil
	}
	box := l.writeErr
	box.mu.Lock()
	pending, suppressed := box.pending, box.suppressed
	box.pending, box.texts, box.suppressed = nil, nil, 0
	box.mu.Unlock()
	err := errors.Join(pending...)
	if len(pending) == 1 {
		err = pending[0]
	}
	if suppressed > 0 {
		return fmt.Errorf("%w (and %d further write errors)", err, suppressed)
	}
	return err
}

// Dropped returns the number of records rejected by overflow-drop policy.
// DestinationStats has the numbers of the destinations.
func (l *Logger) Dropped() uint64 { return l.writer.dropped.Load() }
func Dropped() uint64             { return Default().Dropped() }

// LastWriteError returns the most recent error returned by the logger's
// output writer, or nil if all writes have succeeded. Errors from async
// and ring-buffer background writes are also recorded here.
func (l *Logger) LastWriteError() error {
	if l.writeErr == nil {
		return nil
	}
	l.writeErr.mu.Lock()
	defer l.writeErr.mu.Unlock()
	return l.writeErr.err
}

// LastWriteError returns the most recent write error of the default logger.
func LastWriteError() error {
	return Default().LastWriteError()
}

func (l *Logger) copy() *Logger {
	// copy fields individually, sharing the mutex pointer so copies
	// serialize writes against the original logger
	nl := &Logger{
		ctx:      l.ctx,
		err:      l.err,
		writer:   l.writer,
		writeErr: l.writeErr,
	}
	// derive the level from the same snapshot the copy carries so the two
	// gates in newEventContextAt cannot disagree in the copy
	cfg := l.config.Load()
	nl.config.Store(cfg)
	nl.level.Store(int32(l.writer.destinations.Load().gate(cfg.level)))
	nl.fields = append([]field(nil), l.fields...)
	return nl
}

// WithContext returns a copy of the default logger carrying ctx.
func WithContext(ctx context.Context) *Logger {
	nl := Default().copy()
	nl.ctx = ctx
	return nl
}
