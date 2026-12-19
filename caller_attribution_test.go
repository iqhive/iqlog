package iqlog

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// callerAttributionHelper invokes call through a func value so the closure
// is a real stack frame: it is the application frame that enters the library
// and therefore the frame CallerDepth 1 must report.
//
//go:noinline
func callerAttributionHelper(l *Logger, call func(*Logger)) {
	call(l)
}

// closureLine returns the source line on which the closure fn is defined.
// Every case closure below is written on a single line, so this is also the
// line of its logging call.
func closureLine(t *testing.T, fn func(*Logger)) (name string, line int) {
	t.Helper()
	pc := reflect.ValueOf(fn).Pointer()
	f := runtime.FuncForPC(pc)
	if f == nil {
		t.Fatal("closure has no function")
	}
	_, line = f.FileLine(f.Entry())
	return trimRepoPath(f.Name()), line
}

func TestCallerAttributionEntryPoints(t *testing.T) {
	type entry struct {
		name string
		call func(*Logger)
	}
	// Every closure below must stay on one line: closureLine reports the
	// line of the closure's definition as the expected call site.
	ctx, kv := context.Background(), map[string]any{"k": "v"}
	cases := []entry{
		{"logger info", func(l *Logger) { l.Info("m") }},
		{"logger infof", func(l *Logger) { l.Infof("%s", "m") }},
		{"logger infoln", func(l *Logger) { l.Infoln("m") }},
		{"logger info event", func(l *Logger) { l.InfoEvent().Msg("m") }},
		{"package info", func(*Logger) { Info("m") }},
		{"package infof", func(*Logger) { Infof("%s", "m") }},
		{"package infoln", func(*Logger) { Infoln("m") }},
		{"package info event", func(*Logger) { InfoEvent().Msg("m") }},
		{"logger log", func(l *Logger) { l.Log(LevelInfo, "m") }},
		{"logger logf", func(l *Logger) { l.Logf(LevelInfo, "%s", "m") }},
		{"logger logln", func(l *Logger) { l.Logln(LevelInfo, "m") }},
		{"logger log context", func(l *Logger) { l.LogContext(ctx, LevelInfo, "m") }},
		{"logger log contextf", func(l *Logger) { l.LogContextf(ctx, LevelInfo, "%s", "m") }},
		{"logger print", func(l *Logger) { l.Print("m") }},
		{"logger printf", func(l *Logger) { l.Printf("%s", "m") }},
		{"logger println", func(l *Logger) { l.Println("m") }},
		{"logger warning", func(l *Logger) { l.Warning("m") }},
		{"logger warningf", func(l *Logger) { l.Warningf("%s", "m") }},
		{"logger warningln", func(l *Logger) { l.Warningln("m") }},
		{"package warning", func(*Logger) { Warning("m") }},
		{"package warningf", func(*Logger) { Warningf("%s", "m") }},
		{"package warningln", func(*Logger) { Warningln("m") }},
		{"log with fields", func(l *Logger) { l.LogWithFields(ctx, LevelInfo, kv, "m") }},
		{"log f with fields", func(l *Logger) { l.LogFWithFields(ctx, LevelInfo, kv, "%s", "m") }},
		{"trace with", func(l *Logger) { l.TraceWith().Msg("m") }},
		{"warn with", func(l *Logger) { l.WarnWith().Msg("m") }},
		{"error with", func(l *Logger) { l.ErrorWith().Msg("m") }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := &syncBuffer{}
			l := MustNew(Config{Format: FormatJSON, Writer: buf, Level: LevelTrace, CallerDepth: 1})
			if strings.HasPrefix(tc.name, "package ") {
				previous := Default()
				t.Cleanup(func() { SetDefault(previous) })
				SetDefault(l)
			}
			wantFunc, line := closureLine(t, tc.call)
			callerAttributionHelper(l, tc.call)
			record := lastJSONMap(t, buf)
			fn, _ := record["func"].(string)
			file, _ := record["file"].(string)
			if fn != wantFunc {
				t.Fatalf("func %q want %q", fn, wantFunc)
			}
			if want := "caller_attribution_test.go:" + strconv.Itoa(line); file != want {
				t.Fatalf("file %q want %q", file, want)
			}
		})
	}
}

//go:noinline
func callerDepthOne(l *Logger) { l.InfoEvent().Msg("depth") }

