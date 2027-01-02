package iqlog

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// recorder keeps every record it gets and notices overlapping Write calls. A
// call waits while gate is not nil and open, takes as long as delay, and fails
// with err.
type recorder struct {
	gate  chan struct{}
	delay time.Duration
	err   error

	busy       atomic.Bool
	overlapped atomic.Bool
	mu         sync.Mutex
	records    []string
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.busy.Swap(true) {
		r.overlapped.Store(true)
	}
	defer r.busy.Store(false)
	if r.gate != nil {
		<-r.gate
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	if r.err != nil {
		return 0, r.err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, string(p))
	return len(p), nil
}

func (r *recorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

func (r *recorder) text() string { return strings.Join(r.got(), "") }

// logEverything uses every way to log and every kind of field.
func logEverything(l *Logger) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 678_901_234, time.UTC)
	l = l.WithFields(map[string]any{"service": "api", "nested": map[string]int{"z": 1}}).WithContext(context.Background())
	l.Trace("trace")
	l.DebugEvent().Str("only", "debug").Msg("debug")
	l.InfoEvent().Str("text", "a\"b\n\x1b[31m\xff").Int("int", -1).Int64("int64", 2).Uint("uint", 3).Uint64("uint64", 4).
		Bool("bool", true).Float32("float32", 1.5).Float64("float64", math.Inf(1)).Duration("duration", time.Second).
		Time("time", now).Bytes("bytes", []byte("hi")).Err(errors.New("boom")).Stringer("stringer", now).
		RawJSON("raw", []byte("{\"a\":\n1}")).RawJSON("bad", []byte("{")).
		Any("nil", nil).Any("map", map[string]int{"z": 1}).Any("error", errors.New("x\ny")).Any("nan", math.NaN()).
		Any("struct", struct {
			X int
			y map[string]int
		}{1, nil}).Any("unsupported", make(chan int)).Msg("every field \x1b[31m\n\u009b")
	l.Warn("arguments", 1, "two\n", 3.5, map[string]int{"k": 1}, errors.New("four"), nil)
	l.Errorf("formatted %d %q %v", 7, "q\n", []string{"a"})
	l.Errorf("no arguments")
	l.Println("line", 1)
	l.WithError(errors.New("attached")).Info("with error")
	l.EventAt(LevelInfo, "some.Function", "file.go:1").Msg("explicit caller")

	h := l.SlogHandler().WithAttrs([]slog.Attr{slog.Int("with", 1), slog.Any("map", map[string]int{"a": 1})}).WithGroup("g")
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelError} {
		if h.Enabled(context.Background(), level) {
			for _, at := range []time.Time{now.Add(time.Hour), {}} {
				r := slog.NewRecord(at, level, "slog", 0)
				r.AddAttrs(slog.String("k", "v\n"), slog.Group("in", "n", 1), slog.Any("error", errors.New("x")),
					slog.Any("value", sluggish{}), slog.Any("raw", []byte("hi")), slog.Time("time", now))
				_ = h.Handle(context.Background(), r)
			}
		}
	}
}

// sluggish resolves to a group with another LogValuer in it.
type sluggish struct{ depth int }

func (s sluggish) LogValue() slog.Value {
	if s.depth == 0 {
		return slog.GroupValue(slog.Int("one", 1), slog.Any("inner", sluggish{1}))
	}
	return slog.StringValue("inner value")
}

// writeEverything returns what logEverything writes under cfg, for the logger
// and for each destination.
func writeEverything(t *testing.T, cfg Config) (own []string, destinations [][]string) {
	t.Helper()
	w := &recorder{}
	cfg.Writer, cfg.Destinations = w, slices.Clone(cfg.Destinations)
	for i := range cfg.Destinations {
		cfg.Destinations[i].Writer = &recorder{}
	}
	l := MustNew(cfg)
	logEverything(l)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	for _, d := range cfg.Destinations {
		destinations = append(destinations, d.Writer.(*recorder).got())
	}
	return w.got(), destinations
}

func sameRecords(t *testing.T, name string, got, want []string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			t.Fatalf("%s, record %d:\n got %q\nwant %q", name, i, got[i], want[i])
		}
	}
	t.Fatalf("%s: got %d records, want %d", name, len(got), len(want))
}

// Each destination must get, byte for byte, what a separate logger with its
// format and level would have written, whatever the other outputs ask for.
func TestDestinationsGetWhatSeparateLoggersWrite(t *testing.T) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 678_901_234, time.UTC)
	extract := func(context.Context) map[string]any { return map[string]any{"trace": "t1"} }
	for name, base := range map[string]Config{
		"times":         {IncludeTime: true, JSONTimeMode: JSONTimeUTC, CallerDepth: 1, ContextExtractor: extract},
		"no times":      {EscapeFieldNames: true, CallerDepth: 2, CallerPathMode: CallerPathFile},
		"console times": {IncludeTime: true},
		"JSON times":    {JSONTimeMode: JSONTimeUTC, CallerDepth: 1, CallerPathMode: CallerPathLong},
		"custom times":  {IncludeTime: true, JSONTimeMode: JSONTimeCustom, TimestampLayout: "nanoseconds"},
	} {
		base.Now = func() time.Time { return now }
		alone := map[Format]map[Level][]string{FormatConsole: {}, FormatJSON: {}}
		for format, records := range alone {
			for _, level := range []Level{LevelTrace, LevelDebug, LevelInfo, LevelWarn, LevelError, LevelFatal + 1} {
				cfg := base
				cfg.Format, cfg.Level = format, level
				records[level], _ = writeEverything(t, cfg)
			}
		}
		for _, format := range []Format{FormatConsole, FormatJSON} {
			for _, level := range []Level{LevelDebug, LevelInfo, LevelError, LevelFatal + 1} {
				for _, destinations := range [][]Destination{
					{{Format: FormatConsole}},
					{{Format: FormatJSON}},
					{{Format: FormatJSON, Level: LevelDebug}, {Format: FormatConsole, Level: LevelError}},
					{{Format: FormatConsole, Level: LevelTrace}, {Format: FormatJSON, Level: LevelWarn}, {Format: FormatJSON}},
					{{Format: FormatJSON, Level: LevelFatal + 1}, {Format: FormatConsole, Level: LevelInfo}, {Format: FormatConsole}, {Format: FormatJSON, Level: LevelInfo}},
				} {
					cfg := base
					cfg.Format, cfg.Level, cfg.Destinations = format, level, destinations
					own, others := writeEverything(t, cfg)
					setup := fmt.Sprintf("%s, format %d, level %v, %+v", name, format, level, destinations)
					sameRecords(t, setup+": logger", own, alone[format][level])
					for i, d := range destinations {
						sameRecords(t, fmt.Sprintf("%s: destination %d", setup, i), others[i], alone[d.Format][cmp.Or(d.Level, level)])
					}
				}
			}
		}
	}
}

// The real clock is read once for a record, so both formats show the same time.
func TestBothFormatsShowTheSameTime(t *testing.T) {
	for _, layout := range []string{"", "nanoseconds"} {
		console, json := &recorder{}, &recorder{}
		cfg := Config{Writer: console, IncludeTime: true, TimestampLayout: layout, JSONTimeMode: JSONTimeUTC, Destinations: []Destination{{Writer: json, Format: FormatJSON}}}
		if layout != "" {
			cfg.JSONTimeMode = JSONTimeCustom
		}
		l := MustNew(cfg)
		before := time.Now().Truncate(time.Microsecond)
		for range 1000 {
			l.Info("m")
		}
		_ = l.Close()
		finer := false
		for i, record := range json.got() {
			text, _, _ := strings.Cut(strings.TrimPrefix(record, `{"time":"`), `"`)
			at, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				t.Fatal(err)
			}
			if at.Before(before) || time.Since(at) < 0 {
				t.Fatalf("record %d has the time %v, logged after %v", i, at, before)
			}
			before = at
			finer = finer || at.Nanosecond()%1000 != 0
			if want := "[" + at.Local().Format(l.Config().TimestampLayout) + "] INFO m\n"; console.got()[i] != want {
				t.Fatalf("got %q and %q", console.got()[i], record)
			}
		}
		// The clock of macOS has whole microseconds only, and that of Windows
		// stands still for so long that all records can have the same time.
		if wantFiner := layout == "nanoseconds"; finer != wantFiner && (finer || runtime.GOOS == "linux") {
			t.Errorf("layout %q: times finer than a microsecond: %v", layout, finer)
		}
	}
}

