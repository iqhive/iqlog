package iqlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"
)

var errNilWriter = errors.New("iqlog: nil writer")

const (
	defaultConsoleTimestampLayout = "2006-01-02T15:04:05.000000"
)

var (
	ErrClosed       = errors.New("iqlog: logger closed")
	ErrWriteDropped = errors.New("iqlog: write dropped because buffer is full")
)

type WriterMode uint8

const (
	WriterSync WriterMode = iota
	WriterAsync
	WriterRing
)

type OverflowPolicy uint8

const (
	OverflowBlock OverflowPolicy = iota
	OverflowDrop
	OverflowSync
)

// JSONTimeMode controls timestamp output for JSON records.
type JSONTimeMode uint8

const (
	// JSONTimeDisabled omits the timestamp from JSON records.
	JSONTimeDisabled JSONTimeMode = iota
	// JSONTimeUTC emits the default fixed-width UTC timestamp using the fast path.
	JSONTimeUTC
	// JSONTimeCustom formats JSON timestamps with Config.TimestampLayout.
	JSONTimeCustom
)

// CallerPathMode selects how much of the caller's location a record
// reports when Config.CallerDepth is set.
type CallerPathMode uint8

const (
	// CallerPathRelative reports the function with its repository base
	// removed: a function in github.com/org/repo/pkg/client reads
	// "pkg/client.(*Client).Run client.go:42", and one in the repository's
	// root package keeps its package name, "repo.Run". A module that is not
	// hosted as host/owner/repository, such as go.uber.org/zap, has its
	// module path removed instead. Standard-library functions are left
	// unchanged. It is the default.
	CallerPathRelative CallerPathMode = iota
	// CallerPathLong reports the function's full import path:
	// "github.com/org/repo/pkg/client.(*Client).Run client.go:42".
	CallerPathLong
	// CallerPathShort reports the function with only its package's own
	// name: "client.(*Client).Run client.go:42".
	CallerPathShort
	// CallerPathFile reports no function at all, only the file and line:
	// "client.go:42". JSON records omit the func key.
	CallerPathFile
)

// Format selects the record encoding.
type Format uint8

const (
	FormatConsole Format = iota
	FormatJSON
)