//go:noinline
func callerDepthTwo(l *Logger) { callerDepthOne(l) }

//go:noinline
func callerDepthThree(l *Logger) { callerDepthTwo(l) }

func TestCallerAttributionDepth(t *testing.T) {
	for depth, want := range []string{"callerDepthOne", "callerDepthTwo", "callerDepthThree"} {
		t.Run(strconv.Itoa(depth+1), func(t *testing.T) {
			buf := &syncBuffer{}
			l := MustNew(Config{Format: FormatJSON, Writer: buf, CallerDepth: depth + 1})
			callerDepthThree(l)
			record := lastJSONMap(t, buf)
			fn, _ := record["func"].(string)
			if !strings.HasSuffix(fn, "."+want) {
				t.Fatalf("func %q want suffix .%s", fn, want)
			}
		})
	}
}

func TestCallerAttributionNeverIqlogFrame(t *testing.T) {
	paths := []string{"callers.go:", "global_funcs.go:", "logger_funcs.go:", "compatibility.go:", "legacy.go:", "iqlog.go:", "bytesliceLine_"}
	cases := []struct {
		name string
		call func(*Logger)
	}{
		{"info", func(l *Logger) { l.Info("m") }},
		{"info event", func(l *Logger) { l.InfoEvent().Msg("m") }},
		{"log", func(l *Logger) { l.Log(LevelInfo, "m") }},
		{"print", func(l *Logger) { l.Print("m") }},
		{"warning", func(l *Logger) { l.Warning("m") }},
		{"fields", func(l *Logger) { l.LogWithFields(context.Background(), LevelInfo, map[string]any{"k": "v"}, "m") }},
		{"trace with", func(l *Logger) { l.TraceWith().Msg("m") }},
	}
	for _, format := range []Format{FormatConsole, FormatJSON} {
		t.Run(strconv.Itoa(int(format)), func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					buf := &syncBuffer{}
					l := MustNew(Config{Format: format, Writer: buf, Level: LevelTrace, CallerDepth: 1})
					callerAttributionHelper(l, tc.call)
					out := buf.String()
					if format == FormatJSON {
						record := lastJSONMap(t, buf)
						file, fileOK := record["file"].(string)
						fn, funcOK := record["func"].(string)
						if !fileOK || !funcOK {
							t.Fatalf("caller not emitted: %#v", record)
						}
						out = file + " " + fn
					} else if !strings.Contains(out, "caller_attribution_test.go:") {
						t.Fatalf("caller not emitted in %q", out)
					}
					for _, path := range paths {
						if strings.Contains(out, path) {
							t.Fatalf("iqlog frame %q in %q", path, out)
						}
					}
				})
			}
		})
	}
}

func TestCallerAttributionEventAt(t *testing.T) {
	tests := []struct {
		name         string
		function     string
		file         string
		wantFunction string
		wantFile     string
		wantCaller   bool
	}{
		{"explicit caller", "app.fn", "app.go:12", "app.fn", "app.go:12", true},
		{"function only", "app.fn", "", "app.fn", "", true},
		{"file only", "", "app.go:12", "", "", false},
		{"empty caller", "", "", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := &syncBuffer{}
			l := MustNew(Config{Format: FormatJSON, Writer: buf, CallerDepth: 1})
			l.EventAt(LevelInfo, tc.function, tc.file).Msg("m")
			record := lastJSONMap(t, buf)
			fn, hasFunc := record["func"].(string)
			file, hasFile := record["file"].(string)
			// A non-empty function is required; a file alone is ignored.
			if hasFunc != tc.wantCaller || hasFile != tc.wantCaller {
				t.Fatalf("caller keys present func=%v file=%v record=%#v", hasFunc, hasFile, record)
			}
			if fn != tc.wantFunction || file != tc.wantFile {
				t.Fatalf("caller func=%q file=%q, want func=%q file=%q", fn, file, tc.wantFunction, tc.wantFile)
			}
		})
	}
}

//go:noinline
func callerDeepChain(l *Logger, remaining int) int {
	if remaining == 0 {
		_, _, line, _ := runtime.Caller(0)
		l.Info("deep")
		return line + 1
	}
	return callerDeepChain(l, remaining-1)
}