// The clock is read once for a record, and not at all if no output shows it.
func TestClockIsReadOncePerRecord(t *testing.T) {
	for _, test := range []struct {
		console       bool
		json          JSONTimeMode
		debug, inBoth int
	}{{true, JSONTimeUTC, 1, 1}, {true, JSONTimeDisabled, 0, 1}, {false, JSONTimeUTC, 1, 1}, {false, JSONTimeDisabled, 0, 0}} {
		read := 0
		l := MustNew(Config{Writer: io.Discard, IncludeTime: test.console, JSONTimeMode: test.json, Now: func() time.Time { read++; return time.Unix(0, 0) },
			Destinations: []Destination{{Writer: io.Discard, Format: FormatJSON, Level: LevelDebug}}})
		l.Debug("only as JSON")
		debug := read
		l.Info("in both formats")
		if debug != test.debug || read-debug != test.inBoth {
			t.Errorf("%+v: read %d and %d times", test, debug, read-debug)
		}
		_ = l.Close()
	}
}

// A record is not built in a format that nobody wants at its level.
func TestOnlyWantedFormatsAreBuilt(t *testing.T) {
	l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: io.Discard, Format: FormatJSON, Level: LevelDebug}, {Writer: io.Discard, Format: FormatJSON, Level: LevelError}}})
	defer l.Close()
	j := MustNew(Config{Format: FormatJSON, Level: LevelWarn, Color: true, Writer: io.Discard, Destinations: []Destination{{Writer: io.Discard, Level: LevelError}}})
	defer j.Close()
	for _, test := range []struct {
		e          *Event
		json, both bool
	}{{l.DebugEvent(), true, false}, {l.InfoEvent(), false, true}, {j.WarnEvent(), true, false}, {j.ErrorEvent(), false, true}} {
		if test.e.jsonMode != test.json || (test.e.also != nil) != test.both || test.e.color {
			t.Errorf("%v: JSON %v, both %v, colour %v", test.e.level, test.e.jsonMode, test.e.also != nil, test.e.color)
		}
		test.e.Discard()
	}
}

// counted counts how often its text is asked for.
type counted struct{ asked *int }

func (c counted) text() string               { *c.asked++; return "text" }
func (c counted) String() string             { return c.text() }
func (c counted) LogValue() slog.Value       { return slog.StringValue(c.text()) }
func (c counted) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, c.text()) }

type countedError struct{ counted }

func (c countedError) Error() string { return c.text() }

// What a caller passes in is asked for its text once, and not once per format.
func TestBothFormatsAskForTextOnce(t *testing.T) {
	asked := 0
	c := counted{&asked}
	l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: io.Discard, Format: FormatJSON}}})
	defer l.Close()
	for name, log := range map[string]func(){
		"Stringer": func() { l.InfoEvent().Stringer("k", c).Msg("") },
		"Err":      func() { l.InfoEvent().Err(countedError{c}).Msg("") },
		"Any":      func() { l.InfoEvent().Any("k", countedError{c}).Msg("") },
		"Msgs":     func() { l.InfoEvent().Msgs("", c) },
		"Msgf":     func() { l.InfoEvent().Msgf("%v", c) },
		"Println":  func() { l.Println(c) },
		"slog":     func() { slog.New(l.SlogHandler()).Info("", "k", c) },
	} {
		asked = 0
		if log(); asked != 1 {
			t.Errorf("%s: asked %d times", name, asked)
		}
	}
}

// An event that ends without a record must give back both of its halves.
func TestDiscardWithBothFormats(t *testing.T) {
	w, json := &recorder{}, &recorder{}
	l := MustNew(Config{Writer: w, Level: LevelDebug, ExitFunc: func(int) {}, Destinations: []Destination{{Writer: json, Format: FormatJSON, Level: LevelInfo}}})
	for range 100 {
		e := l.InfoEvent().Str("secret", "discarded").RawJSON("bad", []byte("{"))
		if e.BuildError() == nil {
			t.Fatal("no error for invalid raw JSON")
		}
		e.Discard()
		l.FatalEvent().Str("secret", "discarded").Discard()
		// uses an event again that had both formats
		l.DebugEvent().Str("only", "console").Msg("m")
		l.InfoEvent().Str("k", "v").Msg("m")
	}
	_ = l.Close()
	if got := w.text(); got != strings.Repeat("DBUG only=console m\nINFO k=v m\n", 100) {
		t.Errorf("console: got %.200q", got)
	}
	if got := json.text(); got != strings.Repeat(`{"level":"INFO","k":"v","message":"m"}`+"\n", 100) {
		t.Errorf("JSON: got %.200q", got)
	}
}

// What slog's With is given is read then, in every format that is in use.
func TestSlogWithReadsValuesForEveryDestination(t *testing.T) {
	for _, format := range []Format{FormatConsole, FormatJSON} {
		console, json := &recorder{}, &recorder{}
		l := MustNew(Config{Format: format, Writer: io.Discard, Destinations: []Destination{{Writer: console}, {Writer: json, Format: FormatJSON}}})
		m := map[string]int{"k": 1}
		log := slog.New(l.SlogHandler()).With("m", m)
		m["k"] = 2
		log.Info("m")
		_ = l.Close()
		if console.text() != "INFO m=map[k:1] m\n" || json.text() != `{"level":"INFO","m":{"k":1},"message":"m"}`+"\n" {
			t.Errorf("format %d: got %q and %q", format, console.text(), json.text())
		}
	}
}

// The older methods that change the logger's own format and time leave those
// of the destinations alone.
func TestSetJSONTimeModeBesideDestinations(t *testing.T) {
	w, console, json := &recorder{}, &recorder{}, &recorder{}
	l := MustNew(Config{Writer: w, Destinations: []Destination{{Writer: console}, {Writer: json, Format: FormatJSON}}, Now: func() time.Time { return time.Unix(0, 0) }})
	l.SetJSONTimeMode(JSONTimeUTC)
	l.Info("m")
	_ = l.Close()
	want := `{"time":"1970-01-01T00:00:00.000000Z","level":"INFO","message":"m"}` + "\n"
	if w.text() != want || json.text() != want || console.text() != "INFO m\n" {
		t.Errorf("got %q, %q and %q", w.text(), json.text(), console.text())
	}
}

// IncludeTime is about console records only, but a JSON logger keeps it for its
// console destinations.
func TestIncludeTimeRoundTripBesideConsoleDestination(t *testing.T) {
	for _, given := range []bool{false, true} {
		w := &recorder{}
		l := MustNew(Config{Format: FormatJSON, IncludeTime: given, JSONTimeMode: JSONTimeUTC, Writer: io.Discard, Destinations: []Destination{{Writer: w}}})
		if err := l.SetConfig(l.Config()); err != nil {
			t.Fatal(err)
		}
		if got := l.Config().IncludeTime; got != given {
			t.Errorf("IncludeTime: got %v, want %v", got, given)
		}
		l.Info("m")
		_ = l.Close()
		if shows := strings.HasPrefix(w.text(), "["); shows != given {
			t.Errorf("IncludeTime %v: got %q", given, w.text())
		}
	}
}

func TestDestinationLevels(t *testing.T) {
	own, low, high, same := &recorder{}, &recorder{}, &recorder{}, &recorder{}
	l := MustNew(Config{Writer: own, Destinations: []Destination{{Writer: low, Level: LevelDebug}, {Writer: high, Level: LevelError}, {Writer: same}}})
	defer l.Close()
	logAll := func(l *Logger) string {
		for _, w := range []*recorder{own, low, high, same} {
			w.mu.Lock()
			w.records = nil
			w.mu.Unlock()
		}
		for level := LevelTrace; level <= LevelError; level++ {
			l.Event(level).Msg(level.String())
		}
		_ = l.Flush()
		var got []string
		for _, w := range []*recorder{own, low, high, same} {
			got = append(got, fmt.Sprint(len(w.got())))
		}
		return strings.Join(got, " ")
	}
	if got := logAll(l); got != "3 4 1 3" {
		t.Errorf("at info: got %s", got)
	}
	if l.Level() != LevelInfo || l.Config().Level != LevelInfo || !l.Enabled(LevelDebug) || l.Enabled(LevelTrace) {
		t.Errorf("level %v, debug %v, trace %v", l.Level(), l.Enabled(LevelDebug), l.Enabled(LevelTrace))
	}
	derived := l.WithFields(nil)
	l.SetLevel(LevelError)
	if got := logAll(l); got != "1 4 1 1" || !l.Enabled(LevelDebug) {
		t.Errorf("at error: got %s", got)
	}
	l.SetLevel(LevelTrace)
	if got := logAll(l); got != "5 4 1 5" || !l.Enabled(LevelTrace) {
		t.Errorf("at trace: got %s", got)
	}
	l.SetLevel(LevelFatal + 1)
	if got := logAll(l); got != "0 4 1 0" {
		t.Errorf("off: got %s", got)
	}
	if got := logAll(derived); got != "3 4 1 3" {
		t.Errorf("a copy from before SetLevel: got %s", got)
	}
	if got := logAll(l.WithError(nil)); got != "0 4 1 0" {
		t.Errorf("a copy from after SetLevel: got %s", got)
	}

	// what the destinations asked for must not reach the logger's own writer
	// once they are gone, not even through a copy that still knows them
	cfg := derived.Config()
	cfg.Destinations = nil
	early := derived.WithFields(nil)
	if err := derived.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := logAll(early); got != "3 0 0 0" || derived.Enabled(LevelDebug) {
		t.Errorf("without destinations: got %s", got)
	}

	// without a level of its own, a destination asks for nothing more
	cfg.Level, cfg.Destinations = LevelFatal, []Destination{{Writer: same}}
	if err := derived.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if derived.Enabled(LevelError) || derived.ErrorEvent() != nil || early.DebugEvent() != nil {
		t.Error("a record that no output wants is built")
	}
}

