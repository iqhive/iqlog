package iqlog

// Regression coverage for the caller a record names: explicit callers are
// written whole, a call that no function made names nobody, and the frames of
// the standard library's own logging code are never taken for the caller.

import (
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// EventAt's text is reported as given, at any length. Cutting it changed
// "ledger.go:1284" into "ledger.go:12".
func TestEventAtReportsLongText(t *testing.T) {
	const function = "github.com/some-organisation/some-repository/internal/billing.(*InvoiceReconciliationWorker).processPendingInvoices"
	file := "/home/runner/go/pkg/mod/" + strings.Repeat("d", 74) + "/日本.go:1284"
	for mode, want := range map[CallerPathMode]string{
		CallerPathRelative: function + " " + file,
		CallerPathLong:     function + " " + file,
		CallerPathShort:    function + " " + file,
		CallerPathFile:     file,
	} {
		buf := &syncBuffer{}
		l := MustNew(Config{Writer: buf, CallerPathMode: mode})
		l.EventAt(LevelInfo, function, file).Msg("m")
		if got := buf.String(); got != "INFO ["+want+"] m\n" {
			t.Errorf("mode %d: %q", mode, got)
		}
		buf.Reset()
		l = MustNew(Config{Format: FormatJSON, Writer: buf, CallerPathMode: mode})
		if n := testing.AllocsPerRun(100, func() {
			buf.Reset()
			l.EventAt(LevelInfo, function, file).Msg("m")
		}); n != 0 && !raceEnabled {
			t.Errorf("mode %d: EventAt allocated %.0f times", mode, n)
		}
		rec := lastJSONMap(t, buf)
		if rec["file"] != file || mode != CallerPathFile && rec["func"] != function {
			t.Errorf("mode %d: %v", mode, rec)
		}
	}
}

//go:noinline
func callerTestPanics() { panic("boom") }

//go:noinline
func callerTestExits() { runtime.Goexit() }

//go:noinline
func callerTestReturns() {}

//go:noinline
func deferNative(l *Logger, step func()) {
	defer l.Info("done")
	step()
}

//go:noinline
func deferNativeInClosure(l *Logger, step func()) {
	defer func() { l.Info("done") }()
	step()
}

//go:noinline
func deferSlog(l *slog.Logger, step func()) {
	defer l.Info("done")
	step()
}

//go:noinline
func deferStd(l *log.Logger, step func()) {
	defer l.Println("done")
	step()
}

// A log call that was deferred by itself is made by the runtime when the
// function panics or ends its goroutine. The next function on the stack is the
// one that panicked, which logged nothing.
func TestDeferredCallDoesNotNameWhatPanicked(t *testing.T) {
	buf := &syncBuffer{}
	l := MustNew(Config{Writer: buf, CallerDepth: 1})
	sl := slog.New(l.SlogHandler())
	std := slog.NewLogLogger(l.SlogHandler(), slog.LevelInfo)
	for _, tc := range []struct {
		name string
		run  func(step func())
		step func()
		want string // the function named, "" for none
	}{
		{"native, panic", func(step func()) { deferNative(l, step) }, callerTestPanics, ""},
		{"native, Goexit", func(step func()) { deferNative(l, step) }, callerTestExits, ""},
		{"native, return", func(step func()) { deferNative(l, step) }, callerTestReturns, "deferNative "},
		{"closure, panic", func(step func()) { deferNativeInClosure(l, step) }, callerTestPanics, "deferNativeInClosure.func1 "},
		{"closure, Goexit", func(step func()) { deferNativeInClosure(l, step) }, callerTestExits, "deferNativeInClosure.func1 "},
		{"slog, panic", func(step func()) { deferSlog(sl, step) }, callerTestPanics, ""},
		{"slog, Goexit", func(step func()) { deferSlog(sl, step) }, callerTestExits, ""},
		{"slog, return", func(step func()) { deferSlog(sl, step) }, callerTestReturns, "deferSlog "},
		{"log, panic", func(step func()) { deferStd(std, step) }, callerTestPanics, ""},
		{"log, Goexit", func(step func()) { deferStd(std, step) }, callerTestExits, ""},
	} {
		buf.Reset()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = recover() }()
			tc.run(tc.step)
		}()
		<-done
		got := buf.String()
		if tc.want == "" && got != "INFO done\n" || !strings.Contains(got, tc.want) || !strings.HasSuffix(got, "done\n") {
			t.Errorf("%s: %q, want the caller %q", tc.name, got, tc.want)
		}
	}
}

// callerTestMiddleware is ordinary slog middleware, which passes a record on
// with its program counter.
type callerTestMiddleware struct{ slog.Handler }