func TestCallerAttributionDeepStack(t *testing.T) {
	buf := &syncBuffer{}
	l := MustNew(Config{Format: FormatJSON, Writer: buf, CallerDepth: 1})
	wantLine := callerDeepChain(l, maxCallerFrames+8)
	// Parsing the output proves that exhausting the bounded frame buffer did
	// not panic or leave a partial record.
	record := lastJSONMap(t, buf)
	fn, hasFunc := record["func"].(string)
	file, hasFile := record["file"].(string)
	if hasFunc != hasFile {
		t.Fatalf("partial caller func=%q file=%q record=%#v", fn, file, record)
	}
	if hasFunc {
		if !strings.HasSuffix(fn, ".callerDeepChain") {
			t.Fatalf("func %q is neither absent nor the expected outer recursive frame", fn)
		}
		wantFile := "caller_attribution_test.go:" + strconv.Itoa(wantLine)
		if file != wantFile {
			t.Fatalf("file %q is neither absent nor the expected outer recursive frame %q", file, wantFile)
		}
	}
	if hasFile && strings.Contains(file, "iqlog.go:") {
		t.Fatalf("iqlog frame %q", file)
	}
}

//go:noinline
func callerAttributionMultiline(l *Logger) int {
	_, _, line, _ := runtime.Caller(0)
	l.Info(
		"multiline")
	return line + 1
}

func TestCallerAttributionUsesCallSiteLine(t *testing.T) {
	buf := &syncBuffer{}
	l := MustNew(Config{Format: FormatJSON, Writer: buf, CallerDepth: 1})
	wantLine := callerAttributionMultiline(l)
	record := lastJSONMap(t, buf)
	file, ok := record["file"].(string)
	if !ok {
		t.Fatalf("caller file not emitted: %#v", record)
	}
	want := "caller_attribution_test.go:" + strconv.Itoa(wantLine)
	if file != want {
		t.Fatalf("file %q want call site %q", file, want)
	}
}

func TestCallerAttributionAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are unstable under race")
	}
	zero := MustNew(Config{Format: FormatJSON, Writer: io.Discard, CallerDepth: 0})
	one := MustNew(Config{Format: FormatJSON, Writer: io.Discard, CallerDepth: 1})
	zeroAllocs := testing.AllocsPerRun(1000, func() { zero.InfoEvent().Str("k", "v").Msg("m") })
	oneAllocs := testing.AllocsPerRun(1000, func() { one.InfoEvent().Str("k", "v").Msg("m") })
	t.Logf("CallerDepth 0 allocations: %f", zeroAllocs)
	t.Logf("CallerDepth 1 allocations: %f", oneAllocs)
	if zeroAllocs != 0 {
		t.Fatalf("CallerDepth 0 allocations = %f, want 0", zeroAllocs)
	}
	// The stack scan uses runtime.CallersFrames because, as documented by
	// runtime.Callers, iterating raw PCs cannot account for inlining or adjust
	// return PCs to call PCs correctly. The measured cost is the CallersFrames
	// iterator plus inline-frame resolution; it must not exceed the 2.0 ceiling.
	const ceilingOneAllocs = 2.0
	if oneAllocs > ceilingOneAllocs {
		t.Fatalf("CallerDepth 1 allocations = %f, exceeds ceiling %f (measured)", oneAllocs, ceilingOneAllocs)
	}
}

// slogRecordWithLibraryPC builds a record whose program counter resolves to an
// iqlog method, exercising the handler's internal-frame fallback scan.
//
//go:noinline
func slogRecordWithLibraryPC() slog.Record {
	pc := reflect.ValueOf((*Logger).Info).Pointer()
	return slog.NewRecord(time.Time{}, slog.LevelInfo, "m", pc)
}

func TestSlogCallerFallsBackForInternalPC(t *testing.T) {
	buf := &syncBuffer{}
	l := MustNew(Config{Format: FormatJSON, Writer: buf, CallerDepth: 1})
	if err := l.SlogHandler().Handle(context.Background(), slogRecordWithLibraryPC()); err != nil {
		t.Fatal(err)
	}
	record := lastJSONMap(t, buf)
	file, _ := record["file"].(string)
	fn, _ := record["func"].(string)
	if !strings.HasSuffix(fn, ".TestSlogCallerFallsBackForInternalPC") {
		t.Fatalf("fallback caller func %q, want test frame", fn)
	}
	if !strings.HasPrefix(file, "caller_attribution_test.go:") {
		t.Fatalf("fallback caller file %q, want caller_attribution_test.go", file)
	}
	if strings.Contains(file, "iqlog.go") {
		t.Fatalf("fallback reported iqlog frame: func=%q file=%q", fn, file)
	}
}