func TestDestinationConfigurationErrors(t *testing.T) {
	var nilFile *os.File
	for name, d := range map[string]Destination{
		"no writer":      {},
		"nil writer":     {Writer: nilFile},
		"negative size":  {Writer: io.Discard, BufferSize: -1},
		"huge size":      {Writer: io.Discard, BufferSize: maxBufferSize + 1},
		"sync policy":    {Writer: io.Discard, OverflowPolicy: OverflowSync},
		"unknown policy": {Writer: io.Discard, OverflowPolicy: OverflowSync + 1},
		"unknown format": {Writer: io.Discard, Format: FormatJSON + 1},
		"no layout":      {Writer: io.Discard, Format: FormatJSON},
	} {
		l, err := New(Config{Writer: io.Discard, JSONTimeMode: JSONTimeCustom, Destinations: []Destination{{Writer: io.Discard}, d}})
		if err == nil {
			_ = l.Close()
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "Destinations[1]") {
			t.Errorf("%s: %q does not say which destination", name, err)
		}
	}
}

func TestDestinationConfigRoundTrip(t *testing.T) {
	first, second := &recorder{}, &recorder{}
	given := []Destination{{Writer: first, Level: LevelDebug, OverflowPolicy: OverflowDrop}, {Writer: second, Format: FormatJSON, Level: Level(-3), BufferSize: 5}}
	l := MustNew(Config{Writer: io.Discard, Destinations: given})
	defer l.Close()
	if given[0].BufferSize != 0 || given[1].Level != Level(-3) {
		t.Errorf("New changed the caller's slice: %+v", given)
	}
	given[0] = Destination{} // the logger has a copy
	want := []Destination{{Writer: first, Level: LevelDebug, BufferSize: 1000, OverflowPolicy: OverflowDrop}, {Writer: second, Format: FormatJSON, Level: LevelTrace, BufferSize: 5}}
	if got := l.Config().Destinations; !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
	l.Config().Destinations[0] = Destination{}
	queues := l.writer.destinations.Load().outputs()
	l.Info("one")
	for range 3 {
		if err := l.SetConfig(l.Config()); err != nil {
			t.Fatal(err)
		}
	}
	if got := l.Config().Destinations; !slices.Equal(got, want) {
		t.Errorf("after SetConfig: got %+v", got)
	}
	if !slices.Equal(l.writer.destinations.Load().outputs(), queues) {
		t.Error("SetConfig(Config()) replaced the queues")
	}
	l.Info("two")
	_ = l.Flush()
	if got := l.DestinationStats(); !slices.Equal(got, []DestinationStats{{Sent: 2}, {Sent: 2}}) {
		t.Errorf("got %+v", got)
	}
	if MustNew(Config{Writer: io.Discard}).DestinationStats() != nil {
		t.Error("counts without destinations")
	}
}

func TestDestinationColor(t *testing.T) {
	pty := openPTY(t)
	detected := func(cfg Config) string {
		cfg.Writer, cfg.Destinations = io.Discard, []Destination{{Writer: pty}, {Writer: &bytes.Buffer{}}, {Writer: pty, Format: FormatJSON}}
		l := MustNew(cfg)
		defer l.Close()
		set := l.writer.destinations.Load()
		return fmt.Sprint(set.all[0].color, set.all[1].color, set.all[2].color, set.color)
	}
	for name, test := range map[string]struct {
		cfg  Config
		want string
	}{
		"default": {Config{}, "true false false true"}, "JSON logger": {Config{Format: FormatJSON}, "true false false true"},
		"Color": {Config{Color: true}, "true false false true"}, "DisableColor": {Config{DisableColor: true}, "false false false false"},
	} {
		if got := detected(test.cfg); got != test.want {
			t.Errorf("%s: got %s, want %s", name, got, test.want)
		}
	}

	// one logger that shares the destinations has no colour, and the other does
	l := MustNew(Config{Writer: io.Discard, Color: true, Destinations: []Destination{{Writer: pty}}})
	quiet := l.WithFields(nil)
	quiet.SetUseColor(false)
	if err := quiet.SetConfig(quiet.Config()); err != nil {
		t.Fatal(err)
	}
	if !l.writer.destinations.Load().all[0].color {
		t.Error("a logger without colour has turned it off for the other one")
	}
	_ = l.Close()

	// the escapes that come from the caller and the layout are text
	colored := `[03\x1b] ` + string(ansiColourPrefix(LevelInfo)) + "\x1b[32m" + `[some\x1b[31m file.go\x1b]` + "\x1b[0m " + `k=v \x1b[31m` + "\n"
	plain := `[03\x1b] ` + string(levelPrefix(LevelInfo)) + `[some\x1b[31m file.go\x1b] k=v \x1b[31m` + "\n"
	inJSON := `{"level":"INFO","func":"some\u001b[31m","file":"file.go\u001b","k":"v","message":"\u001b[31m"}` + "\n"
	// own, first and second say whether the logger's writer and the two
	// destinations are terminals, and json whether the logger writes JSON
	for _, test := range []struct{ json, forced, own, first, second bool }{
		{}, {own: true}, {first: true}, {second: true}, {first: true, second: true}, {own: true, second: true},
		{own: true, first: true, second: true}, {forced: true}, {forced: true, second: true},
		{json: true}, {json: true, own: true}, {json: true, own: true, first: true}, {json: true, forced: true}, {json: true, forced: true, second: true},
	} {
		own, first, second, other := &recorder{}, &recorder{}, &recorder{}, &recorder{}
		cfg := Config{Writer: own, IncludeTime: true, TimestampLayout: "15\x1b", Color: test.forced, Now: func() time.Time { return time.Date(2027, 1, 2, 3, 4, 5, 6000, time.UTC) },
			Destinations: []Destination{{Writer: first}, {Writer: second}, {Writer: other, Format: FormatJSON}}}
		if test.json {
			cfg.Format = FormatJSON
		}
		l := MustNew(cfg)
		state := *l.writer.active.Load()
		state.terminal = test.own
		l.writer.active.Store(&state)
		set := l.writer.destinations.Load()
		set.all[0].color, set.all[1].color, set.color = test.first, test.second, test.first || test.second
		l.EventAt(LevelInfo, "some\x1b[31m", "file.go\x1b").Str("k", "v").Msg("\x1b[31m")
		_ = l.Flush()
		for name, output := range map[string]struct {
			w           *recorder
			json, color bool
		}{"logger": {own, test.json, test.own || test.forced}, "first": {first, false, test.first}, "second": {second, false, test.second}, "other": {other, true, false}} {
			want := plain
			if output.color {
				want = colored
			}
			if output.json {
				want = inJSON
			}
			if got := output.w.text(); got != want {
				t.Errorf("%+v: %s got %q, want %q", test, name, got, want)
			}
		}
		l.SetUseColor(false)
		l.Info("m")
		_ = l.Close()
		if all := own.got()[1] + first.got()[1] + second.got()[1]; strings.Contains(all, "\x1b") {
			t.Errorf("%+v: colour after SetUseColor(false): %q", test, all)
		}
	}
}