// Config configures a Logger. The zero value uses synchronous console output
// to stderr at info level.
type Config struct {
	Format Format
	Level  Level
	Writer io.Writer
	// ConcurrentWriter skips serialization when Writer supports concurrent writes.
	ConcurrentWriter bool
	// EscapeFieldNames forces JSON escaping for every dynamic field name.
	// It is not needed for correctness: keys are always scanned and escaped
	// when they contain a byte that would break the JSON string. Set it only
	// to skip that scan's branch for keys already known to need escaping.
	EscapeFieldNames bool
	// IncludeTime controls console timestamps. JSON timestamps are
	// controlled by JSONTimeMode.
	IncludeTime bool
	// TimestampLayout is passed to time.Format when JSONTimeMode is
	// JSONTimeCustom. It also controls console timestamps.
	TimestampLayout string
	// JSONTimeMode controls timestamp output for JSON records. The zero
	// value (JSONTimeDisabled) omits the timestamp; set JSONTimeUTC or
	// JSONTimeCustom to opt in.
	JSONTimeMode JSONTimeMode
	CallerDepth  int
	// CallerPathMode selects how the caller's function is reported:
	// relative to its repository (the zero value, CallerPathRelative), with
	// its full import path (CallerPathLong), with only its package name
	// (CallerPathShort), or not at all, leaving the file and line
	// (CallerPathFile). It has no effect unless CallerDepth is set, except
	// that CallerPathFile also drops EventAt's function.
	CallerPathMode CallerPathMode
	// Color forces ANSI colors for console output. Terminal writers are
	// detected automatically unless DisableColor is set; Config reports the
	// forced value, not the detected one, so a round-trip does not turn a
	// detected terminal into a forced colour on a later, redirected writer.
	Color bool
	// DisableColor disables ANSI colors, including automatic terminal colors.
	// Config also reports it after SetUseColor(false), which SetUseColor(true)
	// takes back.
	DisableColor bool
	// colorOff is set by Config where DisableColor stands for
	// SetUseColor(false), which SetUseColor(true) can take back.
	colorOff        bool
	ApplicationName string
	SyslogHost      string
	// NativeLog routes output to the platform-native system log: os_log on
	// macOS (requires cgo) and the Event Log on Windows. ApplicationName
	// becomes the os_log subsystem / event source name. When set it takes
	// precedence over Writer and SyslogHost. The feature is opt-in; the
	// default path does no native-log work.
	NativeLog bool
	// Destinations get records as well, in addition to the output that Writer,
	// SyslogHost or NativeLog selects. Each has its own format, level and queue,
	// so Format, Level, Color, WriterMode, BufferSize and OverflowPolicy here are
	// for the logger's own output. What a record contains, such as the time and
	// the caller, is set here for all of them.
	//
	// SetConfig replaces them. A destination with the same Writer and BufferSize
	// as before keeps its queue, and so does a syslog server with the same
	// Address, Hostname, Program, Facility and BufferSize, along with its
	// connection. SetConfig waits up to 5 seconds for what the others have
	// queued. Loggers made with WithFields and the like follow such a change, as
	// they do for Writer, but those made before it leave out records below the
	// levels that were in use then.
	Destinations     []Destination
	ContextExtractor func(context.Context) map[string]any
	WriterMode       WriterMode
	BufferSize       int
	OverflowPolicy   OverflowPolicy
	ExitFunc         func(int)
	// Now is the clock records are stamped from; nil means time.Now. With
	// time.Now, the two fixed-width timestamps (JSONTimeUTC and the default
	// console layout) take a single reading of the wall clock per record
	// rather than time.Now's two. Any other function, including a closure
	// around time.Now, is called for every record.
	Now func() time.Time
}

type loggerConfig struct {
	format Format
	level  Level
	// includeTime is for records in format. Destinations can have the other
	// one, and their records go by consoleTime, which is Config.IncludeTime, or
	// by jsonTimeMode.
	includeTime     bool
	consoleTime     bool
	timestampLayout string
	jsonTimeMode    JSONTimeMode
	callerDepth     int
	callerPathMode  CallerPathMode
	// color allows colour in console records: on every destination when
	// colorForced is set, otherwise where the writer in use was detected to be
	// a terminal (outputState.terminal). It is off for DisableColor, which is
	// disableColor, and after SetUseColor(false). colorForced is what
	// Config.Color asked for and what Config() reports.
	color            bool
	colorForced      bool
	disableColor     bool
	applicationName  string
	contextExtractor func(context.Context) map[string]any
	exitFunc         func(int)
	now              func() time.Time
	// fastClock is set when every record this configuration stamps can take
	// the single-read wall clock (wallClock, in clock_linux_amd64.go and
	// clock_other.go): the clock is time.Now itself and the timestamp is one
	// of the two fixed-width microsecond encoders, JSONTimeUTC or the
	// default console layout. Any other layout or clock calls now for every
	// record. It is derived from the other fields by usesFastClock, in
	// snapshot and again in updateConfig, because the format and time mode
	// can change after the snapshot is built.
	fastClock bool
	// microClock is fastClock for records that go to destinations, where one
	// reading has to do for both formats.
	microClock       bool
	escapeFieldNames bool
}

// defaultBufferSize is the number of records a queue holds when the
// configuration does not say.
const defaultBufferSize = 1000