func TestCaptureCallerPCSkipsInfraFrame(t *testing.T) {
	pc := reflect.ValueOf(runtime.Callers).Pointer()
	var data callerData
	captureCallerPC(pc, 1, CallerPathRelative, &data)
	if strings.Contains(string(data.callerFunc[:data.callerFuncLen]), "runtime") {
		t.Fatalf("runtime caller was emitted: func=%q file=%q", data.callerFunc[:data.callerFuncLen], data.callerFile[:data.callerFileLen])
	}
}

// Every wrapper writes its message at its level.
func TestWrappersWriteTheirRecord(t *testing.T) {
	old := Default()
	t.Cleanup(func() { SetDefault(old) })
	buf := &syncBuffer{}
	exits := 0
	l := MustNew(Config{Format: FormatJSON, Writer: buf, Level: LevelTrace, ExitFunc: func(int) { exits++ }})
	SetDefault(l)
	for _, tc := range []struct {
		name, level, message string
		call                 func()
	}{
		{"Trace", "TRACE", "m 1", func() { Trace("m", 1) }},
		{"Tracef", "TRACE", "m=1", func() { Tracef("m=%d", 1) }},
		{"Traceln", "TRACE", "m 1", func() { Traceln("m", 1) }},
		{"Debug", "DEBUG", "m 1", func() { Debug("m", 1) }},
		{"Debugf", "DEBUG", "m=1", func() { Debugf("m=%d", 1) }},
		{"Debugln", "DEBUG", "m 1", func() { Debugln("m", 1) }},
		{"Info", "INFO", "m 1", func() { Info("m", 1) }},
		{"Infof", "INFO", "m=1", func() { Infof("m=%d", 1) }},
		{"Infoln", "INFO", "m 1", func() { Infoln("m", 1) }},
		{"Warn", "WARN", "m 1", func() { Warn("m", 1) }},
		{"Warnf", "WARN", "m=1", func() { Warnf("m=%d", 1) }},
		{"Warnln", "WARN", "m 1", func() { Warnln("m", 1) }},
		{"Warning", "WARN", "m 1", func() { Warning("m", 1) }},
		{"Warningf", "WARN", "m=1", func() { Warningf("m=%d", 1) }},
		{"Warningln", "WARN", "m 1", func() { Warningln("m", 1) }},
		{"Error", "ERROR", "m 1", func() { Error("m", 1) }},
		{"Errorf", "ERROR", "m=1", func() { Errorf("m=%d", 1) }},
		{"Errorln", "ERROR", "m 1", func() { Errorln("m", 1) }},
		{"Fatal", "FATAL", "m 1", func() { Fatal("m", 1) }},
		{"Fatalf", "FATAL", "m=1", func() { Fatalf("m=%d", 1) }},
		{"Fatalln", "FATAL", "m 1", func() { Fatalln("m", 1) }},
		{"Panic", "PANIC", "m 1", func() { Panic("m", 1) }},
		{"Panicf", "PANIC", "m=1", func() { Panicf("m=%d", 1) }},
		{"Panicln", "PANIC", "m 1", func() { Panicln("m", 1) }},
		{"Print", "INFO", "m1", func() { Print("m", 1) }},
		{"Printf", "INFO", "m=1", func() { Printf("m=%d", 1) }},
		{"Println", "INFO", "m 1", func() { Println("m", 1) }},
		{"Log", "WARN", "m 1", func() { Log(LevelWarn, "m", 1) }},
		{"Logf", "WARN", "m=1", func() { Logf(LevelWarn, "m=%d", 1) }},
		{"Logln", "WARN", "m 1", func() { Logln(LevelWarn, "m", 1) }},
		{"WithFields", "INFO", "m", func() { WithFields(map[string]any{"k": 1}).Info("m") }},
		{"WithError", "INFO", "m", func() { WithError(context.Canceled).Info("m") }},
		{"Logger.Tracef", "TRACE", "m=1", func() { l.Tracef("m=%d", 1) }},
		{"Logger.Traceln", "TRACE", "m 1", func() { l.Traceln("m", 1) }},
		{"Logger.Debugf", "DEBUG", "m=1", func() { l.Debugf("m=%d", 1) }},
		{"Logger.Debugln", "DEBUG", "m 1", func() { l.Debugln("m", 1) }},
		{"Logger.Errorf", "ERROR", "m=1", func() { l.Errorf("m=%d", 1) }},
		{"Logger.Errorln", "ERROR", "m 1", func() { l.Errorln("m", 1) }},
		{"TraceWith", "TRACE", "m", func() { TraceWith().Msg("m") }},
		{"DebugWith", "DEBUG", "m", func() { DebugWith().Msg("m") }},
		{"InfoWith", "INFO", "m", func() { InfoWith().Msg("m") }},
		{"WarnWith", "WARN", "m", func() { WarnWith().Msg("m") }},
		{"ErrorWith", "ERROR", "m", func() { ErrorWith().Msg("m") }},
		{"FatalWith", "FATAL", "m", func() { FatalWith().Msg("m") }},
		{"PanicWith", "PANIC", "m", func() { PanicWith().Msg("m") }},
		{"Logger.TraceWith", "TRACE", "m", func() { l.TraceWith().Msg("m") }},
		{"Logger.DebugWith", "DEBUG", "m", func() { l.DebugWith().Msg("m") }},
		{"Logger.InfoWith", "INFO", "m", func() { l.InfoWith().Msg("m") }},
		{"Logger.WarnWith", "WARN", "m", func() { l.WarnWith().Msg("m") }},
		{"Logger.ErrorWith", "ERROR", "m", func() { l.ErrorWith().Msg("m") }},
		{"Logger.FatalWith", "FATAL", "m", func() { l.FatalWith().Msg("m") }},
		{"Logger.PanicWith", "PANIC", "m", func() { l.PanicWith().Msg("m") }},
	} {
		buf.Reset()
		exits = 0
		panicked := func() (p any) {
			defer func() { p = recover() }()
			tc.call()
			return nil
		}()
		if (panicked != nil) != (tc.level == "PANIC") || (exits == 1) != (tc.level == "FATAL") {
			t.Errorf("%s: panic %v, %d exits", tc.name, panicked, exits)
		}
		if rec := lastJSONMap(t, buf); rec["level"] != tc.level || rec["message"] != tc.message {
			t.Errorf("%s wrote %q, want level %s and message %q", tc.name, buf.String(), tc.level, tc.message)
		}
	}
}