// One destination that hangs, one that fails and one that panics must not take
// anything from the others, and the program loses a second in total.
func TestBrokenDestinationsHoldUpNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hangs := &recorder{gate: make(chan struct{})}
		errFull := errors.New("disk full")
		own, good := &recorder{}, &recorder{}
		l := MustNew(Config{Writer: own, Destinations: []Destination{
			{Writer: hangs, BufferSize: 4},
			{Writer: &recorder{err: errFull}},
			{Writer: writerFunc(func([]byte) (int, error) { panic("broken") })},
			{Writer: writerFunc(func(p []byte) (int, error) { return len(p) - 1, nil })},
			{Writer: good, BufferSize: 1},
		}})
		const records = 1000
		log := func() time.Duration {
			start := time.Now()
			for i := range records {
				l.Infof("record %d", i)
			}
			return time.Since(start)
		}
		if took := log(); took != destinationRoomWait {
			t.Errorf("logging took %v, want one wait of %v", took, destinationRoomWait)
		}
		if took := log(); took != 0 {
			t.Errorf("logging to a destination known to hang took %v", took)
		}
		start := time.Now()
		err := l.Flush()
		if took := time.Since(start); took != destinationDrainWait {
			t.Errorf("Flush took %v", took)
		}
		for _, want := range []string{
			"buffer is full (Destinations[0])", "records not written in time: 5 (Destinations[0])", "disk full (Destinations[1])",
			"log writer panicked: broken (Destinations[2])", "short write (Destinations[3])",
		} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Flush does not say %q: %v", want, err)
			}
		}
		if !errors.Is(err, errFull) || !errors.Is(err, ErrWriteDropped) {
			t.Errorf("Flush hides the cause: %v", err)
		}
		if len(own.got()) != 2*records || len(good.got()) != 2*records {
			t.Errorf("the logger wrote %d records, the good destination %d", len(own.got()), len(good.got()))
		}
		want := []DestinationStats{{Waiting: 5, Dropped: 2*records - 5}, {Dropped: 2 * records}, {Dropped: 2 * records}, {Dropped: 2 * records}, {Sent: 2 * records}}
		if got := l.DestinationStats(); !slices.Equal(got, want) {
			t.Errorf("got %+v\nwant %+v", got, want)
		}
		if n := l.Dropped(); n != 0 {
			t.Errorf("Dropped counts %d records of the destinations", n)
		}

		close(hangs.gate)
		synctest.Wait()
		l.Info("after the recovery")
		if err := l.Flush(); err == nil || strings.Contains(err.Error(), "Destinations[0]") {
			t.Errorf("after the recovery: %v", err)
		}
		if got := hangs.got(); len(got) != 6 || got[4] != "INFO record 4\n" || got[5] != "INFO after the recovery\n" {
			t.Errorf("got %q", got)
		}
		_ = l.Close()
	})
}

// However many goroutines log, a destination that hangs costs each of them one
// wait at most.
func TestHangingDestinationHoldsUpEachGoroutineOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		own, hangs := &recorder{}, &recorder{gate: make(chan struct{})}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Writer: hangs, BufferSize: 1}}})
		start := time.Now()
		var logging sync.WaitGroup
		for range 50 {
			logging.Go(func() {
				for range 100 {
					l.Info("record")
				}
			})
		}
		logging.Wait()
		if took := time.Since(start); took != destinationRoomWait {
			t.Errorf("logging took %v", took)
		}
		if stats := l.DestinationStats()[0]; stats != (DestinationStats{Waiting: 2, Dropped: 4998}) || len(own.got()) != 5000 {
			t.Errorf("got %+v, and the logger wrote %d records", stats, len(own.got()))
		}
		close(hangs.gate)
		_ = l.Close()
	})
}

// Several destinations that hang cost one wait, and not one each. A busy one that
// comes after them still has the time to take the record.
func TestFullDestinationsShareOneWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		busy := &recorder{delay: destinationLeastWait / 2}
		ended := false
		cfg := Config{Writer: io.Discard, ExitFunc: func(int) { ended = true }}
		const hanging = 4
		for range hanging {
			cfg.Destinations = append(cfg.Destinations, Destination{Writer: &recorder{gate: gate}, BufferSize: 1})
		}
		cfg.Destinations = append(cfg.Destinations, Destination{Writer: busy, BufferSize: 1})
		l := MustNew(cfg)
		l.Info("is being written")
		synctest.Wait()
		l.Info("fills the queues")
		const wait = destinationRoomWait + (hanging-1)*destinationLeastWait
		start := time.Now()
		l.Info("waits")
		if took := time.Since(start); took != wait {
			t.Errorf("a log call took %v, want %v", took, wait)
		}
		start = time.Now()
		for range 10 {
			l.Info("busy")
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("once they count as stuck, 10 log calls took %v", took)
		}
		start = time.Now()
		l.Fatal("the end")
		if took := time.Since(start); !ended || took != wait+destinationDrainWait {
			t.Errorf("Fatal took %v", took)
		}
		if got := busy.got(); len(got) != 14 || got[13] != "FATL the end\n" {
			t.Errorf("the busy destination got %q", got)
		}
		close(gate)
		_ = l.Close()
	})
	// all of them can recover while the log call waits for the first
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		first, second := &recorder{gate: gate}, &recorder{gate: gate}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: first, BufferSize: 1}, {Writer: second, BufferSize: 1}}})
		l.Info("is being written")
		synctest.Wait()
		l.Info("fills the queues")
		time.AfterFunc(destinationRoomWait-time.Millisecond, func() { close(gate) })
		l.Info("waits")
		if err := l.Close(); err != nil || len(first.got()) != 3 || len(second.got()) != 3 {
			t.Errorf("got %d and %d of 3 records, and Close returned %v", len(first.got()), len(second.got()), err)
		}
	})
}

// A slow destination slows the program down, but loses nothing.
func TestSlowDestinationLosesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := &recorder{delay: 900 * time.Millisecond}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: slow, BufferSize: 2}}})
		for i := range 20 {
			l.Infof("record %d", i)
		}
		if err := l.Close(); err != nil {
			t.Error(err)
		}
		if got := slow.got(); len(got) != 20 || got[19] != "INFO record 19\n" {
			t.Errorf("got %q", got)
		}
	})
}

// A destination that frees a place now and then must not make the program wait
// each time.
func TestCrawlingDestinationCostsOneWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		crawling := &recorder{delay: 3 * time.Second}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: crawling, BufferSize: 8}}})
		start := time.Now()
		for i := range 130 {
			l.Infof("record %d", i)
			time.Sleep(100 * time.Millisecond)
		}
		// 13 seconds of pauses, in which four places become free
		if waited := time.Since(start) - 13*time.Second; waited != destinationRoomWait {
			t.Errorf("logging waited %v", waited)
		}
		time.Sleep(time.Minute)
		if stats := l.DestinationStats()[0]; stats.Waiting != 0 || stats.Dropped == 0 || stats.Sent+stats.Dropped != 130 {
			t.Errorf("got %+v", stats)
		}
		// it has caught up, so a full queue is worth a wait again
		start = time.Now()
		for range 10 {
			l.Info("again")
		}
		if waited := time.Since(start); waited != destinationRoomWait {
			t.Errorf("after it caught up, logging waited %v", waited)
		}
		_ = l.Close()
		time.Sleep(time.Minute)
	})
}

func TestDroppingDestinationNeverWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hangs := &recorder{gate: make(chan struct{})}
		exited := time.Duration(-1)
		start := time.Now()
		l := MustNew(Config{Writer: io.Discard, ExitFunc: func(int) { exited = time.Since(start) },
			Destinations: []Destination{{Writer: hangs, BufferSize: 1, OverflowPolicy: OverflowDrop}}})
		for range 100 {
			l.Info("record")
		}
		synctest.Wait()
		if took := time.Since(start); took != 0 {
			t.Errorf("logging took %v", took)
		}
		// the record that says why the program ends is worth a wait
		time.AfterFunc(destinationRoomWait/2, func() { close(hangs.gate) })
		l.Fatal("the end")
		if got := hangs.got(); len(got) == 0 || got[len(got)-1] != "FATL the end\n" {
			t.Errorf("got %q", got)
		}
		if exited != destinationRoomWait/2 {
			t.Errorf("exited after %v", exited)
		}
		_ = l.Close()
	})
}

func TestFatalAndPanicReachDestinations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l *Logger
		slow, atExit := &recorder{delay: time.Second}, 0
		l = MustNew(Config{Writer: io.Discard, Level: LevelFatal + 1, ExitFunc: func(int) { atExit = len(slow.got()) },
			Destinations: []Destination{{Writer: slow, Level: LevelDebug}}})
		l.Debug("before")
		l.Fatal("fatal")
		if atExit != 2 {
			t.Errorf("exited with %d of 2 records written", atExit)
		}
		l.FatalEvent().Discard()
		func() {
			defer func() {
				if r := recover(); r != "panic" || len(slow.got()) != 3 {
					t.Errorf("panicked with %v and %d of 3 records written", r, len(slow.got()))
				}
			}()
			l.Panic("panic")
		}()
		_ = l.Close()

		// no destination can keep the program from ending
		hangs := &recorder{gate: make(chan struct{})}
		ended := false
		l = MustNew(Config{Writer: io.Discard, ExitFunc: func(int) { ended = true }, Destinations: []Destination{{Writer: hangs, BufferSize: 1}}})
		start := time.Now()
		for range 5 {
			l.Info("record")
		}
		l.Fatal("the end")
		if took := time.Since(start); !ended || took != 2*destinationRoomWait+destinationDrainWait {
			t.Errorf("ended %v after %v", ended, took)
		}
		close(hangs.gate)
		_ = l.Close()
	})
}

