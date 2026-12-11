package iqlog

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"sync"
)

var (
	// errNativeLogUnsupported is returned when Config.NativeLog is set on a
	// platform without a native system log writer.
	errNativeLogUnsupported = errors.New("iqlog: native system log is not supported on this platform")
	// errNativeLogUnavailable is returned when the platform native system log
	// cannot be opened.
	errNativeLogUnavailable = errors.New("iqlog: native system log is unavailable")
	// errNativeLogCGO is returned on macOS builds without cgo; os_log is a C
	// API and cannot be reached with CGO_ENABLED=0.
	errNativeLogCGO = errors.New("iqlog: native system log on macOS requires cgo (CGO_ENABLED=1)")
)

// levelWriter is implemented by destinations that take a record's level along
// with its text.
type levelWriter interface {
	writeLevel(level Level, p []byte) (int, error)
}

// nativeLogWriter is implemented by the platform-native system log writers
// (os_log on macOS, the Event Log on Windows). It is level-aware so records
// keep their severity in the system log, and releasable so writer
// replacement and Close free the platform handle.
type nativeLogWriter interface {
	io.Writer
	levelWriter
	release()
}

// opener is embedded in the handles iqlog opens itself and records which
// logger did. Config().Writer and GetWriter() hand a handle out, so another
// logger may be writing to it, and that logger must not release it.
type opener struct{ state *writerState }

func (o opener) openedBy(ws *writerState) bool { return o.state == ws }

// ownedWriter wraps a writer this package opened itself, currently the syslog
// connection dialled by prepareSyslog. Caller-supplied writers must never be
// closed by the logger, so ownership is recorded here rather than inferred
// from an io.Closer assertion: retireWriter closes only what iqlog opened.
type ownedWriter struct {
	io.Writer
	closer io.Closer
	opener
	// tag is the syslog tag the connection was dialled with.
	tag string
	// mu makes release wait for a write in progress, and closed makes it
	// terminal. The syslog writer underneath re-dials on the first Write after
	// Close, and a connection opened that way has no owner left to close it,
	// so a late write is refused instead.
	mu     sync.Mutex
	closed bool
}

// Write refuses to write once the connection has been released, so a
// stale writer handle cannot silently reopen a connection nobody closes.
func (w *ownedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, ErrClosed
	}
	return w.Writer.Write(p)
}

// release satisfies the releasable interface retireWriter looks for.
func (w *ownedWriter) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		_ = w.closer.Close()
	}
}

// sameWriter reports whether a and b are the same writer.
//
// Comparing two io.Writer values directly panics when their dynamic type is
// identical and not comparable, which a caller-supplied writer may well be:
// any struct with a slice, map, or func field qualifies, and so does one whose
// interface field holds such a value. Writer identity is only ever used to
// skip work that is harmless to repeat, so a writer that cannot be compared is
// simply reported as different.
func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.ValueOf(a).Comparable() && a == b
}

// retireWriter shuts down a writer ws no longer uses: its queue is drained and
// stopped, and a native system log handle or connection it opened itself is
// released unless keep still uses the same underlying writer. That reuse
// happens legitimately when Config().Writer or GetWriter() is fed back into
// SetConfig or the Set*Writer methods, and releasing the handle then would
// leave the logger silently dead.
//
// A queue or handle that another logger opened stays open, because that logger
// may still be using it. The records ws put in such a queue are written before
// retireWriter returns, as they are for its own.
//
// Writer identity goes through sameWriter because keep may be a
// caller-supplied value whose type cannot be compared.
func (ws *writerState) retireWriter(old, keep io.Writer) error {
	var err error
	if async, ok := old.(*asyncWriter); ok && async.writeMu == &ws.writeMu {
		err = async.Close()
		old = async.out
	}
	if async, ok := old.(*asyncWriter); ok {
		async.Flush()
		return err
	}
	if handle, ok := old.(interface{ openedBy(*writerState) bool }); ok && !handle.openedBy(ws) {
		return err
	}
	if handle, ok := old.(interface{ release() }); ok && !sameWriter(old, behindQueues(keep)) {
		handle.release()
	}
	return err
}

// nativeSeverity abstracts platform-native severity levels so the level
// mapping is testable on every platform.
type nativeSeverity uint8

const (
	nativeSeverityDebug nativeSeverity = iota
	nativeSeverityInfo
	nativeSeverityNotice
	nativeSeverityError
	nativeSeverityFault
)

// nativeSeverityFor maps iqlog levels onto native severities. Unknown levels
// (including writes through the plain io.Writer interface) map to notice,
// the lowest severity both platforms persist by default.
func nativeSeverityFor(level Level) nativeSeverity {
	switch level {
	case LevelTrace, LevelDebug:
		return nativeSeverityDebug
	case LevelInfo:
		return nativeSeverityInfo
	case LevelWarn:
		return nativeSeverityNotice
	case LevelError:
		return nativeSeverityError
	case LevelPanic, LevelFatal:
		return nativeSeverityFault
	default:
		return nativeSeverityNotice
	}
}

// sanitizeSyslogTag replaces control bytes and RFC 3164-unsafe bytes in a
// syslog tag. The tag is written into the record header ahead of the message,
// so a newline in it splits one datagram into what a line-oriented collector
// reads as two records, and spaces, brackets, colons, and angle brackets can
// distort or spoof the header. ApplicationName often comes from a config file
// or the environment, so it is not trusted to be a bare identifier.
func sanitizeSyslogTag(tag string) string {
	needs := false
	for i := 0; i < len(tag); i++ {
		if isSyslogTagUnsafe(tag[i]) {
			needs = true
			break
		}
	}
	if !needs {
		return tag
	}
	out := []byte(tag)
	for i, c := range out {
		if isSyslogTagUnsafe(c) {
			out[i] = '_'
		}
	}
	return string(out)
}

// isSyslogTagUnsafe reports whether a byte must not appear in a syslog tag:
// C0 controls, DEL, and the RFC 3164 header delimiters space, '[', ']', ':',
// '<', and '>'. Only these ASCII bytes are replaced; high-bit UTF-8 bytes pass
// through unchanged.
func isSyslogTagUnsafe(c byte) bool {
	if c < 0x20 || c == 0x7f {
		return true
	}
	switch c {
	case ' ', '[', ']', ':', '<', '>':
		return true
	}
	return false
}

// trimRecordNewline drops the single trailing newline the record encoders
// append; system log APIs frame records themselves.
func trimRecordNewline(p []byte) []byte {
	if n := len(p); n > 0 && p[n-1] == '\n' {
		return p[:n-1]
	}
	return p
}

// nativeMessage prepares a record for a system log API: it trims the
// trailing newline and escapes NUL bytes, which would otherwise truncate the
// C string handed to os_log or make the Event Log UTF-16 conversion reject
// the whole record. The console sanitizer only escapes CR and LF, so NUL can
// reach this point through logged values. Returns p's storage unchanged in
// the common NUL-free case.
func nativeMessage(p []byte) []byte {
	msg := trimRecordNewline(p)
	if bytes.IndexByte(msg, 0) < 0 {
		return msg
	}
	out := make([]byte, 0, len(msg)+8)
	for _, b := range msg {
		if b == 0 {
			out = append(out, '\\', '0')
		} else {
			out = append(out, b)
		}
	}
	return out
}