// Every setting wrapper changes its setting. SetNewLine is a documented no-op.
func TestWrappersChangeTheirSetting(t *testing.T) {
	old := Default()
	t.Cleanup(func() { SetDefault(old) })
	out := &syncBuffer{}
	for name, tc := range map[string]struct {
		call func(*Logger)
		want func(Config) bool
	}{
		"Init":                       {func(*Logger) { Init("app", "", true) }, func(c Config) bool { return c.ApplicationName == "app" && c.Level == LevelDebug }},
		"SetWriter":                  {func(*Logger) { _ = SetWriter(out) }, func(c Config) bool { return c.Writer == out }},
		"SetLevel":                   {func(*Logger) { SetLevel(LevelError) }, func(c Config) bool { return c.Level == LevelError }},
		"SetDebugMode":               {func(*Logger) { SetDebugMode(true) }, func(c Config) bool { return c.Level == LevelDebug }},
		"SetCallerDepth":             {func(*Logger) { SetCallerDepth(2) }, func(c Config) bool { return c.CallerDepth == 2 }},
		"SetUseColour":               {func(*Logger) { SetUseColour(true) }, func(c Config) bool { return c.Color }},
		"SetUseColor":                {func(*Logger) { SetUseColor(true) }, func(c Config) bool { return c.Color }},
		"SetJSONTimeMode":            {func(*Logger) { SetJSONTimeMode(JSONTimeUTC) }, func(c Config) bool { return c.Format == FormatJSON && c.JSONTimeMode == JSONTimeUTC }},
		"SetApplicationName":         {func(*Logger) { SetApplicationName("app") }, func(c Config) bool { return c.ApplicationName == "app" }},
		"Logger.SetAsyncWriter":      {func(l *Logger) { _ = l.SetAsyncWriter(out) }, func(c Config) bool { return c.WriterMode == WriterAsync && c.Writer == out }},
		"Logger.SetRingbufferWriter": {func(l *Logger) { _ = l.SetRingbufferWriter(out) }, func(c Config) bool { return c.WriterMode == WriterRing && c.Writer == out }},
	} {
		l := MustNew(Config{Writer: io.Discard})
		SetDefault(l)
		tc.call(l)
		if got := Default().Config(); !tc.want(got) {
			t.Errorf("%s had no effect: %+v", name, got)
		}
		_ = Default().Close()
	}
	// Flush reports what the default logger recorded
	SetDefault(MustNew(Config{Writer: failingWriter{}}))
	Info("fails")
	if Flush() == nil {
		t.Error("Flush did not report the write error of the default logger")
	}
}