func TestCloseDrainsDestinations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := &recorder{delay: 100 * time.Millisecond}
		hangs := &recorder{gate: make(chan struct{})}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: hangs}, {Writer: slow}}})
		for range 20 {
			l.Info("record")
		}
		start := time.Now()
		err := l.Close()
		if took := time.Since(start); took != destinationDrainWait {
			t.Errorf("Close took %v", took)
		}
		if want := "records not written in time: 20 (Destinations[0])"; err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "Destinations[1]") {
			t.Errorf("got %v, want %q alone", err, want)
		}
		l.Info("after the end")
		if want := []DestinationStats{{Waiting: 1, Dropped: 19}, {Sent: 20}}; !slices.Equal(l.DestinationStats(), want) {
			t.Errorf("got %+v", l.DestinationStats())
		}
		if l.Close() != nil || l.Flush() != ErrClosed || len(l.Config().Destinations) != 2 {
			t.Error("a closed logger has changed its behaviour")
		}
		// the owner of the writer may have closed it by now
		close(hangs.gate)
		synctest.Wait()
		if n := len(hangs.got()); n != 1 {
			t.Errorf("%d records were written after Close", n-1)
		}
	})
}

// A Flush that waits for room must not keep SetConfig from closing the queue,
// and one that comes after that has to wait for what is being drained.
func TestFlushWhileDestinationsClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hangs := &recorder{gate: make(chan struct{})}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: hangs, BufferSize: 1}}})
		l.Info("is being written")
		synctest.Wait()
		l.Info("fills the queue")
		start, flushed := time.Now(), time.Duration(0)
		var flushing sync.WaitGroup
		flushing.Go(func() {
			_ = l.Flush()
			flushed = time.Since(start)
		})
		synctest.Wait()
		if err := l.SetConfig(Config{Writer: io.Discard}); err != nil {
			t.Error(err)
		}
		if took := time.Since(start); took != destinationDrainWait {
			t.Errorf("SetConfig took %v", took)
		}
		flushing.Wait()
		if flushed != destinationDrainWait {
			t.Errorf("Flush took %v", flushed)
		}
		close(hangs.gate)
		_ = l.Close()
	})
	synctest.Test(t, func(t *testing.T) {
		slow := &recorder{delay: time.Second}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: slow}}})
		q := l.writer.destinations.Load().outputs()[0]
		for range 3 {
			l.Info("record")
		}
		var closing sync.WaitGroup
		closing.Go(func() { _ = l.Close() })
		synctest.Wait()
		q.flush(time.Now().Add(destinationDrainWait))
		if n := len(slow.got()); n != 3 {
			t.Errorf("flush returned with %d of 3 records written", n)
		}
		closing.Wait()
	})
}

func TestReconfiguringDestinations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second, third := &recorder{delay: time.Millisecond}, &recorder{delay: time.Millisecond}, &recorder{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: first}, {Writer: second}}})
		derived := l.WithFields(map[string]any{"k": "v"})
		for range 10 {
			derived.Info("before")
		}
		queues := l.writer.destinations.Load().outputs()
		cfg := l.Config()
		cfg.Destinations = []Destination{{Writer: second, Level: LevelWarn, OverflowPolicy: OverflowDrop}, {Writer: third}}
		if err := l.SetConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if n := len(first.got()); n != 10 {
			t.Errorf("SetConfig returned with %d of 10 records written to the destination it removed", n)
		}
		if l.writer.destinations.Load().all[0].output != queues[1] {
			t.Error("a new place, level and policy replaced the queue")
		}
		derived.Info("after")
		derived.Warn("after")
		if err := l.Flush(); err != nil {
			t.Error(err)
		}
		second.err = errors.New("full")
		derived.Warn("fails")
		if err := l.Close(); err == nil || !strings.Contains(err.Error(), "full (Destinations[0])") {
			t.Errorf("got %v", err)
		}
		for name, got := range map[string]int{"first": len(first.got()) - 10, "second": len(second.got()) - 11, "third": len(third.got()) - 3} {
			if got != 0 {
				t.Errorf("%s: %d records too many", name, got)
			}
		}
	})
}

// A record that was begun before SetConfig goes to the destinations of after it,
// as it does to a new Writer, each of them gets it once, and none in a format
// that is not its own.
func TestLateRecordsGoToTheNewDestinations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		removed, added, kept, resized, function := &recorder{}, &recorder{}, &recorder{}, &recorder{}, &recorder{}
		twice, higher, json, own, server := &recorder{}, &recorder{}, &recorder{}, &recorder{}, &fakeServer{}
		writer := writerFunc(function.Write)
		clock := func() time.Time { return time.Unix(1, 234_000_000).UTC() }
		l := MustNew(Config{Writer: io.Discard, Now: clock, Destinations: []Destination{
			{Writer: removed}, {Writer: resized}, {Writer: writer}, {Writer: kept}, {Writer: twice, BufferSize: 10}, {Writer: twice, BufferSize: 20},
		}})
		late, discarded := l.InfoEvent(), l.InfoEvent()
		// one that SetConfig has replaced in turn must not end the search
		if err := l.SetConfig(Config{Writer: io.Discard, Now: clock, Destinations: []Destination{{Writer: removed}, {Writer: kept}}}); err != nil {
			t.Fatal(err)
		}
		if err := l.SetConfig(Config{Writer: own, Now: clock, Destinations: []Destination{
			{Writer: added}, {Writer: resized, BufferSize: 5}, {Writer: writer}, {Writer: kept}, {Writer: twice, BufferSize: 30},
			{Writer: higher, Level: LevelWarn}, {Writer: json, Format: FormatJSON}, {Address: anyServer},
		}}); err != nil {
			t.Fatal(err)
		}
		connect(l, server)
		late.Msg("late")
		discarded.Discard()
		last := l.InfoEvent()
		if err := l.Close(); err != nil {
			t.Error(err)
		}
		for name, w := range map[string]*recorder{"added": added, "kept": kept, "resized": resized, "func": function, "used twice before": twice, "own": own} {
			sameRecords(t, name, w.got(), []string{"INFO late\n"})
		}
		for name, w := range map[string]*recorder{"removed": removed, "higher level": higher, "other format": json} {
			sameRecords(t, name, w.got(), nil)
		}
		// the record had no time, because nothing showed one when it was begun
		if got := server.all(); len(got) != 1 || !strings.HasPrefix(got[0], "<30>1970-01-01T00:00:01.234Z ") || !strings.HasSuffix(got[0], "]: INFO late\n") {
			t.Errorf("server: got %q", got)
		}
		last.Msg("after Close")
		if n := len(kept.got()); n != 1 {
			t.Errorf("%d records came after Close", n-1)
		}
	})
	// both formats are built, and one of them has lost its destination
	synctest.Test(t, func(t *testing.T) {
		own, w := &recorder{}, &recorder{}
		console, json := Destination{Writer: w, BufferSize: 10}, Destination{Writer: w, BufferSize: 10, Format: FormatJSON}
		l := MustNew(Config{Writer: own, Destinations: []Destination{console, json}})
		first, second := l.InfoEvent(), l.InfoEvent()
		if err := l.SetConfig(Config{Writer: own, Destinations: []Destination{json}}); err != nil {
			t.Fatal(err)
		}
		first.Msg("first")
		if err := l.SetConfig(Config{Writer: own}); err != nil {
			t.Fatal(err)
		}
		second.Msg("second")
		_ = l.Close()
		sameRecords(t, "destination", w.got(), []string{`{"level":"INFO","message":"first"}` + "\n"})
		sameRecords(t, "own", own.got(), []string{"INFO first\n", "INFO second\n"})
	})
}

