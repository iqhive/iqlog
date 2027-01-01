# iqlog

<p align="center">
  <img src="docs/hero.svg" width="836" alt="Animated terminal: iqlog resolves from hexadecimal noise; typed Go fields produce a JSON record; changing the level gate from INFO to DEBUG admits three then four records. An iqlog title card and the IQ Hive logo close the loop.">
</p>

Fast, low-allocation structured logging for Go.

## Badges

[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

`iqlog` provides a small configuration-driven logger, fluent typed events,
console and newline-delimited JSON output, optional caller and context fields,
and synchronous or buffered writers. The common disabled and typed structured
paths are designed to remain allocation-free.

> Requires Go 1.27 or newer.

## Contents

Getting started

- [Why iqlog?](#why-iqlog)
- [Installation](#installation)
- [Quick Start](#quick-start)
- [Configuration Reference](#configuration-reference)

Writing records

- [JSON Logging](#json-logging)
- [Logging API](#logging-api)
- [Structured Events](#structured-events)
- [Persistent Fields](#persistent-fields)
- [Context Fields](#context-fields)
- [Caller Information](#caller-information)
- [Color And Timestamps](#color-and-timestamps)
- [Package-Level Logger](#package-level-logger)

Connecting other code and destinations

- [Integrations](#integrations): [log/slog](#logslog),
  [Native System Logs](#native-system-logs), [Syslog](#syslog),
  [Several Destinations](#several-destinations)
- [Writer Modes](#writer-modes)
- [Flush, Errors, And Shutdown](#flush-errors-and-shutdown)

Guarantees and operations

- [Record Safety](#record-safety)
- [Writer Serialization](#writer-serialization)
- [Writer Ownership](#writer-ownership)
- [Performance Guidance](#performance-guidance)
- [Benchmarks](#benchmarks)
- [Migration And Compatibility](#migration-and-compatibility)
- [Development](#development)

## Why iqlog?

- **Typed structured events:** append strings, numbers, booleans, errors, times,
  durations, bytes, and raw JSON without reflection on common paths.
- **Human or machine output:** use compact colored console records locally and
  newline-delimited JSON in production.
- **Low hot-path overhead:** typed enabled events and disabled events are covered
  by allocation regression tests.
- **Explicit configuration:** construct independent loggers from a `Config` and
  pass them where they are needed.
- **Flexible delivery:** write synchronously, queue records asynchronously, and
  choose whether a full queue blocks, drops, or falls back to a direct write.
- **Several outputs at once:** send the same records to writers and syslog
  servers as well, each with its own format, level, and queue.
- **Production lifecycle:** flush accepted records, observe dropped records and
  writer errors, and close background workers cleanly.
- **Standard-library interop:** a `log/slog` handler routes libraries, and the
  standard `log` package, through the same logger, format, and level gate.
- **Incremental adoption:** package-level helpers and compatibility adapters are
  available while applications move toward explicit logger dependencies.

## Installation

```bash
go get github.com/iqhive/iqlog
```

Import the package:

```go
import "github.com/iqhive/iqlog"
```

## Quick Start

Create a logger and emit a normal message plus a typed event:

```go
package main

import (
	"os"

	"github.com/iqhive/iqlog"
)

func main() {
	log := iqlog.MustNew(iqlog.Config{
		Format:      iqlog.FormatConsole,
		Level:       iqlog.LevelInfo,
		Writer:      os.Stdout,
		IncludeTime: true,
	})

	log.Info("service started")
	log.InfoEvent().
		Str("service", "checkout").
		Int("port", 8080).
		Bool("tls", true).
		Msg("listening")
}
```

Console output resembles:

```text
[2026-08-29T14:03:12.481902] INFO service started
[2026-08-29T14:03:12.481947] INFO service=checkout port=8080 tls=true listening
```

`Config{}` is valid. It creates a synchronous console logger that writes to
`os.Stderr` at info level. `MustNew` is convenient for static startup
configuration; use `New` when configuration or writer setup errors should be
returned normally:

```go
log, err := iqlog.New(iqlog.Config{Writer: os.Stdout})
if err != nil {
	return err
}
```

## Configuration Reference

| Field | Purpose | Zero-value behavior |
| --- | --- | --- |
| `Format` | Console or JSON encoding | `FormatConsole` |
| `Level` | Minimum emitted level | `LevelInfo` |
| `Writer` | Destination implementing `io.Writer` | `os.Stderr` |
| `ConcurrentWriter` | Skip synchronous writer serialization | `false` |
| `EscapeFieldNames` | Always escape dynamic JSON keys, skipping the safety scan | `false` |
| `IncludeTime` | Include console timestamp | `false` |
| `TimestampLayout` | Console/custom JSON time layout | Microsecond console layout |
| `JSONTimeMode` | Disabled, UTC, or custom JSON timestamp | `JSONTimeDisabled` |
| `CallerDepth` | Capture caller frames; also resolves the call site of `log/slog` records | Disabled |
| `CallerPathMode` | Caller function form: repository-relative, full import path, package name only, or file only | `CallerPathRelative` |
| `Color` | Force ANSI console color | Terminal auto-detection |
| `DisableColor` | Disable forced and automatic color | `false` |
| `ApplicationName` | Application metadata, including syslog and native log setup | Empty |
| `SyslogHost` | Select syslog output | Empty |
| `Destinations` | Writers and syslog servers that get records as well, each with its own format and level | None |
| `NativeLog` | Route output to the platform system log (os_log / Event Log) | `false` |
| `ContextExtractor` | Convert context values to fields | Disabled |
| `WriterMode` | Sync, async, or ring compatibility mode | `WriterSync` |
| `BufferSize` | Number of queued records | `1000` |
| `OverflowPolicy` | Full-queue behavior | `OverflowBlock` |
| `ExitFunc` | Fatal termination hook | `os.Exit` |
| `Now` | Timestamp source | `time.Now` |

Prefer constructing a complete `Config` over applying setters one by one. A
complete value makes dependencies explicit and installs a coherent immutable
configuration snapshot. `Config()` returns a copy of the current configuration;
`SetConfig` replaces it and transitions the writer lifecycle safely.
`GetWriter` returns the active writer, which is the logger's queue in the async
modes, while `Config().Writer` returns the destination behind it. You can pass
either back to `SetConfig` or `SetWriter`: a logger never queues behind its own
queue. Do not wrap the queue in a writer of your own, though. After
`SetWriter(io.MultiWriter(log.GetWriter(), extra))` on an async logger, the next
record waits forever for a lock it already holds. To add an output, add a
[destination](#several-destinations), which also works next to `SyslogHost` and
`NativeLog`:

```go
cfg := log.Config()
cfg.Destinations = append(cfg.Destinations, iqlog.Destination{Writer: extra})
if err := log.SetConfig(cfg); err != nil {
	return err
}
```

Reconfiguration publishes the new writer before the new format snapshot, so a
lock-free reader can briefly observe the new writer with the old format; that
window is acknowledged and benign.

Each field is explained in the section that covers its feature; the
[table of contents](#contents) lists them in the order they usually matter.

## JSON Logging

Select `FormatJSON` for one JSON object per line. JSON timestamps are opt-in:
the zero value omits the timestamp, so set `JSONTimeMode` to opt in.

```go
log := iqlog.MustNew(iqlog.Config{
	Format:       iqlog.FormatJSON,
	Writer:       os.Stdout,
	JSONTimeMode: iqlog.JSONTimeUTC,
})

log.InfoEvent().
	Str("request_id", "req-7f3a").
	Int("status", 200).
	Duration("elapsed", 18*time.Millisecond).
	Msg("request complete")
```

```json
{"time":"2026-08-29T14:03:12.481947Z","level":"INFO","request_id":"req-7f3a","status":200,"elapsed":"18ms","message":"request complete"}
```

Omit the timestamp when another system adds them (this is the default):

```go
log := iqlog.MustNew(iqlog.Config{
	Format: iqlog.FormatJSON,
	Writer: os.Stdout,
})
```

For a custom JSON timestamp layout, opt into `JSONTimeCustom` explicitly:

```go
log := iqlog.MustNew(iqlog.Config{
	Format:          iqlog.FormatJSON,
	Writer:          os.Stdout,
	JSONTimeMode:    iqlog.JSONTimeCustom,
	TimestampLayout: time.RFC3339Nano,
})
```

`JSONTimeUTC` uses the fixed-width UTC fast path.

![iqlog: the same iqlog events switch from readable console lines to structured JSON records](docs/console_to_json.gif)

<!-- VCR: CONSOLE_TO_JSON
Render brief: "Format Switch"
Source tape: docs/console_to_json.tape

Canvas and timing:
- 100 columns by 28 rows, 10 to 14 seconds, 12 fps, seamless loop.
- Present a physical-looking monochrome monitor frame with a small `FORMAT A/B`
  indicator, tape counter, and blinking red REC dot. Use green for console mode,
  cyan for JSON mode, amber for commands, and white for values.

Storyboard:
1. Open on `FORMAT A // CONSOLE`. Type `go run ./cmd/demo` and print four records:
   DBUG cache=warm cache probe
   INFO port=8080 listening
   WARN remaining=2 connection pool low
   ERRR error=timeout upstream failed
   Reveal records with slight line bloom and retain literal level names.
2. Freeze-frame on the `WARN` record. Draw thin boxes around `remaining=2` and
   `connection pool low`, then label them `FIELD` and `MESSAGE` in small OSD text.
3. Simulate pressing a deck's INPUT button. The whole image bends horizontally,
   the label changes to `FORMAT B // JSON`, and the same four semantic records
   redraw as valid single-line JSON objects. Keep key order stable: time, level,
   fields, message.
4. Sweep a scanner from left to right across one JSON line. As it passes, briefly
   annotate `LEVEL`, `TYPED VALUE`, and `MESSAGE`; emphasize that the integer `2`
   is unquoted.
5. Flash `ONE EVENT // TWO ENCODINGS` for one second. Trigger a VHS rewind with
   diagonal noise bars and land on the exact first console frame.

Export notes:
- The JSON must be syntactically valid and must remain on one visual line; widen
  the canvas instead of wrapping it.
- Produce a still at the half-switched frame where console is on the left and
  JSON is on the right. Suggested alt text: "The same iqlog events switch from
  readable console lines to structured JSON records."
-->

## Logging API

Every level is available as a `Logger` method and as a package function:

| Level | Message | Formatted | Println-style | Event |
| --- | --- | --- | --- | --- |
| Trace | `Trace` | `Tracef` | `Traceln` | `TraceEvent` |
| Debug | `Debug` | `Debugf` | `Debugln` | `DebugEvent` |
| Info | `Info` | `Infof` | `Infoln` | `InfoEvent` |
| Warn | `Warn` | `Warnf` | `Warnln` | `WarnEvent` |
| Error | `Error` | `Errorf` | `Errorln` | `ErrorEvent` |
| Panic | `Panic` | `Panicf` | `Panicln` | `PanicEvent` |
| Fatal | `Fatal` | `Fatalf` | `Fatalln` | `FatalEvent` |

Dynamic-level calls use `Log`, `Logf`, and `Logln`:

```go
level, err := iqlog.ParseLevel(os.Getenv("LOG_LEVEL"))
if err != nil {
	level = iqlog.LevelInfo
}

log := iqlog.MustNew(iqlog.Config{Level: level})
log.Logf(iqlog.LevelInfo, "minimum level is %s", level)
```

`Print`, `Printf`, and `Println` log at info level. `ParseLevel` accepts `trace`,
`debug`, `info`, `warn`, `warning`, `error`, `panic`, and `fatal` without regard
to case. `Level` implements text marshaling and unmarshaling.

### Expensive Values

Check `Enabled` before performing work that is expensive regardless of whether
the eventual event is discarded:

```go
if log.Enabled(iqlog.LevelDebug) {
	log.DebugEvent().
		RawJSON("snapshot", buildDiagnosticSnapshot()).
		Msg("scheduler state")
}
```

Level-specific event constructors return `nil` when disabled. Event methods are
nil-safe, so an ordinary typed chain can be written directly; the explicit guard
is for avoiding argument computation. `Enabled` consults only the fast level
gate, not the config snapshot; any divergence from the event gate during
reconfiguration is transient.

### Panic And Fatal

`Panic`, `Panicf`, and `PanicEvent` write, flush accepted records, and then
panic. `Fatal`, `Fatalf`, and `FatalEvent` flush accepted records and invoke
`Config.ExitFunc(1)`, which is `os.Exit` by default. A fatal event consumed with
`Discard` also flushes accepted records before exiting; the discarded record
itself is still not written. Panic and fatal retain their termination behavior
even when their record is filtered by the configured level.

Flushing before a panic or exit can block while the asynchronous queue drains.
Under `OverflowBlock` against a stalled destination, that wait is not bounded by
a timeout. For the outputs in [`Destinations`](#several-destinations), it ends
after 5 seconds at the latest.

Inject an exit function in tests rather than terminating the test process:

```go
log := iqlog.MustNew(iqlog.Config{
	Writer: io.Discard,
	ExitFunc: func(code int) {
		exitCode = code
	},
})
```

## Structured Events

An event is a single-use builder. Add fields and finish it with `Msg`, `Msgs`, or
`Msgf`:

```go
log.ErrorEvent().
	Err(err).
	Str("operation", "charge").
	Int64("account_id", accountID).
	Float64("amount", 49.95).
	Msg("payment failed")
```

Available field methods:

| Method | Encoded value |
| --- | --- |
| `Str`, `Stringer` | String |
| `Int`, `Int64` | Signed decimal integer |
| `Uint`, `Uint64` | Unsigned decimal integer |
| `Float32`, `Float64` | JSON number; non-finite values become JSON strings |
| `Bool` | Boolean |
| `Err` | Error text under the `error` key |
| `Time` | RFC 3339 timestamp with nanoseconds when needed |
| `Duration` | Go duration string such as `250ms` |
| `Bytes` | Base64-encoded bytes |
| `RawJSON` | Pre-encoded JSON value |
| `Any` | Common concrete fast paths, then generic encoding |

Prefer typed methods to `Any` in hot paths. `Any` handles primitive and common
types directly, but uncommon values can use `encoding/json`, reflection, or
formatting and may allocate.

`RawJSON` validates its input. Invalid input is emitted as `null`, and the event
reports the problem through `BuildError` before it is consumed:

```go
event := log.InfoEvent().RawJSON("payload", payload)
if err := event.BuildError(); err != nil {
	event.Discard()
	return err
}
event.Msg("payload accepted")
```

`Discard` consumes an unfinished non-terminal event without writing it.
Finishing or discarding an event recycles it, so do not use the handle
afterwards: a call made through a consumed handle is ignored only until the
storage is reused by a new event, after which it acts on that event instead.
Keep one handle per record and consume it exactly once. Events must not be
shared between goroutines.

### Field Names

The reserved event keys `time`, `level`, `message`, `func`, and `file` are
automatically prefixed with `field_` when supplied as user fields. This preserves
the record envelope: a user field can never overwrite it.

The prefixing is not injective. A record that carries both `time` and an
explicit `field_time` emits the key `field_time` twice, and a JSON parser keeps
only one of the two values. For example, `Str("level", ...)` and
`Str("field_level", ...)` both emit `field_level`. Closing that would mean
prefixing every name that
already begins with `field_`, which costs about 3% of a three-field record and
renames keys that are not reserved at all. Duplicate keys are reachable without
the escape anyway -- nothing stops `Str("x", 1).Str("x", 2)` -- so if you log
reserved names, avoid `field_`-prefixed ones alongside them.

Field names are always safe to pass untrusted input. Keys are scanned on the
way out and escaped whenever they contain a quote, a backslash, a control
character, or a non-ASCII byte, so a hostile key cannot break out of the JSON
string and forge fields. The scan is a single allocation-free pass, and the
plain append path is still used for the identifier-style keys that dominate
real workloads.

`EscapeFieldNames` forces escaping for every key, skipping that scan. It is not
needed for correctness:

```go
log := iqlog.MustNew(iqlog.Config{
	Format:           iqlog.FormatJSON,
	Writer:           os.Stdout,
	EscapeFieldNames: true,
})
```

Field *values* and messages are always escaped, and bytes that are not valid
UTF-8 are replaced with U+FFFD so records stay parseable by strict JSON readers.

## Persistent Fields

`WithFields`, `WithError`, and `WithContext` return logger copies. The copies
share the original writer lifecycle and start from its configuration snapshot.
Replacing the writer through any of them moves them all; any other setting you
change later, such as the level, applies only to the logger you change it on.

```go
serviceLog := log.WithFields(map[string]any{
	"service": "billing",
	"region":  "eu-west-1",
})

serviceLog.Info("worker started")
serviceLog.WithError(err).Error("job failed")
```

Fields from maps are emitted deterministically. A later `WithFields` call
replaces an existing persistent field with the same key.

## Context Fields

Configure one extractor to map application-specific context values into fields:

```go
type contextKey string

const requestIDKey contextKey = "request-id"

log := iqlog.MustNew(iqlog.Config{
	Format: iqlog.FormatJSON,
	Writer: os.Stdout,
	ContextExtractor: func(ctx context.Context) map[string]any {
		fields := make(map[string]any, 1)
		if requestID, ok := ctx.Value(requestIDKey).(string); ok {
			fields["request_id"] = requestID
		}
		return fields
	},
})

ctx := context.WithValue(context.Background(), requestIDKey, "req-7f3a")
log.LogContext(ctx, iqlog.LevelInfo, "request accepted")
```

Use `LogContextf` for formatting, or carry a context on a logger copy:

```go
requestLog := log.WithContext(ctx)
requestLog.InfoEvent().Int("status", 201).Msg("response sent")
```

The extractor runs once for each enabled context-aware record. Explicit context
passed to `LogContext` takes precedence over context stored with `WithContext`.
Context extraction is optional work, so it is not performed unless configured.

![iqlog: two interleaved requests retain distinct request IDs in context-enriched iqlog records](docs/context_trace.gif)

<!-- VCR: CONTEXT_TRACE
Render brief: "Request Signal Trace"
Source tape: docs/context_trace.tape

Canvas and timing:
- 108 columns by 30 rows, approximately 16 seconds, 15 fps.
- Use a midnight-blue CRT background, pale blue source text, green request IDs,
  amber status codes, and red only for the simulated failure. Add sparse static
  and a soft phosphor persistence trail when lines move.

Storyboard:
1. Show a compact HTTP handler on the left and an empty log monitor on the right.
   The handler should visibly call `log.LogContext(ctx, iqlog.LevelInfo, ...)` and
   later `log.WithContext(ctx).InfoEvent().Int("status", 200)...`.
2. A simulated request enters at the top as a packet-shaped ASCII box labeled
   `GET /orders/42` and `x-request-id: req-7f3a`. Animate the packet descending
   through three nodes: `middleware`, `handler`, and `writer`.
3. At `middleware`, the request ID separates into a glowing green token and moves
   into a small box labeled `context.Context`. Show the `ContextExtractor` reading
   the token exactly once; represent this with a single sweep, not a loop.
4. As the packet reaches `handler`, print two JSON records on the right. Both must
   carry `"request_id":"req-7f3a"`; the second also carries numeric `"status":200`.
   Connect the same request ID in both records with a vertical green trace.
5. Introduce a second packet `req-b912` below it and interleave one record from
   each request. Then isolate each trace with separate thin outlines to show that
   context correlation survives interleaving.
6. Briefly change the first request's final event to an error record with
   `"error":"upstream timeout"`. Pulse `ERROR` twice in red, but leave its
   request ID green and readable.
7. Display `CONTEXT IN // CORRELATED FIELDS OUT`, then simulate tracking loss.
   Packets rise in reverse order and return to the initial empty monitor.

Accuracy constraints:
- Never imply that iqlog creates request IDs or tracing spans; the animation must
  show the application/middleware placing a value in context and the configured
  extractor mapping it to a field.
- Suggested alt text: "Two interleaved requests retain distinct request IDs in
  context-enriched iqlog records."
-->

## Caller Information

Set `CallerDepth` to include function and file information. `CallerDepth = N`
reports the N-th frame at or above the library boundary; `N=1` is the direct
caller of the logging entry point. If fewer than N frames exist, no caller is
emitted. The bounded scan examines at most 32 frames, so a caller deeper than
that window is also reported as absent. A log call that is itself the operand
of a `go` statement, or of a `defer` that a panic runs, has no calling
function, so its record names none. Caller lookup is disabled by default
because it has a cost.

```go
log := iqlog.MustNew(iqlog.Config{
	Format:      iqlog.FormatJSON,
	Writer:      os.Stdout,
	CallerDepth: 1,
})
```

JSON records receive `func` and `file` keys. Console records show caller data in
brackets:

```text
[2026-10-02T16:20:58.501382] ERRR [pkg/client.(*Client).runQoSTest client.go:3172] QoS test failed
```

`CallerPathMode` selects how much of the caller's import path is shown. The
file is always the base name and line.

| Mode | Console caller |
| --- | --- |
| `CallerPathLong` | `[github.com/org/repo/pkg/client.(*Client).runQoSTest client.go:3172]` |
| `CallerPathRelative` (default) | `[pkg/client.(*Client).runQoSTest client.go:3172]` |
| `CallerPathShort` | `[client.(*Client).runQoSTest client.go:3172]` |
| `CallerPathFile` | `[client.go:3172]` |

`CallerPathRelative` cuts host, owner, and repository off a package on
`github.com`, `bitbucket.org`, or `gitlab.com`, so
`bitbucket.org/org/tool/v2/sub.F` reads `v2/sub.F`, and a function in the
repository's root package keeps its package name, `repo.Run`. A GitLab project
in a subgroup keeps its own name too: `gitlab.com/group/team/tool/sub.F` reads
`tool/sub.F`. A module hosted elsewhere, such as `go.uber.org/zap`, loses its
module path as recorded in the binary's build information. Standard-library
functions are left unchanged.
`CallerPathShort` keeps only the package's own name, whatever the host or
module. `CallerPathFile` drops the function entirely, and JSON records omit the
`func` key. Explicit callers passed to `EventAt` are reported as given, except
that `CallerPathFile` shows only their file, or nothing when the file is empty.

For adapters that already know the original call site, `EventAt`
accepts explicit function and file strings:

```go
log.EventAt(iqlog.LevelWarn, "worker.run", "worker.go:84").
	Str("queue", "email").
	Msg("retrying job")
```

`EventAt` requires a non-empty function to emit caller output. A file without
a function is ignored, and passing an empty function and file suppresses caller
output for that event.

iqlog never reports frames from its own package family, including the legacy
`bitbucket.org/iqhive/iqlog/v3` wrapper. Applications that still import that
shim therefore attribute records to application code rather than the adapter.

The same setting governs records that arrive through the [`log/slog`
handler](#logslog). A record's own program counter is used when present;
records without one, including records from the `log` bridge and hand-built
records, fall back to a live-stack scan. Caller work is performed only when
`CallerDepth` is set. On the nonzero-PC slog path, the record's call site is
reported directly, so `CallerDepth` values above 1 do not select a later frame.

## Color And Timestamps

Console colors are detected automatically for terminal writers. Control the
behavior explicitly with `Color` or `DisableColor`:

```go
log := iqlog.MustNew(iqlog.Config{
	Writer:       os.Stdout,
	Color:        true,
	DisableColor: false,
})
```

`DisableColor` wins when both fields are true. Redirected output is not colored
unless `Color` is forced. That is for the logger's own output: a writer in
[`Destinations`](#several-destinations) is coloured only if it is a terminal.

Console timestamps are opt-in through `IncludeTime`. `TimestampLayout` accepts a
normal Go time layout or one of these convenience names:

| Name | Precision |
| --- | --- |
| `seconds` | Seconds |
| `milliseconds` | Milliseconds |
| `microseconds` | Microseconds |
| `nanoseconds` | Nanoseconds |

```go
log := iqlog.MustNew(iqlog.Config{
	Writer:          os.Stdout,
	IncludeTime:     true,
	TimestampLayout: "milliseconds",
})
```

`Config.Now` can inject a clock for deterministic tests.

When `Now` is left unset (or set to `time.Now` itself), the two fixed-width
timestamps (`JSONTimeUTC` and the default console layout) are stamped from a
single reading of the wall clock: on linux/amd64 that is `gettimeofday`
through the vDSO, about half the cost of `time.Now`, which also reads the
monotonic clock a timestamp never uses. Every stamp is the wall clock as the
kernel reports it at that instant, truncated to the microsecond the field
carries. Custom layouts and any other clock function are called for every
record, so a nanosecond layout keeps its digits.

## Package-Level Logger

Package functions route through `Default()`:

```go
iqlog.Info("using the package logger")
iqlog.WarnEvent().Str("component", "cache").Msg("eviction pressure")
```

Install an application logger atomically during startup:

```go
log := iqlog.MustNew(iqlog.Config{
	Format: iqlog.FormatJSON,
	Level:  iqlog.LevelInfo,
	Writer: os.Stdout,
})
iqlog.SetDefault(log)
```

`SetDefault` does not close the previous logger. If the previous logger uses a
background writer and is no longer needed, retain it and close it explicitly.
For libraries, prefer accepting a concrete logger or a small consumer-defined
interface instead of mutating the process-wide default.

## Integrations

The logger is the single point of configuration. Everything below routes other
code, or other destinations, through it without a second set of options.

### log/slog

Libraries, and the standard `log` package once `slog.SetDefault` has run, speak
`log/slog`. `SlogHandler` turns any logger into a `slog.Handler`, so all of
that output lands in the same format, writer, level gate, and lifecycle as
your own records:

```go
logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: os.Stdout})
slog.SetDefault(slog.New(logger.SlogHandler()))

slog.Info("listening", "port", 8080)
log.Printf("legacy %s", "output") // the standard log package follows slog.SetDefault
```

```json
{"level":"INFO","port":8080,"message":"listening"}
{"level":"INFO","message":"legacy output"}
```

`iqlog.SlogHandler()` returns a handler that follows `iqlog.SetDefault`, the
way every other package-level function does. `logger.SlogHandler()` binds one
logger for good. `slog.SetDefault` and `iqlog.SetDefault` are independent
globals, so installing one does not install the other.

There are no handler options. Everything comes from the logger's `Config`:

| slog | iqlog |
| --- | --- |
| `HandlerOptions.Level`, `slog.LevelVar` | `Config.Level`, changed with `SetConfig`. A `LevelVar` is not consulted. |
| `HandlerOptions.AddSource` | `Config.CallerDepth`. A record's PC is used when present; zero-PC records fall back to a live-stack scan. |
| `HandlerOptions.ReplaceAttr` | Not supported. |
| `msg` | `message` |
| `source` group | `func` and `file` |
| `time` | The record's own time, emitted only when the logger emits timestamps (`IncludeTime` for console, `JSONTimeMode` for JSON). `Config.Now` is not consulted. |
| Groups | Dotted keys such as `http.method` |
| `slog.With`, `WithAttrs` | Encoded once, copied into each record |
| `LogValuer` | Resolved, including values that resolve to a group |

Levels map by range, so custom levels land where you would expect:

| slog level | iqlog level |
| --- | --- |
| below `LevelDebug` | `LevelTrace` |
| `LevelDebug` up to `LevelInfo` | `LevelDebug` |
| `LevelInfo` up to `LevelWarn` | `LevelInfo` |
| `LevelWarn` up to `LevelError` | `LevelWarn` |
| `LevelError` and above | `LevelError` |

No slog level terminates the process. Use `Fatal` or `Panic` directly when
that is what you mean.

Groups flatten to dotted keys in both formats, and attributes attached with
`With` or `WithGroup` come first:

```go
http := slog.New(logger.SlogHandler()).WithGroup("http").With("method", "GET")
http.Info("handled", "status", 200, slog.Group("peer", "ip", "10.0.0.1"))
```

```text
INFO http.method=GET http.status=200 http.peer.ip=10.0.0.1 handled
{"level":"INFO","http.method":"GET","http.status":200,"http.peer.ip":"10.0.0.1","message":"handled"}
```

Behaviour worth knowing:

- Top-level attributes named `time`, `level`, `message`, `func`, or `file` are
  prefixed with `field_`, as for any event. Inside a group the dotted key
  cannot collide, so no prefix is added.
- Persistent fields from `WithFields`, context fields from the
  `ContextExtractor` (using the context passed to `InfoContext` and friends),
  colour, and async writers all apply.
- After `Close`, `Enabled` reports false and records are dropped silently.
- `Handle` returns the event's build error when an attribute carried invalid
  raw JSON. `slog.Logger` discards it; call `Handle` directly to see it.
- Attributes with an empty key and an empty value are dropped, as
  `slog.JSONHandler` does. An empty key with a value is emitted.
- `With` reads the values it is given, so every record shows them as they were
  then. The exception is a JSON logger that is switched to the console, or gets
  a console destination: its first console record reads them again, so do not
  change a map given to `With` before that.

The handler adds no allocations of its own for typed records that carry a
program counter. Capturing the caller from that counter adds none either,
except inside an inlined or generic function, where it allocates each time the
call site changes. Zero-PC fallback uses a live-stack scan only when caller
capture is enabled. A record made of typed attributes through the handler costs
a few times a native typed event, and most of that is slog's own record
construction and program-counter capture, which every handler pays. The
`SlogHandler` benchmarks in [`bench/`](bench/) compare it with the standard
library, zerolog, and phuslu handlers on equivalent payloads. Keep application
hot paths on `InfoEvent()` and reserve the handler for code you do not control.

### Native System Logs

Set `NativeLog` to route records to the platform-native system log instead of
an `io.Writer`: Apple's unified logging (`os_log`) on macOS and the Windows
Event Log (Application log) on Windows. Records keep their severity, so they
filter correctly in Console.app / `log stream` and Event Viewer.

```go
log := iqlog.MustNew(iqlog.Config{
	ApplicationName: "myapp", // os_log subsystem / event source name
	NativeLog:       true,
})
defer log.Close()
```

`NativeLog` takes precedence over `Writer` and `SyslogHost`, works with every
`WriterMode`, and is fully opt-in: when it is off, the default path does no
native-log work. On other platforms, and on macOS builds with
`CGO_ENABLED=0`, `New` returns an error.

Platform notes:

- **macOS:** messages are logged with the `%{public}s` privacy marker so they
  are not redacted as `<private>`. Treat them as readable by any local
  `log stream` / Console user: do not log secrets here. Browse them with
  `log stream --predicate 'subsystem == "myapp"'`.
- **Windows:** register the source once with administrator privileges so
  records render without a "description cannot be found" notice:

  ```go
  err := iqlog.InstallEventLogSource("myapp") // remove with RemoveEventLogSource
  ```

### Syslog

Set `SyslogHost` to send records over UDP syslog; a bare host gets port 514.
`ApplicationName` becomes the syslog tag, with control characters and the
RFC 3164-unsafe bytes (space, `[`, `]`, `:`, `<`, `>`) replaced by `_`.

UDP syslog is unauthenticated plaintext: records cross the network in clear
text and are spoofable. There is no TLS option.

For syslog over TCP, for more than one server, or on Windows, use
[`Destinations`](#several-destinations).

```go
log := iqlog.MustNew(iqlog.Config{
	ApplicationName: "myapp",
	SyslogHost:      "logs.internal",
})
```

The connection keeps the tag it was dialled with. After `SetApplicationName`,
call `SetConfig(log.Config())` to dial again under the new name. `SetSyslogHost`
does so too, but like `SetWriter` it leaves the logger in `WriterSync` mode.

The connection is dialled by the logger, so it is closed when the writer is
replaced or the logger is closed. `NativeLog` takes precedence over
`SyslogHost` when both are set. On Windows, `SyslogHost` falls back to
standard error.

### Several Destinations

`Destinations` sends records to more outputs, next to the one that `Writer`,
`SyslogHost`, or `NativeLog` selects. Each is a writer or a syslog server, and
has its own format and level:

```go
log := iqlog.MustNew(iqlog.Config{
	ApplicationName: "myapp",
	Writer:          os.Stdout,
	IncludeTime:     true,
	JSONTimeMode:    iqlog.JSONTimeUTC,
	Destinations: []iqlog.Destination{
		{Writer: file, Format: iqlog.FormatJSON, Level: iqlog.LevelDebug},
		{Address: "tcp://logs.internal:601", Level: iqlog.LevelWarn},
	},
})
defer file.Close() // The application owns the file.
defer log.Close()  // The logger owns the connection to the server.

log.Debug("cache is cold")
log.WarnEvent().Int("free_mb", 512).Msg("disk almost full")
```

Standard output shows the warning, the file gets both records, and the server
gets the warning as a syslog line:

```text
[2027-01-31T09:30:00.123456] WARN free_mb=512 disk almost full
```

```json
{"time":"2027-01-30T20:30:00.123401Z","level":"DEBUG","message":"cache is cold"}
{"time":"2027-01-30T20:30:00.123456Z","level":"WARN","free_mb":512,"message":"disk almost full"}
```

```text
<28>2027-01-31T09:30:00.123+13:00 web-1 myapp[42]: WARN free_mb=512 disk almost full
```

| Field of `Destination` | Purpose | Zero-value behaviour |
| --- | --- | --- |
| `Writer` | Any `io.Writer` | Set this or `Address` |
| `Address` | Syslog server: `tcp://host:port` or `udp://host:port` | Set this or `Writer` |
| `Format` | Console or JSON encoding | `FormatConsole`, also when the logger writes JSON |
| `Level` | Minimum level, which can be below the logger's | The logger's level |
| `BufferSize` | Number of queued records | `1000` for a writer, `10000` for a server |
| `OverflowPolicy` | What a writer's full queue does: block or drop | `OverflowBlock`, for about a second at most |
| `Hostname`, `Program`, `Facility` | Header of the lines for a server | The system's name, `ApplicationName`, daemon |

What a record contains is set once in `Config` for all outputs: `IncludeTime`
and `TimestampLayout` for console records, `JSONTimeMode` for JSON, and
`CallerDepth` for both. The time and the caller are looked up once per record,
and the record is encoded once per format.

Each destination has its own queue and goroutine, so one that is slow, fails, or
hangs does not affect the others until its queue is full. What happens then
depends on the kind:

- **Writers:** a log call waits for room, for about a second at most, however
  many queues are full. A destination that has no room by then counts as stuck.
  Until half of its queue is free again, log calls no longer wait for it, and
  records that do not fit are dropped and counted. Under `OverflowDrop`, only
  `Fatal` and `Panic` records wait.
- **Syslog servers:** a log call never waits. Lines that do not fit are dropped
  and counted. The queue of a server takes 16 MiB of memory at most.

A server gets one line per record, without colour, and without a console
timestamp, because the record's time is in the header. Line breaks in a record
are escaped. A line longer than 64 KiB, or 8 KiB over UDP, is cut and ends in
`[cut]`.

The logger tries every 5 seconds to connect to a server that is away. On Linux,
a line sent over TCP stays in the queue until the server's system has confirmed
it, and is sent again after a lost connection, so it can arrive twice. Lines
that the server had received but not read when it stopped are lost, because
syslog has no answer for them. Other systems only know that they have sent a
line. Problems with a server are written to the logger's own output as warnings,
at most once a minute.

`Flush` waits up to 5 seconds for the writers, and not for servers. `Close` and
`Fatal` wait up to 5 seconds for all destinations together. `Panic` does not wait
for a server, because the program may recover. Errors from `Flush` and `Close`
say which destination they are about, such as `Destinations[1]` for the second
one, and `DestinationStats` has the counts:

```go
for i, d := range log.DestinationStats() {
	fmt.Println(i, d.Address, d.Connected, d.Waiting, d.Sent, d.Dropped)
}
```

`SetConfig` replaces the destinations. Those with the same settings keep their
queue and connection, and it waits up to 5 seconds for what the others have
queued. A writer that is used twice, by two destinations or by a destination and
the logger itself, has to be safe for concurrent use, as an `*os.File` is. So
does one that `SetConfig` moves from one of these uses to the other.

As with `SyslogHost`, what goes to a server is unauthenticated plaintext. Use it
in a trusted network only.

## Writer Modes

The writer mode is for the logger's own output, because the outputs in
[`Destinations`](#several-destinations) always have a queue. The default
`WriterSync` mode formats and writes on the calling goroutine. It is the simplest
choice and preserves immediate writer errors.

For slower destinations, queue complete records with `WriterAsync`:

```go
log := iqlog.MustNew(iqlog.Config{
	Format:         iqlog.FormatJSON,
	Writer:         os.Stdout,
	WriterMode:     iqlog.WriterAsync,
	BufferSize:     4096,
	OverflowPolicy: iqlog.OverflowBlock,
})
defer log.Close()
```

`BufferSize` is a record count. It defaults to 1000 when zero and can be at most
16,777,216.

### Overflow Policies

| Policy | Full-queue behavior | Tradeoff |
| --- | --- | --- |
| `OverflowBlock` | Wait for queue capacity | No intentional loss; caller latency can increase |
| `OverflowDrop` | Reject the new record | Bounded caller latency; records can be lost |
| `OverflowSync` | Drain accepted records, then write directly | Avoids loss while temporarily moving I/O to the caller |

`OverflowDrop` never drops a `Fatal` or `Panic` record. Such a terminal record
drains already-accepted records and then writes directly, preserving order, and
is not counted by `Dropped()`. Ordinary records follow the table. That fallback
write waits on the destination like a synchronous write, so against a stalled
destination the wait is not bounded by a timeout.

With `OverflowDrop`, inspect the cumulative rejected-record count:

```go
if dropped := log.Dropped(); dropped != 0 {
	fmt.Fprintf(os.Stderr, "iqlog dropped %d records\n", dropped)
}
```

`WriterRing` is a compatibility mode backed by the same channel queue as
`WriterAsync`. Its default overflow behavior is `OverflowSync`; it is not a
distinct lock-free ring implementation.

By default, synchronous writes are serialized so an ordinary `io.Writer` does
not receive concurrent calls. Set `ConcurrentWriter` only when the destination
explicitly supports concurrent writes.

![iqlog: a three-slot asynchronous log queue demonstrates block, drop, and synchronous fallback overflow policies](docs/async_queue.gif)

<!-- VCR: ASYNC_QUEUE
Render brief: "Buffer Under Pressure"
Source tape: docs/async_queue.tape

Canvas and timing:
- 112 columns by 32 rows, 18 seconds, 15 fps. Dark charcoal CRT, ivory labels,
  green accepted records, amber waiting records, red dropped records, cyan for
  the writer head. Include a top-right mode label and bottom tape counter.

Layout:
- Left: producers `G1`, `G2`, and `G3`, each emitting numbered record capsules.
- Center: a three-slot horizontal queue labeled `BUFFER SIZE = 3`.
- Right: a deliberately slow writer represented by a tape head consuming one
  capsule at a time. Below it, counters for `ACCEPTED`, `WRITTEN`, and `DROPPED`.

Storyboard:
1. Start in `WRITER ASYNC // OVERFLOW BLOCK`. Three producers push records into
   the queue. The writer consumes more slowly until all slots fill. Producers
   stop at the queue boundary with amber `WAIT` tags; no records disappear.
2. Hit a noisy pause frame. Change only the policy label to `OVERFLOW DROP` and
   reset counters. Repeat the same burst. New records that meet a full queue
   break into red static at the boundary while `DROPPED` increments exactly once
   per rejected record. Existing queued records continue toward the writer.
3. Pause again and switch to `OVERFLOW SYNC`. Repeat the burst. When full, draw a
   cyan bypass track from the producer to the writer, but first animate the queue
   draining so record order remains visually intact. Label the bypass `CALLER
   WRITES AFTER ACCEPTED RECORDS`.
4. End each policy segment with a short `Flush()` command. A vertical sync pulse
   travels from the queue tail to the writer; only after the final accepted
   record is consumed should the prompt return.
5. Finish on a three-column comparison card: `BLOCK = WAIT`, `DROP = COUNT LOSS`,
   `SYNC = CALLER I/O`. Rewind the capsules and counters to the initial state.

Accuracy constraints:
- Do not depict `WriterRing` as lock-free or as a circular overwrite buffer.
- `OverflowSync` must not visually overtake already accepted queued records.
- Suggested alt text: "A three-slot asynchronous log queue demonstrates block,
  drop, and synchronous fallback overflow policies."
-->

## Flush, Errors, And Shutdown

`Flush` waits until all accepted queued records have been processed. For the
writers in [`Destinations`](#several-destinations) it waits up to 5 seconds, and
for syslog servers not at all. It returns writer and overflow errors accumulated
since the previous flush:

```go
if err := log.Flush(); err != nil {
	fmt.Fprintf(os.Stderr, "flush logs: %v\n", err)
}
```

`LastWriteError` is a sticky diagnostic containing the most recent output error.
Unlike `Flush`, reading it does not clear it. Asynchronous background errors are
reported through both mechanisms. Under `OverflowDrop`, a rejected record
surfaces as `ErrWriteDropped` through `Flush` and `LastWriteError`, in addition
to the `Dropped()` counter.

`Close` drains background workers and is idempotent. It does not close the
caller-owned underlying writer. After close, `Enabled` returns false and
operations such as `Flush` or `SetConfig` return `ErrClosed`.

```go
log, err := iqlog.New(iqlog.Config{
	Writer:     file,
	WriterMode: iqlog.WriterAsync,
})
if err != nil {
	return err
}
defer file.Close() // The application owns the file.
defer log.Close()  // The logger owns its worker.
```

Close the logger before its underlying destination. When shutdown error handling
matters, call both explicitly instead of relying only on deferred calls.

## Record Safety

Logged values routinely carry untrusted input, so the encoders defend the record
envelope by default. No configuration is required.

- **Cyclic values.** If formatting an argument would follow a map or slice
  back into itself, iqlog substitutes `!ERROR:<type> contains itself` for
  that argument. This includes formatted messages such as `Infof` and `Msgf`.
- **JSON.** Field names, field values, and messages are escaped. Bytes that are
  not valid UTF-8 become U+FFFD, matching `encoding/json`, so strict parsers
  accept every record. `RawJSON` validates its argument and substitutes `null`
  on failure, reporting the problem through `BuildError`.
- **Console.** Control characters in the caller-supplied part of a line are
  escaped: CR and LF (which would otherwise forge additional log lines) become
  `\n` and `\r`, and ESC, backspace, DEL, and the rest of the C0 range become
  `\xNN` so a logged value cannot drive the reader's terminal. The C1 range
  U+0080-U+009F becomes `\u00NN` for the same reason -- U+009B is CSI, which a
  terminal honoring C1 treats exactly like `ESC [`. Tab is left alone, and so
  is ordinary multi-byte text. The record envelope this package generates is
  exempt, which is what keeps its own ANSI color sequences intact.
- **System logs.** NUL bytes are escaped before a record reaches `os_log` or the
  Windows Event Log, where they would otherwise truncate or reject it. Control
  characters and the RFC 3164-unsafe bytes (space, `[`, `]`, `:`, `<`, `>`) in
  `ApplicationName` are replaced with `_` before it is used as the syslog
  tag, which is written into the record header ahead of the message. The same
  goes for the `Hostname` and `Program` of a [destination](#several-destinations).
- **One record, one line.** `RawJSON` compacts its argument, because valid JSON
  may carry newlines between tokens that would split the record for a
  newline-delimited reader. A raw newline inside a JSON string is not valid
  JSON, so compaction is lossless. It also rejects arguments that are not
  valid UTF-8 -- `encoding/json` does not check that, but JSON text has to be
  UTF-8 -- substituting `null` and reporting the reason through `BuildError`.
  When a custom `MarshalJSON` returns ill-formed UTF-8, `Any` replaces each
  such byte with U+FFFD, for the same reason.
- **The envelope too.** Text that reaches the envelope from configuration or
  from an explicit caller is escaped where it is written: a custom
  `TimestampLayout`, and the function and file passed to `EventAt`. The
  whole-line console scan exempts the envelope so this package's own ANSI
  colour sequences survive, which is why those two inputs are handled
  separately.

These checks are not free. Measured on a three-field JSON record, scanning field
names costs about 5 ns (roughly 4%). The console control-byte scan is word-at-a-
time rather than the two `bytes.IndexByte` passes that a CR/LF-only check could
use, which is immaterial for typical records but does show up on very long
console lines. JSON is the production path and is unaffected by the console
scan.

## Writer Serialization

A writer that is not declared `ConcurrentWriter` is serialized on a mutex held
by the logger rather than by its current configuration, so replacing the writer,
switching between sync and async modes, or reconfiguring under load cannot let a
retiring writer and its replacement write to the same destination at once.
Logger copies from `WithFields`, `WithError`, and `WithContext` share that lock
with the original. Separate `Logger` values do not: two loggers pointed at one
destination serialize only if that destination does it itself.

A record that is waiting for the lock when the writer is replaced goes to the new
writer, and one that is waiting when the logger is closed is dropped.
`SetWriter`, `SetConfig`, and `Close` do not wait for a synchronous write that
has already started, so it can still be finishing on the old destination when
they return. Closing a regular file at that point is safe, because `os.File`
completes the write first; a destination of your own has to do the same. A
retired queue is drained before the call returns. While it drains, a record
logged through the new writer can be written ahead of the queued ones.

A destination that panics does not take the logger with it. A synchronous
write releases the shared lock on its way out, so the panic reaches the call
site that chose to log and later records still go through. A background write
has no call site to propagate to, so the async writer reports the panic as a
write error through `LastWriteError` and keeps running rather than taking the
host process down. The goroutines behind [`Destinations`](#several-destinations)
do the same. Synchronous writes, including the terminal-record fallback,
propagate the panic to the caller.

## Writer Ownership

The logger closes only the writers it opened itself. A syslog connection dialled
from `SyslogHost` is closed when it is replaced or when the logger is closed,
and an async or ring writer is drained and stopped. So are the queues and
connections of [`Destinations`](#several-destinations). A writer supplied
through `Config.Writer`, `Destination.Writer`, or `SetWriter` belongs to the
caller and is never closed, so handing the logger `os.Stderr` or a shared file
stays safe. The same holds for a queue or connection taken from another logger
with `GetWriter` or `Config().Writer`: only the logger that opened it closes it.
While such a queue is open, that logger also reports the write errors and
dropped records of the others that use it.

## Performance Guidance

For predictable hot-path performance:

1. Prefer `Str`, `Int`, `Bool`, and the other typed field methods over `Any`.
2. Leave caller lookup, context extraction, custom timestamps, and color
   disabled unless their information is needed.
3. Guard expensive field construction with `Enabled`.
4. Use async output only when moving destination latency off the caller is worth
   the queue and lifecycle complexity.
5. Give [destinations](#several-destinations) the logger's own format where you
   can, because a second format encodes each record again.
6. Route only code you do not control through the [`log/slog`
   handler](#logslog). Application hot paths belong on typed events.
7. Benchmark with the same payload, features, writer semantics, and CPU count as
   the alternatives being compared.

The repository includes allocation regression coverage in
`TestHotPathsDoNotAllocate` and `TestSlogHandlerHandleDoesNotAllocate`, and
comparative benchmarks against `log/slog`, `zerolog`, and `phuslu/log` in
[`bench/`](bench/), for both native events and the `slog.Handler` path. Benchmark numbers depend on
hardware, Go version, payload, and writer configuration, so run them in your own
target environment rather than treating checked-in output as a universal claim.

```bash
cd bench
go test -run '^$' -bench . -benchmem -count=5
```

For statistically meaningful comparisons, fix the CPU count for both runs and
compare saved outputs with `benchstat`.

## Benchmarks

The comparative suite in [`bench/`](bench/) logs the same fields and the same
message through iqlog, `rs/zerolog`, `phuslu/log`, and the standard library,
with `io.Discard` as the destination. iqlog writes a timestamp or a source only
where the row says so. A dagger (†) marks a library that writes a timestamp in a
row that does not ask for one, so compare that cell with iqlog's timestamp row
as well. The numbers were measured on 2026-12-25, on the tree of the commit that
updated this table, with Go 1.27.5 on an AMD EPYC 9474F (`-cpu 1`). Each is the
median, in ns/op, of 40 passes over the suite. Every cell is allocation-free
unless it says otherwise.

| Benchmark | iqlog | zerolog | phuslu/log | log/slog |
|---|---|---|---|---|
| Disabled record | 1.2 | 4.3 | 2.2 | 8.0 |
| Typed event, three fields | 159 | 182 | 190† | 1434† (2 allocs) |
| Typed event with UTC timestamp | 197 | 523 | 196 | n/a |
| Formatted message, three fields | 209 | 388 (1 alloc) | 329† | 1752† (3 allocs) |
| Three fields plus a struct through `Any` | 302 | 900 (3 allocs) | 602† | 2117† (2 allocs) |
| slog handler, disabled | 22 | 22 | 22 | 24 |
| slog handler, three attributes | 582 | 728† | 597† | 1427† (2 allocs) |
| slog handler with timestamp | 585 | 990 | 718 | n/a |
| slog handler, groups | 467 | 818† | 466† | 896† |
| slog handler with source | 622 | n/a | 819† | 2896† (8 allocs) |
| slog handler, console format | 593 | n/a | n/a | 1376† |

Parallel benchmarks (`RunParallel`, `-cpu 8`):

| Benchmark | iqlog | zerolog | phuslu/log | log/slog |
|---|---|---|---|---|
| Typed event, three fields | 26 | 42 | 32† | n/a |
| slog handler, three attributes | 86 | 114† | 98† | 306† (2 allocs) |

Four rows are too close to call: the typed event with a UTC timestamp, the slog
handler with three attributes and the one with groups, where iqlog and
phuslu/log are within 3% of each other, and the disabled slog handler, where
slog's own record construction sets a floor of about 22 ns for every library.
The host was shared with other jobs during these runs (load average about 60 on
48 cores), which makes every row slower than it is on an idle machine, so
compare the columns rather than the absolute numbers.

A second output for the same typed event, next to the logger's own JSON, was
measured on 2027-01-01 in 80 passes:

| Second output | ns/op |
|---|---|
| None | 159 |
| JSON writer in `Destinations` | 323 |
| Console writer in `Destinations` | 524 |
| Console writer of a second, asynchronous logger | 461 |
| JSON to a syslog server over TCP | 467 |
| Console writer in `Destinations`, with the caller | 4520 (2 allocs) |
| Console writer of a second logger, with the caller | 9891 (4 allocs) |

These benchmarks run on one CPU, so the work of the goroutine behind a writer is
part of the number. The row for the server is the log call alone, without the
sending.

The medians are checked in as [`bench/results.txt`](bench/results.txt). Numbers
depend on hardware, Go version, payload, and writer configuration, so measure in
your own environment before relying on them:

```bash
cd bench
for pass in $(seq 40); do
	go test -run '^$' -bench . -benchmem -benchtime 100ms -count 1 -cpu 1 .
done
```

## Migration And Compatibility

New code should use `New(Config)`, `InfoEvent`, `Warn`, and `LogContext`. Common
historical helpers remain as adapters:

| Historical API | Preferred API |
| --- | --- |
| `NewIQLogger(false)` | `New(Config{IncludeTime: true})` |
| `NewIQLogger(true)` | `New(Config{Format: FormatJSON, JSONTimeMode: JSONTimeUTC})` |
| `NewGlobalIQLogger()` | `New(Config{IncludeTime: true, CallerDepth: 1})` |
| `InfoWith()` | `InfoEvent()` |
| `Warning(...)` | `Warn(...)` |
| `SetWriter(w)` | Construct with `Writer: w` or use `SetConfig` |
| `Log(ctx, level, msg)` | `LogContext(ctx, level, msg)` |

The historical context-first `Log(ctx, level, ...)` signature cannot coexist
with `Log(level, ...)` because Go has no function overloading. See
[`MIGRATION.md`](MIGRATION.md) for the rest of the mapping, including how
`log/slog` calls translate to typed events.

`SetNewLine` is retained as a compatibility no-op. Every record is complete, and
JSON output is always newline-delimited.

## Development

Required validation for changes:

```bash
go test ./...
go vet ./...
go test -race -count=1 ./...
```

Changes affecting event creation, encoding, timestamps, caller capture, writer
submission, or pooling should also run the benchmark suite:

```bash
cd bench
go test -bench . -benchmem -count=5
```

## Licence and trademarks

The first-party software in this repository is licensed under the
[Apache License, Version 2.0](LICENSE). Third-party components and any
files with separate licence notices remain subject to their respective
terms.

The Apache licence does not grant general permission to use IQ Hive
trademarks. See [Trademarks](TRADEMARKS.md).

See [Contributing](CONTRIBUTING.md) for contribution terms and guidance.