func TestCallerAttributionFramePredicates(t *testing.T) {
	cases := []struct {
		name         string
		function     string
		file         string
		wantInternal bool
		wantInfra    bool
	}{
		{"library frame", "github.com/iqhive/iqlog.Warnf", "compatibility.go", true, false},
		{"library method", "github.com/iqhive/iqlog.(*Logger).Print", "legacy.go", true, false},
		{"legacy v3", "bitbucket.org/iqhive/iqlog/v3.Warnf", "compat.go", true, false},
		{"legacy v4", "bitbucket.org/iqhive/iqlog/v4.X", "x.go", true, false},
		{"sibling with dash", "github.com/iqhive/iqlog-app.Foo", "main.go", false, false},
		{"sibling with suffix", "github.com/iqhive/iqlogx.Y", "y.go", false, false},
		{"in-package test helper", "github.com/iqhive/iqlog.helper", "caller_attribution_test.go", false, false},
		{"runtime", "runtime.Callers", "extern.go", false, true},
		{"stdlib log", "log.Printf", "log.go", false, true},
		{"stdlib slog", "log/slog.Info", "logger.go", false, true},
		{"stdlib slog method", "log/slog.(*Logger).Info", "logger.go", false, true},
		{"stdlib slog value method", "log/slog.Value.Resolve", "value.go", false, true},
		{"stdlib log closure", "log.Println.func1", "log.go", false, true},
		{"runtime closure", "runtime.main.func1", "proc.go", false, true},
		{"runtime generic", "runtime.callCleanup[...]", "mcleanup.go", false, true},
		{"package below runtime", "runtime/debug.Stack", "stack.go", false, false},
		{"package below slog", "log/slog/internal/buffer.New", "buffer.go", false, false},
		{"user module starting log", "log.example.com/x.Fn", "log.go", false, false},
		{"user module starting runtime", "runtime.example/x.Fn", "runtime.go", false, false},
		{"user package named log", "github.com/acme/log.Foo", "log.go", false, false},
		{"empty name", "", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isInternalFrame(tc.function, tc.file); got != tc.wantInternal {
				t.Errorf("isInternalFrame(%q, %q) = %v, want %v", tc.function, tc.file, got, tc.wantInternal)
			}
			if got := isInfraFrame(tc.function); got != tc.wantInfra {
				t.Errorf("isInfraFrame(%q) = %v, want %v", tc.function, got, tc.wantInfra)
			}
		})
	}
}

// CallerPathMode selects the caller's form: repository-relative by default,
// the full import path, the package name alone, or no function at all. The
// test's own package is a repository root, so its relative and short forms
// coincide.
func TestCallerPathModes(t *testing.T) {
	pkg := reflect.TypeOf(Logger{}).PkgPath()
	fn := ".TestCallerPathModes"
	for _, tc := range []struct {
		mode CallerPathMode
		fn   string // "" when no function is reported
	}{
		{CallerPathRelative, pkg[strings.LastIndexByte(pkg, '/')+1:] + fn},
		{CallerPathLong, pkg + fn},
		{CallerPathShort, pkg[strings.LastIndexByte(pkg, '/')+1:] + fn},
		{CallerPathFile, ""},
	} {
		buf := &syncBuffer{}
		l := MustNew(Config{Format: FormatJSON, Writer: buf, CallerDepth: 1, CallerPathMode: tc.mode})
		l.Info("m")
		rec := lastJSONMap(t, buf)
		if got, present := rec["func"]; tc.fn == "" && present || tc.fn != "" && got != tc.fn {
			t.Errorf("json mode %d: func %v, want %q", tc.mode, got, tc.fn)
		}
		if file, _ := rec["file"].(string); !strings.HasPrefix(file, "caller_attribution_test.go:") {
			t.Errorf("json mode %d: file %q, want the basename", tc.mode, file)
		}

		buf.Reset()
		l = MustNew(Config{Writer: buf, DisableColor: true, CallerDepth: 1, CallerPathMode: tc.mode})
		l.Info("m")
		want := "INFO [caller_attribution_test.go:"
		if tc.fn != "" {
			want = "INFO [" + tc.fn + " caller_attribution_test.go:"
		}
		if got := buf.String(); !strings.HasPrefix(got, want) {
			t.Errorf("console mode %d: %q, want prefix %q", tc.mode, got, want)
		}
	}
}