// A destination that has not changed keeps its queue, also if its writer cannot
// be compared. One that hangs would otherwise hold up those that look like it.
func TestUnchangedWritersKeepTheirQueue(t *testing.T) {
	type wrapped struct{ io.Writer }
	for name, wrap := range map[string]func(*recorder) io.Writer{
		"pointer": func(r *recorder) io.Writer { return r },
		"func":    func(r *recorder) io.Writer { return writerFunc(r.Write) },
		"struct":  func(r *recorder) io.Writer { return wrapped{writerFunc(r.Write)} },
	} {
		synctest.Test(t, func(t *testing.T) {
			hangs, good := &recorder{gate: make(chan struct{})}, &recorder{}
			l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: wrap(hangs)}, {Writer: wrap(good)}}})
			queues := l.writer.destinations.Load().outputs()
			l.Info("before")
			cfg := l.Config()
			cfg.Level = LevelDebug
			slices.Reverse(cfg.Destinations)
			start := time.Now()
			if err := l.SetConfig(cfg); err != nil || time.Since(start) != 0 {
				t.Errorf("%s: SetConfig took %v and returned %v", name, time.Since(start), err)
			}
			slices.Reverse(queues)
			if !slices.Equal(l.writer.destinations.Load().outputs(), queues) {
				t.Errorf("%s: a destination has a new queue", name)
			}
			l.Debug("after")
			synctest.Wait()
			if got := good.text(); got != "INFO before\nDBUG after\n" {
				t.Errorf("%s: got %q", name, got)
			}
			close(hangs.gate)
			_ = l.Close()
		})
	}
}

// A func that replaces one that hangs could be the same writer. It waits for as
// long as SetConfig does, and not until the other one returns.
func TestReplacingAHangingFunc(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hangs, good := &recorder{gate: make(chan struct{})}, &recorder{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: writerFunc(hangs.Write)}}})
		l.Info("one")
		synctest.Wait()
		var configuring sync.WaitGroup
		configuring.Go(func() {
			if err := l.SetConfig(Config{Writer: io.Discard, Destinations: []Destination{{Writer: writerFunc(good.Write)}}}); err != nil {
				t.Error(err)
			}
		})
		synctest.Wait()
		l.Info("two")
		time.Sleep(destinationDrainWait - time.Millisecond)
		if got := good.got(); len(got) != 0 {
			t.Errorf("got %q while the writer could still be in use", got)
		}
		configuring.Wait()
		synctest.Wait()
		if got := good.text(); got != "INFO two\n" {
			t.Errorf("got %q", got)
		}
		close(hangs.gate)
		_ = l.Close()
	})
	// a writer of another type is not the same one
	synctest.Test(t, func(t *testing.T) {
		hangs, good := &recorder{gate: make(chan struct{})}, &recorder{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: hangs}}})
		l.Info("one")
		synctest.Wait()
		var configuring sync.WaitGroup
		configuring.Go(func() {
			_ = l.SetConfig(Config{Writer: io.Discard, Destinations: []Destination{{Writer: writerFunc(good.Write)}}})
		})
		synctest.Wait()
		l.Info("two")
		synctest.Wait()
		if got := good.text(); got != "INFO two\n" {
			t.Errorf("got %q while SetConfig waits for another writer", got)
		}
		configuring.Wait()
		close(hangs.gate)
		_ = l.Close()
	})
}

// A writer that is removed while it hangs, and configured again, must not get a
// second call before the first one is over.
func TestHangingWriterComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &recorder{gate: make(chan struct{})}
		without, with := Config{Writer: io.Discard}, Config{Writer: io.Discard, Destinations: []Destination{{Writer: w}}}
		l := MustNew(with)
		for i := range 3 {
			l.Infof("%d", i)
			_ = l.Flush()
			if err := l.SetConfig(without); err != nil {
				t.Fatal(err)
			}
			// it is given up, so nobody waits for it any more
			_ = l.takeWriteError()
			start := time.Now()
			if err := l.Flush(); err != nil || time.Since(start) != 0 {
				t.Errorf("Flush took %v and returned %v", time.Since(start), err)
			}
			if err := l.SetConfig(with); err != nil {
				t.Fatal(err)
			}
		}
		l.Info("last")
		synctest.Wait()
		if w.overlapped.Load() {
			t.Error("two Write calls at the same time")
		}
		close(w.gate)
		if err := l.Close(); err != nil {
			t.Error(err)
		}
		// the second and third were dropped when SetConfig gave up their queues
		if got := w.text(); got != "INFO 0\nINFO last\n" || w.overlapped.Load() {
			t.Errorf("got %q, two calls at the same time %v", got, w.overlapped.Load())
		}
		if n := len(l.writer.outputs()); n != 1 {
			t.Errorf("the logger still holds %d replaced queues", n-1)
		}
	})
}

// While SetConfig waits for what a destination still has to write, Flush and
// Close do as well. But Flush never waits for a server, and nothing takes longer
// than it would alone.
func TestFlushAndCloseDuringSetConfig(t *testing.T) {
	for name, test := range map[string]struct {
		end   func(*Logger)
		took  time.Duration
		wrote int // of the three records
	}{
		"Flush": {func(l *Logger) { _ = l.Flush() }, 2 * time.Second, 3},
		"Fatal": {func(l *Logger) { l.FatalEvent().Discard() }, 4 * time.Second, 3},
		"Close": {func(l *Logger) { _ = l.Close() }, 4 * time.Second, 3},
	} {
		synctest.Test(t, func(t *testing.T) {
			slow, server := &recorder{delay: time.Second}, &fakeServer{down: true}
			cfg := Config{Writer: io.Discard, ExitFunc: func(int) {}}
			with := cfg
			with.Destinations = []Destination{{Writer: slow}, {Address: anyServer}}
			l := MustNew(with)
			connect(l, server)
			for range 3 {
				l.Info("record")
			}
			synctest.Wait()
			var configuring sync.WaitGroup
			configuring.Go(func() {
				if err := l.SetConfig(cfg); err != nil {
					t.Error(err)
				}
			})
			time.Sleep(time.Second)
			start := time.Now()
			time.AfterFunc(test.took, func() { server.set(false, false) })
			test.end(l)
			// the server is asked twice a second
			if took := time.Since(start); took.Round(time.Second) != test.took || len(slow.got()) != test.wrote {
				t.Errorf("%s took %v, want %v, and %d of %d records were written", name, took, test.took, len(slow.got()), test.wrote)
			}
			configuring.Wait()
			_ = l.Close()
		})
	}
	// at the deadline of SetConfig, there is nothing left to wait for
	synctest.Test(t, func(t *testing.T) {
		hangs := &recorder{gate: make(chan struct{})}
		cfg := Config{Writer: io.Discard, ExitFunc: func(int) {}}
		with := cfg
		with.Destinations = []Destination{{Writer: hangs}, {Address: anyServer}}
		l := MustNew(with)
		connect(l, &fakeServer{down: true})
		l.Info("record")
		start := time.Now()
		var configuring sync.WaitGroup
		configuring.Go(func() { _ = l.SetConfig(cfg) })
		time.Sleep(time.Second)
		l.FatalEvent().Discard()
		if took := time.Since(start); took != destinationDrainWait {
			t.Errorf("Fatal ended %v after SetConfig began", took)
		}
		configuring.Wait()
		close(hangs.gate)
		_ = l.Close()
	})
}

// As without destinations, SetConfig and Close do not wait for a log call that
// is stuck in the logger's own writer.
func TestHangingOwnWriterDuringSetConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		own, first, second := &recorder{gate: make(chan struct{})}, &recorder{}, &recorder{}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Writer: first}}})
		var logging, ending sync.WaitGroup
		logging.Go(func() { l.Info("record") })
		synctest.Wait()
		ending.Go(func() {
			if err := l.SetConfig(Config{Writer: io.Discard, Destinations: []Destination{{Writer: second}}}); err != nil {
				t.Error(err)
			}
			l.Info("next")
			if err := l.Close(); err != nil {
				t.Error(err)
			}
		})
		ending.Wait()
		if first.text() != "INFO record\n" || second.text() != "INFO next\n" {
			t.Errorf("got %q and %q", first.got(), second.got())
		}
		close(own.gate)
		logging.Wait()
	})
}

// The logger's own writer has no time limit, so what SetConfig does for the
// destinations must not wait for it.
func TestSlowOwnWriterDuringSetConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		own, w := &recorder{delay: 10 * time.Second}, &recorder{}
		cfg := Config{Writer: own, Level: LevelWarn, WriterMode: WriterAsync, Destinations: []Destination{{Writer: w, Level: LevelInfo, BufferSize: 10}}}
		l := MustNew(cfg)
		l.Warn("before")
		synctest.Wait()
		cfg.Writer, cfg.Destinations = io.Discard, []Destination{{Writer: w, Level: LevelInfo, BufferSize: 20}}
		var configuring sync.WaitGroup
		configuring.Go(func() { _ = l.SetConfig(cfg) })
		synctest.Wait()
		l.Info("after")
		synctest.Wait()
		if got := w.text(); got != "WARN before\nINFO after\n" {
			t.Errorf("got %q", got)
		}
		configuring.Wait()
		_ = l.Close()
	})
}