func (m callerTestMiddleware) Handle(ctx context.Context, r slog.Record) error {
	r.AddAttrs(slog.Int("trace", 1))
	return m.Handler.Handle(ctx, r)
}

// The program counter of a record lies in the runtime when a go statement or a
// panic made the call. The middleware that is on the stack instead did not.
func TestRuntimeCounterDoesNotNameMiddleware(t *testing.T) {
	lines := make(callerTestLines, 1)
	l := MustNew(Config{Writer: lines, CallerDepth: 1})
	for name, sl := range map[string]*slog.Logger{
		"direct":     slog.New(l.SlogHandler()),
		"middleware": slog.New(callerTestMiddleware{l.SlogHandler()}),
	} {
		go sl.Info("done")
		if got := <-lines; !strings.HasPrefix(got, "INFO ") || strings.Contains(got, "[") {
			t.Errorf("%s, go statement: %q", name, got)
		}
		go func() {
			defer func() { _ = recover() }()
			deferSlog(sl, callerTestPanics)
		}()
		if got := <-lines; !strings.HasPrefix(got, "INFO ") || strings.Contains(got, "[") {
			t.Errorf("%s, panic: %q", name, got)
		}
	}
}

type callerTestLines chan string

func (c callerTestLines) Write(p []byte) (int, error) {
	c <- string(p)
	return len(p), nil
}

type callerTestValuer struct{ l *Logger }

func (v callerTestValuer) LogValue() slog.Value {
	v.l.Info("inside")
	return slog.StringValue("v")
}

//go:noinline
func resolvesValue(l *Logger) { _ = slog.AnyValue(callerTestValuer{l}).Resolve() }

//go:noinline
func walksRecord(l *Logger) {
	var r slog.Record
	r.AddAttrs(slog.Int("a", 1))
	r.Attrs(func(slog.Attr) bool { l.Info("inside"); return true })
}

// Counted two functions out, slog's own methods are skipped whatever their
// receiver, like the rest of the standard library's logging code.
func TestSlogMethodsAreNotTheCaller(t *testing.T) {
	buf := &syncBuffer{}
	l := MustNew(Config{Writer: buf, CallerDepth: 2})
	for want, call := range map[string]func(*Logger){"resolvesValue ": resolvesValue, "walksRecord ": walksRecord} {
		buf.Reset()
		call(l)
		if got := buf.String(); !strings.Contains(got, want) {
			t.Errorf("%q does not name %s", got, want)
		}
	}
}

// A captured name is cut at 100 bytes, but not inside a character.
func TestCapturedCallerIsCutBetweenCharacters(t *testing.T) {
	for width := range 4 {
		var data callerData
		data.set(strings.Repeat("p", width)+strings.Repeat("日", 40), "/src/"+strings.Repeat("f", width)+strings.Repeat("本", 40)+".go", 1284)
		name, file := string(data.callerFunc[:data.callerFuncLen]), string(data.callerFile[:data.callerFileLen])
		if !utf8.ValidString(name) || len(name) > callerDataMaxLen || len(name) < callerDataMaxLen-2 {
			t.Errorf("function name of %d bytes: %q", len(name), name)
		}
		if !utf8.ValidString(file) || len(file) > callerDataMaxLen || len(file) < callerDataMaxLen-2 || !strings.HasSuffix(file, ":1284") {
			t.Errorf("file of %d bytes: %q", len(file), file)
		}
	}
}

// Every second gives a valid record, also as the first that an event stamps:
// time.Unix(math.MinInt64, 0) is what a NaN epoch converts to on amd64, and it
// used to match the marker of an event that had stamped nothing.
func TestFirstTimestampOfAnEvent(t *testing.T) {
	for _, sec := range []int64{math.MinInt64, math.MinInt64 + 1, math.MaxInt64, 0, -1, 1787680992} {
		when := time.Unix(sec, 0)
		buf := &syncBuffer{}
		l := MustNew(Config{Format: FormatJSON, Writer: buf, JSONTimeMode: JSONTimeUTC, Now: func() time.Time { return when }})
		// two collections empty the event pool, so that the events are new
		runtime.GC()
		runtime.GC()
		first, second := l.InfoEvent(), l.InfoEvent()
		first.Msg("m")
		second.Msg("m")
		for line := range strings.Lines(buf.String()) {
			var rec struct{ Time string }
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Errorf("second %d: %v in %q", sec, err, line)
				continue
			}
			if want := when.UTC().Format("2006-01-02T15:04:05.000000Z07:00"); rec.Time != want {
				t.Errorf("second %d: time %q, want %q", sec, rec.Time, want)
			}
		}
	}
}