func normalizeConfig(cfg Config) Config {
	cfg.Level = clampLevel(cfg.Level)
	if cfg.Writer == nil {
		cfg.Writer = os.Stderr
	}
	// The convenience names are resolved for every mode; a real Go layout
	// passes through normalizeTimestampLayout unchanged. Only the default is
	// mode-specific: a custom JSON timestamp has no default layout (validation
	// requires one), while the console default is the fixed-width fast path.
	if cfg.TimestampLayout != "" {
		cfg.TimestampLayout = normalizeTimestampLayout(cfg.TimestampLayout)
	} else if !(cfg.Format == FormatJSON && cfg.JSONTimeMode == JSONTimeCustom) {
		cfg.TimestampLayout = defaultConsoleTimestampLayout
	}
	if cfg.BufferSize == 0 {
		cfg.BufferSize = defaultBufferSize
	}
	cfg.Destinations = normalizeDestinations(cfg.Destinations)
	if cfg.WriterMode == WriterRing && cfg.OverflowPolicy == OverflowBlock {
		cfg.OverflowPolicy = OverflowSync
	}
	if cfg.ExitFunc == nil {
		cfg.ExitFunc = os.Exit
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

// maxBufferSize bounds Config.BufferSize. The queue is allocated in full when
// it is created, 40 bytes a record on 64-bit platforms, so a mistyped size
// would otherwise panic or exhaust the memory.
const maxBufferSize = 1 << 24

var (
	errFormat         = errors.New("iqlog: invalid format")
	errOverflowPolicy = errors.New("iqlog: invalid overflow policy")
)

func validateBufferSize(size int) error {
	if size < 0 {
		return errors.New("iqlog: buffer size must not be negative")
	}
	if size > maxBufferSize {
		return fmt.Errorf("iqlog: buffer size must not exceed %d records", maxBufferSize)
	}
	return nil
}

func validateConfig(cfg Config) error {
	if cfg.Format > FormatJSON {
		return errFormat
	}
	if cfg.CallerDepth < 0 {
		return errors.New("iqlog: caller depth must not be negative")
	}
	if cfg.CallerPathMode > CallerPathFile {
		return errors.New("iqlog: invalid caller path mode")
	}
	if err := validateBufferSize(cfg.BufferSize); err != nil {
		return err
	}
	if cfg.WriterMode > WriterRing {
		return errors.New("iqlog: invalid writer mode")
	}
	if cfg.OverflowPolicy > OverflowSync {
		return errOverflowPolicy
	}
	if cfg.JSONTimeMode > JSONTimeCustom {
		return errors.New("iqlog: invalid JSON time mode")
	}
	if err := validateJSONTime(cfg.Format, cfg); err != nil {
		return err
	}
	for i, d := range cfg.Destinations {
		if err := validateDestination(d, cfg); err != nil {
			return destinationError(i, err)
		}
	}
	return nil
}

func validateJSONTime(format Format, cfg Config) error {
	if format == FormatJSON && cfg.JSONTimeMode == JSONTimeCustom && cfg.TimestampLayout == "" {
		return errors.New("iqlog: custom JSON time mode requires a timestamp layout")
	}
	return nil
}

func nilWriter(w io.Writer) bool {
	return w == nil || isNilPointer(w)
}

// isNilPointer reports whether v is a non-nil interface holding a nil
// pointer. Calling a method through such a value dereferences nil inside the
// method, so the encoders treat it as the nil it is. The reflect calls do not
// allocate for a pointer value, and every caller checks for an untyped nil
// first so the common path pays nothing.
func isNilPointer(v any) bool {
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// colorsTerminal reports whether dest, which l is about to install under cfg,
// is a terminal that shows colour. The logger copies that share the writer all
// go by the answer, and each applies its own format and colour settings when it
// encodes a record, so those of cfg do not enter into it. They only decide
// whether there is anything to ask: probing prepares a Windows console for
// escape sequences, which it is spared while no logger here would write any.
//
// Detection is only meaningful for the writer actually in use, so callers pass
// the syslog connection or native handle rather than Config.Writer when those
// are selected; neither is a terminal, so the record stays plain.
func (l *Logger) colorsTerminal(cfg *loggerConfig, dest io.Writer) bool {
	switch {
	case !cfg.color:
	case cfg.colorForced:
		// nothing to detect, but a Windows console has to be told to
		// interpret the sequences
		enableConsoleColor(dest)
	case cfg.format == FormatConsole:
		l.writer.detectColor.Store(true)
	}
	return l.writer.detectColor.Load() && terminalWriter(dest)
}

// updateConfig applies update to a fresh copy of the configuration snapshot
// and publishes it. The level fast path is republished from the same snapshot
// under cfgMu so a concurrent updateConfig or setConfig cannot leave
// Logger.level and loggerConfig.level disagreeing. fastClock is derived from
// fields update may have changed (SetJSONTimeMode rewrites the format and
// time mode), so it is recomputed rather than carried over from the copy.
func (l *Logger) updateConfig(update func(*loggerConfig)) {
	l.cfgMu.Lock()
	next := *l.config.Load()
	update(&next)
	next.fastClock = next.usesFastClock()
	l.config.Store(&next)
	l.level.Store(int32(l.writer.destinations.Load().gate(next.level)))
	l.cfgMu.Unlock()
}

func (l *Logger) setConfig(input Config) error {
	if err := validateConfig(input); err != nil {
		return err
	}
	if input.Writer != nil && nilWriter(input.Writer) {
		return errNilWriter
	}
	cfg := normalizeConfig(input)
	// This logger's own queue, handed back in through GetWriter, is unwrapped:
	// it is about to be retired below, and the mode requested by cfg decides
	// whether the destination underneath gets a fresh queue.
	configured := unwrapQueue(cfg.Writer, &l.writer.writeMu)
	if cfg.SyslogHost != "" && !cfg.NativeLog {
		var err error
		configured, err = prepareSyslog(cfg.SyslogHost, cfg.ApplicationName, l.writer)
		if err != nil {
			return err
		}
	}
	var native nativeLogWriter
	if cfg.NativeLog {
		var err error
		native, err = prepareNativeLog(cfg, l.writer)
		if err != nil {
			return err
		}
		configured = native
	}
	if nilWriter(configured) {
		return errNilWriter
	}
	active := configured
	switch cfg.WriterMode {
	case WriterAsync:
		active = newAsyncWriter(configured, cfg.BufferSize, cfg.OverflowPolicy, l.queueError, &l.writer.writeMu)
	case WriterRing:
		active = newAsyncWriter(configured, cfg.BufferSize, cfg.OverflowPolicy, l.queueError, &l.writer.writeMu)
	}
	snapshot := cfg.snapshot()
	next := &outputState{
		out: active, configured: configured, native: native,
		concurrent: cfg.ConcurrentWriter || configured == io.Discard || cfg.WriterMode != WriterSync,
		syslogHost: cfg.SyslogHost, nativeLog: cfg.NativeLog,
		writerMode: cfg.WriterMode, bufferSize: cfg.BufferSize, overflowPolicy: cfg.OverflowPolicy,
		concurrentWriter: cfg.ConcurrentWriter,
		// Colour is detected on the destination actually written to, so a
		// process started from a terminal does not colour its syslog datagrams.
		terminal: l.colorsTerminal(snapshot, configured),
	}
	destinations := l.newDestinationSet(cfg.Destinations, snapshot)
	l.writer.mu.Lock()
	if l.writer.closed.Load() {
		l.writer.mu.Unlock()
		_ = l.writer.retireWriter(active, nil)
		return ErrClosed
	}
	old := l.writer.active.Load()
	l.writer.active.Store(next)
	deadline := time.Now().Add(destinationDrainWait)
	left := l.useDestinations(destinations)
	l.cfgMu.Lock()
	l.config.Store(snapshot)
	l.level.Store(int32(destinations.gate(cfg.Level)))
	l.cfgMu.Unlock()
	// The replaced destinations have a time limit and the previous writer has
	// none, so they do not wait for it.
	var leaving sync.WaitGroup
	leaving.Go(func() { drain(left, deadline, destinationOutput.close) })
	// The previous writer is drained while writer.mu is still held, so a
	// concurrent Flush observes the new writer only after the records accepted
	// by the old one have been written.
	err := l.writer.retireWriter(old.out, configured)
	l.writer.mu.Unlock()
	leaving.Wait()
	return err
}

func (l *Logger) queueError(err error) {
	if errors.Is(err, ErrWriteDropped) {
		l.writer.dropped.Add(1)
	}
	l.recordWriteErr(err)
}

// Config returns a copy of the logger's current configuration. While a
// SetConfig is in progress, the copy can pair the new writer with the old
// format.
func (l *Logger) Config() Config {
	cfg := l.config.Load()
	state := l.writer.active.Load()
	set := l.writer.destinations.Load()
	includeTime := cfg.includeTime
	if set.uses(FormatConsole) {
		// what was given, and not what a JSON logger makes of it
		includeTime = cfg.consoleTime
	}
	return Config{
		Format: cfg.format, Level: cfg.level, Writer: state.configured,
		ConcurrentWriter: state.concurrentWriter,
		EscapeFieldNames: cfg.escapeFieldNames,
		IncludeTime:      includeTime, TimestampLayout: cfg.timestampLayout, JSONTimeMode: cfg.jsonTimeMode,
		CallerDepth: cfg.callerDepth, CallerPathMode: cfg.callerPathMode, Color: cfg.colorForced, DisableColor: !cfg.color,
		colorOff:        !cfg.color && !cfg.disableColor,
		ApplicationName: cfg.applicationName, SyslogHost: state.syslogHost, NativeLog: state.nativeLog,
		Destinations:     set.configured(),
		ContextExtractor: cfg.contextExtractor, ExitFunc: cfg.exitFunc, Now: cfg.now,
		WriterMode: state.writerMode, BufferSize: state.bufferSize, OverflowPolicy: state.overflowPolicy,
	}
}

// SetConfig replaces the writer and then the formatting configuration. Each
// step is atomic, but a record logged between the two can reach the new writer
// in the old format.
func (l *Logger) SetConfig(cfg Config) error { return l.setConfig(cfg) }

// syslogAddr gives a bare host the default syslog port. Bare IPv6 literals
// contain colons themselves, so the check is a real host:port split rather
// than a search for ':'.
func syslogAddr(host string) string {
	if host == "" {
		return host
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), "514")
}

func normalizeTimestampLayout(layout string) string {
	switch strings.ToLower(layout) {
	case "seconds":
		return "2006-01-02T15:04:05Z07:00"
	case "milliseconds":
		return "2006-01-02T15:04:05.000Z07:00"
	case "microseconds":
		return "2006-01-02T15:04:05.000000Z07:00"
	case "nanoseconds":
		return time.RFC3339Nano
	default:
		return layout
	}
}

func (cfg Config) snapshot() *loggerConfig {
	snapshot := &loggerConfig{
		format:           cfg.Format,
		level:            cfg.Level,
		consoleTime:      cfg.IncludeTime,
		timestampLayout:  cfg.TimestampLayout,
		jsonTimeMode:     cfg.JSONTimeMode,
		callerDepth:      cfg.CallerDepth,
		callerPathMode:   cfg.CallerPathMode,
		color:            !cfg.DisableColor,
		colorForced:      cfg.Color,
		disableColor:     cfg.DisableColor && !cfg.colorOff,
		applicationName:  cfg.ApplicationName,
		contextExtractor: cfg.ContextExtractor,
		exitFunc:         cfg.ExitFunc,
		now:              cfg.Now,
		escapeFieldNames: cfg.EscapeFieldNames,
	}
	snapshot.includeTime = snapshot.stamps(cfg.Format)
	snapshot.fastClock = snapshot.usesFastClock()
	snapshot.microClock = isPackageClock(cfg.Now) && cfg.TimestampLayout == defaultConsoleTimestampLayout
	return snapshot
}

// stamps reports whether records in format show the time.
func (cfg *loggerConfig) stamps(format Format) bool {
	if format == FormatJSON {
		return cfg.jsonTimeMode != JSONTimeDisabled
	}
	return cfg.consoleTime
}

// showsTime reports whether records in one of formats show the time.
func (cfg *loggerConfig) showsTime(formats formatSet) bool {
	return formats&(1<<FormatConsole) != 0 && cfg.stamps(FormatConsole) || formats&(1<<FormatJSON) != 0 && cfg.stamps(FormatJSON)
}

// clock reads the time for a record that goes to destinations.
func (cfg *loggerConfig) clock() time.Time {
	if cfg.microClock {
		sec, usec := wallClock()
		return time.Unix(sec, usec*1000)
	}
	return cfg.now()
}

// usesFastClock reports whether every record stamped under cfg can take the
// single-read wall clock: the clock is time.Now itself and the timestamp in
// use is a fixed-width microsecond encoder. A custom layout may ask for more
// than the microsecond that clock reads, so it always calls now.
func (cfg *loggerConfig) usesFastClock() bool {
	if !cfg.includeTime || !isPackageClock(cfg.now) {
		return false
	}
	if cfg.format == FormatJSON {
		return cfg.jsonTimeMode == JSONTimeUTC
	}
	return cfg.timestampLayout == defaultConsoleTimestampLayout
}

// isPackageClock reports whether now is time.Now itself: what an unset
// Config.Now normalizes to, and what Config() reports back for it, so the
// fast clock survives a configuration round trip. Any other function,
// including a closure around time.Now, is a caller's clock and is called as
// given; that is also the opt-out for anyone who wants every record to pay
// for a full time.Now.
func isPackageClock(now func() time.Time) bool {
	return now == nil || reflect.ValueOf(now).Pointer() == reflect.ValueOf(time.Now).Pointer()
}

func appendTimestamp(dst []byte, now time.Time, cfg *loggerConfig, jsonMode bool) []byte {
	if jsonMode {
		if cfg.jsonTimeMode == JSONTimeUTC {
			return appendDefaultJSONTimestamp(dst, now.UTC())
		}
		dst = append(dst, `{"time":"`...)
		start := len(dst)
		dst = now.AppendFormat(dst, cfg.timestampLayout)
		// the layout is caller-supplied and lands inside a JSON string
		dst = escapeJSONTail(dst, start)
		return append(dst, `",`...)
	}
	if cfg.timestampLayout == defaultConsoleTimestampLayout {
		start := len(dst)
		dst = append(dst, make([]byte, 29)...)
		if addTimeConsoleInPlaceCopy(now, dst[start:]) == 0 {
			return appendConsoleTimestampSlow(dst[:start], now)
		}
		return dst
	}
	dst = append(dst, '[')
	start := len(dst)
	dst = now.AppendFormat(dst, cfg.timestampLayout)
	// the layout is caller-supplied and lands in the console envelope, which
	// the whole-line scan does not cover
	dst = escapeConsoleTail(dst, start)
	return append(dst, ']', ' ')
}

func appendDefaultJSONTimestamp(dst []byte, now time.Time) []byte {
	start := len(dst)
	dst = append(dst, make([]byte, 37)...)
	if addTimeJSONInPlaceCopy(now, dst[start:]) == 0 {
		return appendJSONTimestampSlow(dst[:start], now)
	}
	dst = dst[:len(dst)-2]
	return append(dst, 'Z', '"', ',')
}

// defaultJSONTimestampLayout is what the fixed-width JSON fast path emits,
// for the fallback that handles years outside 0-9999.
const defaultJSONTimestampLayout = "2006-01-02T15:04:05.000000Z07:00"

// appendConsoleTimestampSlow is the default console timestamp for a year the
// fixed-width encoder cannot represent: the same layout, through the general
// formatter, which widens or signs the year as needed.
func appendConsoleTimestampSlow(dst []byte, now time.Time) []byte {
	dst = append(dst, '[')
	dst = now.AppendFormat(dst, defaultConsoleTimestampLayout)
	return append(dst, ']', ' ')
}

// appendJSONTimestampSlow is the JSONTimeUTC timestamp for a year the
// fixed-width encoder cannot represent. now is already in UTC, so the zone
// suffix renders as Z.
func appendJSONTimestampSlow(dst []byte, now time.Time) []byte {
	dst = append(dst, `{"time":"`...)
	dst = now.AppendFormat(dst, defaultJSONTimestampLayout)
	return append(dst, '"', ',')
}