// A hanging destination that is replaced must not keep its successor from
// being closed, or hold up SetConfig for good.
func TestReplacingAHangingDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hangs, good := &recorder{gate: make(chan struct{})}, &recorder{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: hangs, BufferSize: 10}}})
		for range 5 {
			l.Info("record")
		}
		start := time.Now()
		if err := l.SetConfig(Config{Writer: io.Discard, Destinations: []Destination{{Writer: hangs, BufferSize: 20}, {Writer: good}}}); err != nil {
			t.Fatal(err)
		}
		l.Info("next")
		if err := l.Close(); err == nil {
			t.Error("Close does not report the record that is left")
		}
		if took := time.Since(start); took != 2*destinationDrainWait {
			t.Errorf("took %v", took)
		}
		if len(good.got()) != 1 {
			t.Errorf("the good destination got %q", good.got())
		}
		close(hangs.gate)
	})
}

// Of two writers that cannot be compared, either may be the same as one that
// is replaced, so neither may get a call before both of those are done.
func TestSwappingDestinationsThatCannotBeCompared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		quick, slow := &recorder{}, &recorder{delay: time.Millisecond}
		first, second := Destination{Writer: writerFunc(quick.Write)}, Destination{Writer: writerFunc(slow.Write)}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{first, second}})
		log := func(from int) {
			for i := range 10 {
				l.Infof("%d", from+i)
			}
		}
		log(0)
		var configuring sync.WaitGroup
		configuring.Go(func() {
			if err := l.SetConfig(Config{Writer: io.Discard, Destinations: []Destination{second, first}}); err != nil {
				t.Error(err)
			}
		})
		synctest.Wait()
		log(10)
		configuring.Wait() // Close would wait on a mutex, and that stops the clock here
		if err := l.Close(); err != nil {
			t.Error(err)
		}
		var want []string
		for i := range 20 {
			want = append(want, fmt.Sprintf("INFO %d\n", i))
		}
		for name, w := range map[string]*recorder{"quick": quick, "slow": slow} {
			sameRecords(t, name, w.got(), want)
			if w.overlapped.Load() {
				t.Errorf("%s: two Write calls at the same time", name)
			}
		}
	})
}

// A writer that is used twice can keep one queue while the other is replaced.
func TestReplacingOneOfTwoQueuesOfAWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &recorder{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: w, BufferSize: 10}, {Writer: w, BufferSize: 20}}})
		kept := l.writer.destinations.Load().outputs()[1]
		cfg := l.Config()
		cfg.Destinations[0].BufferSize = 30
		if err := l.SetConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if l.writer.destinations.Load().outputs()[1] != kept {
			t.Error("the unchanged destination has a new queue")
		}
		start := time.Now()
		l.Info("record")
		if err := l.Close(); err != nil || time.Since(start) != 0 || len(w.got()) != 2 {
			t.Errorf("Close returned %v after %v with %d of 2 records written", err, time.Since(start), len(w.got()))
		}
	})
}

// Destinations get the same records whatever the logger's own output is, and
// the methods that replace that output leave them alone.
func TestDestinationsBesideEveryOutput(t *testing.T) {
	collector, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	w := &recorder{}
	l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: w}}})
	queue := l.writer.destinations.Load().outputs()[0]
	var want []string
	check := func(name string) {
		t.Helper()
		l.Info(name)
		l.Warn("second", 2)
		want = append(want, "INFO "+name+"\n", "WARN second 2\n")
		if err := l.Flush(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		sameRecords(t, name, w.got(), want)
		if queues := l.writer.destinations.Load().outputs(); len(queues) != 1 || queues[0] != queue {
			t.Errorf("%s: the destination has a new queue", name)
		}
	}
	for name, cfg := range map[string]Config{
		"nothing": {}, "sync": {Writer: &recorder{}}, "concurrent": {Writer: &syncBuffer{}, ConcurrentWriter: true},
		"async": {Writer: &recorder{}, WriterMode: WriterAsync}, "ring": {Writer: &recorder{}, WriterMode: WriterRing},
		"syslog": {SyslogHost: collector.LocalAddr().String()},
	} {
		if cfg.SyslogHost == "" && cfg.Writer == nil {
			cfg.Writer = io.Discard
		}
		cfg.Destinations = l.Config().Destinations
		if err := l.SetConfig(cfg); err != nil {
			t.Fatal(err)
		}
		check(name)
	}
	for name, set := range map[string]func() error{
		"SetWriter":           func() error { return l.SetWriter(&recorder{}) },
		"SetAsyncWriter":      func() error { return l.SetAsyncWriter(&recorder{}) },
		"SetRingBufferWriter": func() error { return l.SetRingBufferWriter(&recorder{}) },
		"SetSyslogHost": func() error {
			host := collector.LocalAddr().String()
			if runtime.GOOS == "windows" && l.Config().SyslogHost != host {
				want = append(want, "WARN Syslog is not supported on Windows. Host "+host+" will be ignored.\n")
			}
			l.SetSyslogHost(host)
			return nil
		},
	} {
		if err := set(); err != nil {
			t.Fatal(err)
		}
		check(name)
	}
	installFakeNative(l, &fakeNativeWriter{})
	check("native log")
	_ = l.Close()
}

// Records keep their order and none is lost while destinations are replaced
// under load, also where the writers can't be compared.
func TestReconfiguringDestinationsUnderLoad(t *testing.T) {
	kept, resized, function := &recorder{}, &recorder{}, &recorder{}
	l := MustNew(Config{Writer: io.Discard})
	defer l.Close()
	configure := func(size int) {
		if err := l.SetConfig(Config{Writer: io.Discard, Destinations: []Destination{
			{Writer: kept}, {Writer: resized, BufferSize: size}, {Writer: writerFunc(function.Write), BufferSize: size},
		}}); err != nil {
			t.Error(err)
		}
	}
	configure(3)
	const goroutines, records = 8, 2000
	var logging sync.WaitGroup
	for g := range goroutines {
		logging.Go(func() {
			derived := l.WithFields(map[string]any{"g": g})
			for i := range records {
				derived.InfoEvent().Int("i", i).Msg("record")
			}
		})
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for size := 1; ; size = size%7 + 1 {
			select {
			case <-stop:
				return
			default:
				configure(size)
			}
		}
	}()
	logging.Wait()
	close(stop)
	<-stopped
	if err := l.Flush(); err != nil {
		t.Error(err)
	}
	for name, w := range map[string]*recorder{"kept": kept, "resized": resized, "function": function} {
		if w.overlapped.Load() {
			t.Errorf("%s: two Write calls at the same time", name)
		}
		next := map[int]int{}
		for _, record := range w.got() {
			var g, i int
			if _, err := fmt.Sscanf(record, "INFO g=%d i=%d record\n", &g, &i); err != nil {
				t.Fatalf("%s: %q: %v", name, record, err)
			}
			if next[g] != i {
				t.Fatalf("%s: goroutine %d: record %d came when %d was next", name, g, i, next[g])
			}
			next[g]++
		}
		for g := range goroutines {
			if next[g] != records {
				t.Errorf("%s: goroutine %d: %d of %d records", name, g, next[g], records)
			}
		}
	}
}

// The queue of another logger as a destination: Flush has to follow the
// records through it, and a Fatal record must not be dropped there.
func TestDestinationIsAnotherLoggersQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := &recorder{delay: 10 * time.Millisecond}
		other := MustNew(Config{Writer: slow, WriterMode: WriterAsync, BufferSize: 2, OverflowPolicy: OverflowDrop})
		l := MustNew(Config{Writer: io.Discard, ExitFunc: func(int) {}, Destinations: []Destination{{Writer: other.GetWriter()}}})
		l.Info("one")
		l.Info("two")
		if err := l.Flush(); err != nil || len(slow.got()) != 2 {
			t.Errorf("Flush returned %v with %d of 2 records written", err, len(slow.got()))
		}
		for range 50 {
			l.Info("more")
		}
		l.Fatal("the end")
		if got := slow.got(); got[len(got)-1] != "FATL the end\n" {
			t.Errorf("the last record is %q", got[len(got)-1])
		}
		l.Info("before Close")
		_ = l.Close()
		if !strings.Contains(slow.text(), "before Close") {
			t.Error("Close did not wait for the other queue")
		}
		other.Info("still open")
		_ = other.Flush() // reports what it dropped above
		if !strings.Contains(slow.text(), "still open") {
			t.Error("closing the logger closed the other one's queue")
		}
		_ = other.Close()
	})
}