// A frame below a dependency repository's root renders in each
// CallerPathMode through the real encoder. The frame is synthetic, so the
// result does not depend on the test binary's build information.
func TestCallerPathModesRenderRepositoryFrame(t *testing.T) {
	const (
		fn   = "github.com/iqhive/netsplain/pkg/client.(*Client).DiscoverMTUWithHintAndProgress"
		file = "/build/netsplain/pkg/client/client.go"
		line = 1676
	)
	for _, tc := range []struct {
		mode          CallerPathMode
		console, json string
	}{
		{
			CallerPathLong,
			"[github.com/iqhive/netsplain/pkg/client.(*Client).DiscoverMTUWithHintAndProgress client.go:1676] ",
			`,"func":"github.com/iqhive/netsplain/pkg/client.(*Client).DiscoverMTUWithHintAndProgress","file":"client.go:1676"`,
		},
		{
			CallerPathRelative,
			"[pkg/client.(*Client).DiscoverMTUWithHintAndProgress client.go:1676] ",
			`,"func":"pkg/client.(*Client).DiscoverMTUWithHintAndProgress","file":"client.go:1676"`,
		},
		{
			CallerPathShort,
			"[client.(*Client).DiscoverMTUWithHintAndProgress client.go:1676] ",
			`,"func":"client.(*Client).DiscoverMTUWithHintAndProgress","file":"client.go:1676"`,
		},
		{
			CallerPathFile,
			"[client.go:1676] ",
			`,"file":"client.go:1676"`,
		},
	} {
		for _, jsonMode := range []bool{false, true} {
			e := &Event{config: &loggerConfig{callerPathMode: tc.mode}, captureCaller: 1, jsonMode: jsonMode}
			e.callerData.set(callerFuncName(fn, tc.mode), file, line)
			e.addCallers(nil)
			want := tc.console
			if jsonMode {
				want = tc.json
			}
			if got := string(e.output); got != want {
				t.Errorf("mode %d json=%v: %s, want %s", tc.mode, jsonMode, got, want)
			}
		}
	}
}

// EventAt's explicit caller is reported as given in every mode that shows a
// function. CallerPathFile shows its file alone, and nothing when it has no
// file.
func TestCallerPathModesKeepEventAtText(t *testing.T) {
	for _, mode := range []CallerPathMode{CallerPathRelative, CallerPathLong, CallerPathShort} {
		buf := &syncBuffer{}
		l := MustNew(Config{Writer: buf, DisableColor: true, CallerPathMode: mode})
		l.EventAt(LevelInfo, "github.com/org/repo/worker.run", "worker.go:84").Msg("a")
		if got, want := buf.String(), "INFO [github.com/org/repo/worker.run worker.go:84] a\n"; got != want {
			t.Errorf("mode %d: %q, want %q", mode, got, want)
		}
	}
	buf := &syncBuffer{}
	l := MustNew(Config{Writer: buf, DisableColor: true, CallerPathMode: CallerPathFile})
	l.EventAt(LevelInfo, "github.com/org/repo/worker.run", "worker.go:84").Msg("a")
	l.EventAt(LevelInfo, "github.com/org/repo/worker.run", "").Msg("b")
	if got, want := buf.String(), "INFO [worker.go:84] a\nINFO b\n"; got != want {
		t.Fatalf("file mode console %q, want %q", got, want)
	}
	buf.Reset()
	l = MustNew(Config{Format: FormatJSON, Writer: buf, CallerPathMode: CallerPathFile})
	l.EventAt(LevelInfo, "github.com/org/repo/worker.run", "worker.go:84").Msg("a")
	if got, want := buf.String(), `{"level":"INFO","file":"worker.go:84","message":"a"}`+"\n"; got != want {
		t.Fatalf("file mode json %q, want %q", got, want)
	}
}