// A Flush that runs out of time leaves its mark in the queue. However many there
// were, the room is for records.
func TestFlushLeavesRoomForRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &recorder{gate: make(chan struct{})}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: w, BufferSize: 10}}})
		l.Info("record")
		synctest.Wait()
		for range 20 {
			start := time.Now()
			if err := l.Flush(); err == nil || time.Since(start) != destinationDrainWait {
				t.Errorf("Flush took %v and returned %v", time.Since(start), err)
			}
		}
		for range 9 {
			l.Info("record")
		}
		if got := l.DestinationStats()[0]; got != (DestinationStats{Waiting: 10}) {
			t.Errorf("got %+v", got)
		}
		close(w.gate)
		for range 2 {
			if err := l.Flush(); err != nil || len(w.got()) != 10 {
				t.Errorf("Flush returned %v with %d of 10 records written", err, len(w.got()))
			}
		}
		_ = l.Close()
	})
}

func TestWaitingCountsRecordsOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &recorder{gate: make(chan struct{}, 1)}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Writer: w}}})
		for range 3 {
			w.gate <- struct{}{}
			l.Info("record")
			_ = l.Flush()
		}
		for range 5 {
			l.Info("record")
		}
		synctest.Wait()
		if got := l.DestinationStats()[0]; got != (DestinationStats{Waiting: 5, Sent: 3}) {
			t.Errorf("got %+v", got)
		}
		var flushing sync.WaitGroup
		flushing.Go(func() { _ = l.Flush() })
		synctest.Wait()
		if got := l.DestinationStats()[0].Waiting; got != 5 {
			t.Errorf("during Flush, %d records are waiting", got)
		}
		close(w.gate)
		flushing.Wait()
		_ = l.Close()
	})
}

// A destination that logs to its own logger would wait for itself.
func TestDestinationThatLogsDoesNotDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l *Logger
		writes := 0
		l = MustNew(Config{Writer: io.Discard, Destinations: []Destination{{BufferSize: 1, Writer: writerFunc(func(p []byte) (int, error) {
			if writes++; writes <= 10 {
				l.Info("from Write")
				l.Info("from Write")
			}
			return len(p), nil
		})}}})
		l.Info("start")
		time.Sleep(time.Minute)
		_ = l.Close()
	})
}

func TestDestinationsDoNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates for its own bookkeeping")
	}
	writes := 0
	pause := writerFunc(func(p []byte) (int, error) {
		if writes++; writes%1000 == 0 {
			time.Sleep(time.Millisecond) // so that the queue also runs full
		}
		return len(p), nil
	})
	// The buffers of the records in the queues are allocated once, which would
	// show if there were many.
	const size = 16
	l := MustNew(Config{Writer: io.Discard, IncludeTime: true, JSONTimeMode: JSONTimeUTC, Destinations: []Destination{
		{Writer: io.Discard, BufferSize: size, Level: LevelDebug}, {Writer: pause, BufferSize: size}, {Writer: io.Discard, BufferSize: size, Level: LevelError},
		{Writer: io.Discard, BufferSize: size, Format: FormatJSON}, {Writer: io.Discard, BufferSize: size, Format: FormatJSON}}})
	defer l.Close()
	log := func(n int) {
		for i := range n {
			l.DebugEvent().Str("rate", "15").Msg("debug")
			l.InfoEvent().Str("rate", "15").Int("low", i).Float32("high", 123.2).Msg("message")
		}
	}
	log(20_000) // warm the pools
	_ = l.Flush()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const records = 50_000
	log(records)
	_ = l.Flush()
	runtime.ReadMemStats(&after)
	if perRecord := float64(after.Mallocs-before.Mallocs) / records; perRecord > 0.05 {
		t.Errorf("%.3f allocations per record", perRecord)
	}
	if stats := l.DestinationStats(); stats[1].Dropped != 0 {
		t.Errorf("got %+v", stats)
	}

	without := MustNew(Config{Writer: io.Discard})
	if n := testing.AllocsPerRun(100, func() { _ = without.Flush() }); n != 0 {
		t.Errorf("Flush without destinations: %v allocations", n)
	}
}

// The last output that needs a record gets its buffer, and not a copy.
func TestLastOutputGetsTheBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got *byte
		last := writerFunc(func(p []byte) (int, error) {
			got = unsafe.SliceData(p)
			return len(p), nil
		})
		const errorsOnly = LevelError
		for name, cfg := range map[string]Config{
			"one destination": {Writer: io.Discard, Level: errorsOnly, Destinations: []Destination{{Writer: last, Level: LevelInfo}}},
			"two":             {Writer: io.Discard, Level: errorsOnly, Destinations: []Destination{{Writer: io.Discard, Level: LevelInfo}, {Writer: last, Level: LevelInfo}}},
			"and a server":    {Writer: io.Discard, Level: errorsOnly, Destinations: []Destination{{Writer: last, Level: LevelInfo}, {Address: anyServer, Level: LevelInfo}}},
			"JSON":            {Writer: io.Discard, Destinations: []Destination{{Writer: last, Format: FormatJSON}}},
			"JSON and server": {Writer: io.Discard, Destinations: []Destination{{Address: anyServer, Format: FormatJSON}, {Writer: last, Format: FormatJSON}}},
			"own writer":      {Writer: last, Destinations: []Destination{{Writer: io.Discard}, {Address: anyServer}}},
		} {
			l := MustNew(cfg)
			if len(senders(l)) > 0 {
				connect(l, &fakeServer{})
			}
			e := l.InfoEvent()
			buffer := unsafe.SliceData(e.output)
			if e.also != nil {
				buffer = unsafe.SliceData(e.also.output)
			}
			e.Msg("m")
			if _ = l.Close(); got != buffer {
				t.Errorf("%s: the writer got a copy", name)
			}
		}
	})
}

// The logger's own writer comes last. When it panics, a destination can already
// own the record's buffer, and nothing that the caller still does with the event
// may put that back in the pool.
func TestEventAfterPanicOfOwnWriter(t *testing.T) {
	for _, format := range []Format{FormatConsole, FormatJSON} {
		synctest.Test(t, func(t *testing.T) {
			w := &recorder{gate: make(chan struct{})}
			broken := true
			own := writerFunc(func(p []byte) (int, error) {
				if broken {
					panic("broken")
				}
				return len(p), nil
			})
			l := MustNew(Config{Writer: own, Destinations: []Destination{{Writer: w, Format: format}}})
			for _, after := range []func(*Event){(*Event).Discard, func(e *Event) { e.Msg("again") }} {
				func() {
					e := l.InfoEvent()
					defer func() {
						if r := recover(); r != "broken" {
							t.Errorf("recovered %v", r)
						}
						after(e)
					}()
					e.Msg("first")
				}()
			}
			broken = false
			for range 20 {
				l.Info("XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX")
			}
			close(w.gate)
			_ = l.Close()
			if got := w.got(); len(got) != 22 || !strings.Contains(got[0], "first") || got[1] != got[0] || strings.Contains(got[2], "first") {
				t.Errorf("got %q", got)
			}
		})
	}
}

// The buffer of a record that a full queue refuses goes back to its pool, be it
// a copy of the text or the form without colour. So do those of a discarded one.
func TestRefusedRecordsDoNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates for its own bookkeeping")
	}
	for _, color := range []bool{false, true} {
		hangs := &recorder{gate: make(chan struct{})}
		l := MustNew(Config{Writer: io.Discard, Color: color, Destinations: []Destination{
			{Writer: hangs, BufferSize: 1, OverflowPolicy: OverflowDrop}, {Writer: hangs, Format: FormatJSON, BufferSize: 1, OverflowPolicy: OverflowDrop}}})
		for name, log := range map[string]func(){
			"refused":   func() { l.InfoEvent().Str("rate", "15").Msg("message") },
			"discarded": func() { l.InfoEvent().Str("rate", "15").Discard() },
		} {
			// what other tests have left in the pools would hide a leak
			runtime.GC()
			runtime.GC()
			for range 10 {
				log()
			}
			if n := testing.AllocsPerRun(1000, log); n != 0 {
				t.Errorf("color %v: %v allocations per %s record", color, n, name)
			}
		}
		close(hangs.gate)
		_ = l.Close()
	}
}

func TestDestinationGoroutinesEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := runtime.NumGoroutine()
		l := MustNew(Config{Writer: io.Discard})
		for i := range 50 {
			cfg := Config{Writer: io.Discard}
			for d := range i % 4 {
				cfg.Destinations = append(cfg.Destinations, Destination{Writer: &recorder{}, BufferSize: 1 + d})
			}
			l.Info("record")
			if err := l.SetConfig(cfg); err != nil {
				t.Fatal(err)
			}
		}
		_ = l.Close()
		if err := l.SetConfig(Config{Writer: io.Discard, Destinations: []Destination{{Writer: io.Discard}}}); err != ErrClosed {
			t.Errorf("got %v", err)
		}
		synctest.Wait()
		if after := runtime.NumGoroutine(); after > before {
			t.Errorf("%d goroutines before, %d after", before, after)
		}
	})
}
