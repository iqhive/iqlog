// go test -run '^$' -bench . -benchmem -count=5 .
package benchmarks

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	legacy "bitbucket.org/iqhive/iqlog/v3"
	"github.com/iqhive/iqlog"
	phuslog "github.com/phuslu/log"
	"github.com/rs/zerolog"
)

const msg = "The quick brown fox jumps over the lazy dog"
const msgf = "The race was %d minutes and %d seconds long"

var obj = struct {
	Rate string
	Low  int
	High float32
}{"15", 16, 123.2}

func BenchmarkSlogDisabled(b *testing.B) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	for i := 0; i < b.N; i++ {
		logger.Debug(msg, "rate", "15", "low", 16, "high", 123.2)
	}
}

func BenchmarkIQLogDisabled(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Level: iqlog.LevelInfo, Writer: io.Discard})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if event := logger.DebugEvent(); event != nil {
			event.Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
		}
	}
}

func BenchmarkZerologDisabled(b *testing.B) {
	logger := zerolog.New(io.Discard).Level(zerolog.InfoLevel)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if event := logger.Debug(); event != nil {
			event.Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
		}
	}
}

func BenchmarkPhusluDisabled(b *testing.B) {
	logger := phuslog.Logger{Level: phuslog.InfoLevel, Writer: phuslog.IOWriter{Writer: io.Discard}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if event := logger.Debug(); event != nil {
			event.Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
		}
	}
}

func BenchmarkSlogSimple(b *testing.B) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	for i := 0; i < b.N; i++ {
		logger.Info(msg, "rate", "15", "low", 16, "high", 123.2)
	}
}

func BenchmarkIQLogSimple(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, JSONTimeMode: iqlog.JSONTimeDisabled})
	for i := 0; i < b.N; i++ {
		logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
	}
}

func BenchmarkZerologSimple(b *testing.B) {
	logger := zerolog.New(io.Discard)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
	}
}

// phuslu/log writes a timestamp with every record: an empty TimeField selects
// the default name. Its rows compare with the WithTimestamp row of iqlog.
func BenchmarkPhusluSimple(b *testing.B) {
	logger := phuslog.Logger{Level: phuslog.InfoLevel, Writer: phuslog.IOWriter{Writer: io.Discard}, TimeField: ""}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
	}
}

func BenchmarkSlogPrintf(b *testing.B) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	for i := 0; i < b.N; i++ {
		logger.Info(fmt.Sprintf(msgf, 16, 32), "rate", "15", "low", 16, "high", 123.2)
	}
}

func BenchmarkIQLogPrintf(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, JSONTimeMode: iqlog.JSONTimeDisabled})
	for i := 0; i < b.N; i++ {
		logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msgf(msgf, 16, 32)
	}
}

func BenchmarkZerologPrintf(b *testing.B) {
	logger := zerolog.New(io.Discard)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msgf(msgf, 16, 32)
	}
}

func BenchmarkPhusluPrintf(b *testing.B) {
	logger := phuslog.Logger{Level: phuslog.InfoLevel, Writer: phuslog.IOWriter{Writer: io.Discard}, TimeField: ""}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msgf(msgf, 16, 32)
	}
}

func BenchmarkSlogAny(b *testing.B) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	for i := 0; i < b.N; i++ {
		logger.Info(msg, "rate", "15", "low", 16, "high", 123.2, "object", &obj)
	}
}

func BenchmarkIQLogAny(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, JSONTimeMode: iqlog.JSONTimeDisabled})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		// the same payload as the zerolog and phuslu Any benchmarks below
		logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Any("object", &obj).Msg(msg)
	}
}

func BenchmarkZerologAny(b *testing.B) {
	logger := zerolog.New(io.Discard)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Any("object", &obj).Msg(msg)
	}
}

func BenchmarkPhusluAny(b *testing.B) {
	logger := phuslog.Logger{Level: phuslog.InfoLevel, Writer: phuslog.IOWriter{Writer: io.Discard}, TimeField: ""}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Any("object", &obj).Msg(msg)
	}
}

func BenchmarkIQLogSimpleWithTimestamp(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, JSONTimeMode: iqlog.JSONTimeUTC})
	for i := 0; i < b.N; i++ {
		logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
	}
}

// zerologMicros makes zerolog write UTC microseconds, as iqlog does, until b
// ends. Its default is whole seconds in local time.
func zerologMicros(b *testing.B) {
	layout, clock := zerolog.TimeFieldFormat, zerolog.TimestampFunc
	b.Cleanup(func() { zerolog.TimeFieldFormat, zerolog.TimestampFunc = layout, clock })
	zerolog.TimeFieldFormat = "2006-01-02T15:04:05.000000Z07:00"
	zerolog.TimestampFunc = func() time.Time { return time.Now().UTC() }
}

func BenchmarkZerologSimpleWithTimestamp(b *testing.B) {
	zerologMicros(b)
	logger := zerolog.New(io.Discard).With().Timestamp().Logger()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
	}
}

func BenchmarkPhusluSimpleWithTimestamp(b *testing.B) {
	logger := phuslog.Logger{Level: phuslog.InfoLevel, Writer: phuslog.IOWriter{Writer: io.Discard}, TimeField: "time", TimeLocation: time.UTC, TimeFormat: time.RFC3339Nano}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
	}
}

// func BenchmarkIQLogPrintfWithTimestamp(b *testing.B) {
// 	logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, JSONTimeMode: iqlog.JSONTimeUTC})
// 	for i := 0; i < b.N; i++ {
// 		logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msgf(msg)
// 	}
// }

func BenchmarkIQLogParallel(b *testing.B) {
	// no timestamp, like the zerolog Parallel logger below
	logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, JSONTimeMode: iqlog.JSONTimeDisabled})
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
		}
	})
}

func BenchmarkZerologParallel(b *testing.B) {
	logger := zerolog.New(io.Discard)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
		}
	})
}

func BenchmarkPhusluParallel(b *testing.B) {
	logger := phuslog.Logger{Level: phuslog.InfoLevel, Writer: phuslog.IOWriter{Writer: io.Discard}}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			logger.Info().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
		}
	})
}

// What a second output adds to a log call. The goroutine behind a writer runs
// on the same CPU with -cpu 1, so its work is part of the number. The timer
// stops while a server gets its lines, so that row is the log call alone.
func BenchmarkIQLogDestinations(b *testing.B) {
	address := discardServer(b)
	for _, row := range []struct {
		name        string
		destination iqlog.Destination
		callerDepth int
	}{
		{"None", iqlog.Destination{}, 0},
		{"JSON", iqlog.Destination{Writer: io.Discard, Format: iqlog.FormatJSON}, 0},
		{"Console", iqlog.Destination{Writer: io.Discard}, 0},
		{"Server", iqlog.Destination{Address: address, Format: iqlog.FormatJSON}, 0},
		{"ConsoleWithCaller", iqlog.Destination{Writer: io.Discard}, 1},
	} {
		b.Run(row.name, func(b *testing.B) {
			cfg := iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, CallerDepth: row.callerDepth}
			if row.name != "None" {
				cfg.Destinations = []iqlog.Destination{row.destination}
			}
			logger := iqlog.MustNew(cfg)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
				if row.name == "Server" && i%5000 == 0 {
					b.StopTimer()
					for logger.DestinationStats()[0].Waiting > 0 {
						time.Sleep(time.Millisecond)
					}
					b.StartTimer()
				}
			}
			b.StopTimer()
			if err := logger.Close(); err != nil { // records were dropped
				b.Error(err)
			}
		})
	}
}

// The Console rows above with a logger for each output.
func BenchmarkIQLogTwoLoggers(b *testing.B) {
	for _, row := range []struct {
		name        string
		callerDepth int
	}{{"Console", 0}, {"ConsoleWithCaller", 1}} {
		b.Run(row.name, func(b *testing.B) {
			logger := iqlog.MustNew(iqlog.Config{Format: iqlog.FormatJSON, Writer: io.Discard, CallerDepth: row.callerDepth})
			second := iqlog.MustNew(iqlog.Config{Writer: io.Discard, WriterMode: iqlog.WriterAsync, CallerDepth: row.callerDepth})
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				logger.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
				second.InfoEvent().Str("rate", "15").Int("low", 16).Float32("high", 123.2).Msg(msg)
			}
			b.StopTimer()
			_ = second.Close()
		})
	}
}

// discardServer returns the address of a server that reads lines and ignores
// them.
func discardServer(b *testing.B) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, conn) }()
		}
	}()
	return "tcp://" + listener.Addr().String()
}

func BenchmarkIQLogInfo(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Writer: io.Discard})
	for i := 0; i < b.N; i++ {
		logger.Info(msg)
	}
}

func BenchmarkIQLogPackageInfo(b *testing.B) {
	iqlog.SetDefault(iqlog.MustNew(iqlog.Config{Writer: io.Discard}))
	for i := 0; i < b.N; i++ {
		iqlog.Info(msg)
	}
}

//go:noinline
func benchmarkCallerDirect(l *iqlog.Logger) { l.Info(msg) }

func BenchmarkCallerDirectDepth0(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Writer: io.Discard, CallerDepth: 0})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkCallerDirect(logger)
	}
}

func BenchmarkCallerDirectDepth1(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Writer: io.Discard, CallerDepth: 1})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkCallerDirect(logger)
	}
}

//go:noinline
func benchmarkCallerLegacy() { legacy.Warn(msg) }

func BenchmarkCallerLegacyShimDepth0(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Writer: io.Discard, CallerDepth: 0})
	previous := legacy.GlobalLogger
	legacy.GlobalLogger = &legacy.Logger{Logger: logger}
	b.Cleanup(func() { legacy.GlobalLogger = previous })
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkCallerLegacy()
	}
}

func BenchmarkCallerLegacyShimDepth1(b *testing.B) {
	logger := iqlog.MustNew(iqlog.Config{Writer: io.Discard, CallerDepth: 1})
	previous := legacy.GlobalLogger
	legacy.GlobalLogger = &legacy.Logger{Logger: logger}
	b.Cleanup(func() { legacy.GlobalLogger = previous })
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkCallerLegacy()
	}
}

func BenchmarkCallerSlogPCDepth1(b *testing.B) {
	logger := slog.New(iqlog.MustNew(iqlog.Config{Writer: io.Discard, CallerDepth: 1}).SlogHandler())
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.Info(msg)
	}
}

func BenchmarkIQLogLegacyConstructorInfo(b *testing.B) {
	logger := iqlog.NewIQLogger(false)
	_ = logger.SetWriter(io.Discard)
	for i := 0; i < b.N; i++ {
		logger.Info(msg)
	}
}

func BenchmarkIQLogLegacyInfoWith(b *testing.B) {
	iqlog.SetDefault(iqlog.MustNew(iqlog.Config{Writer: io.Discard}))
	for i := 0; i < b.N; i++ {
		iqlog.InfoWith().Str("rate", "15").Int("low", 16).Msg(msg)
	}
}

func BenchmarkIQLogLegacyWarning(b *testing.B) {
	iqlog.SetDefault(iqlog.MustNew(iqlog.Config{Writer: io.Discard}))
	for i := 0; i < b.N; i++ {
		iqlog.Warning(msg)
	}
}

func BenchmarkIQLogLegacyLogWithFields(b *testing.B) {
	logger := iqlog.NewIQLogger(false)
	_ = logger.SetWriter(io.Discard)
	fields := map[string]any{"rate": "15", "low": 16}
	for i := 0; i < b.N; i++ {
		logger.LogWithFields(context.Background(), iqlog.LevelInfo, fields, msg)
	}
}

// ---------------------------------------------------------------------------
// log/slog handlers.
//
// Every handler below is driven through a *slog.Logger with the same typed
// attributes, so the numbers include slog's own record construction and PC
// capture, which no handler can avoid. Payloads are kept equivalent: no
// source unless the name says so, and no timestamp from iqlog unless the name
// says so. The JSON handlers of the standard library, zerolog and phuslu/log
// always write a timestamp, so their numbers compare with the WithTimestamp
// variant of iqlog's.
// ---------------------------------------------------------------------------

func iqlogSlog(cfg iqlog.Config) *slog.Logger {
	cfg.Writer = io.Discard
	return slog.New(iqlog.MustNew(cfg).SlogHandler())
}

func phusluSlog(l phuslog.Logger) *slog.Logger {
	l.Writer = phuslog.IOWriter{Writer: io.Discard}
	return l.Slog()
}

func zerologSlog(l zerolog.Logger) *slog.Logger {
	return slog.New(zerolog.NewSlogHandler(l))
}

func runSlogDisabled(b *testing.B, logger *slog.Logger) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.LogAttrs(context.Background(), slog.LevelDebug, msg, slog.String("rate", "15"), slog.Int("low", 16), slog.Float64("high", 123.2))
	}
}

func runSlogSimple(b *testing.B, logger *slog.Logger) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.LogAttrs(context.Background(), slog.LevelInfo, msg, slog.String("rate", "15"), slog.Int("low", 16), slog.Float64("high", 123.2))
	}
}

func runSlogGrouped(b *testing.B, logger *slog.Logger) {
	logger = logger.WithGroup("http").With("method", "GET", "path", "/orders")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logger.LogAttrs(context.Background(), slog.LevelInfo, msg, slog.Int("status", 200), slog.String("client", "10.0.0.1"))
	}
}

func runSlogParallel(b *testing.B, logger *slog.Logger) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			logger.LogAttrs(context.Background(), slog.LevelInfo, msg, slog.String("rate", "15"), slog.Int("low", 16), slog.Float64("high", 123.2))
		}
	})
}

func BenchmarkSlogHandlerDisabled(b *testing.B) {
	runSlogDisabled(b, slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})))
}

func BenchmarkIQLogSlogHandlerDisabled(b *testing.B) {
	runSlogDisabled(b, iqlogSlog(iqlog.Config{Format: iqlog.FormatJSON, Level: iqlog.LevelInfo}))
}

func BenchmarkZerologSlogHandlerDisabled(b *testing.B) {
	runSlogDisabled(b, zerologSlog(zerolog.New(io.Discard).Level(zerolog.InfoLevel)))
}

func BenchmarkPhusluSlogHandlerDisabled(b *testing.B) {
	runSlogDisabled(b, phusluSlog(phuslog.Logger{Level: phuslog.InfoLevel, TimeField: ""}))
}

func BenchmarkSlogHandlerSimple(b *testing.B) {
	runSlogSimple(b, slog.New(slog.NewJSONHandler(io.Discard, nil)))
}

func BenchmarkIQLogSlogHandlerSimple(b *testing.B) {
	runSlogSimple(b, iqlogSlog(iqlog.Config{Format: iqlog.FormatJSON}))
}

func BenchmarkZerologSlogHandlerSimple(b *testing.B) {
	runSlogSimple(b, zerologSlog(zerolog.New(io.Discard)))
}

func BenchmarkPhusluSlogHandlerSimple(b *testing.B) {
	runSlogSimple(b, phusluSlog(phuslog.Logger{Level: phuslog.InfoLevel, TimeField: ""}))
}

func BenchmarkIQLogSlogHandlerSimpleWithTimestamp(b *testing.B) {
	runSlogSimple(b, iqlogSlog(iqlog.Config{Format: iqlog.FormatJSON, JSONTimeMode: iqlog.JSONTimeUTC}))
}

func BenchmarkZerologSlogHandlerSimpleWithTimestamp(b *testing.B) {
	// zerolog's handler writes the record time itself when the logger has
	// no timestamp hook, so a plain logger already carries the timestamp.
	// That is slog's local time; the handler does not convert it to UTC.
	zerologMicros(b)
	runSlogSimple(b, zerologSlog(zerolog.New(io.Discard)))
}

func BenchmarkPhusluSlogHandlerSimpleWithTimestamp(b *testing.B) {
	runSlogSimple(b, phusluSlog(phuslog.Logger{Level: phuslog.InfoLevel, TimeField: "time", TimeLocation: time.UTC, TimeFormat: time.RFC3339Nano}))
}

func BenchmarkSlogHandlerWithSource(b *testing.B) {
	runSlogSimple(b, slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{AddSource: true})))
}

func BenchmarkIQLogSlogHandlerWithSource(b *testing.B) {
	runSlogSimple(b, iqlogSlog(iqlog.Config{Format: iqlog.FormatJSON, CallerDepth: 1}))
}

func BenchmarkPhusluSlogHandlerWithSource(b *testing.B) {
	runSlogSimple(b, phusluSlog(phuslog.Logger{Level: phuslog.InfoLevel, TimeField: "", Caller: 1}))
}

func BenchmarkSlogHandlerGrouped(b *testing.B) {
	runSlogGrouped(b, slog.New(slog.NewJSONHandler(io.Discard, nil)))
}

func BenchmarkIQLogSlogHandlerGrouped(b *testing.B) {
	runSlogGrouped(b, iqlogSlog(iqlog.Config{Format: iqlog.FormatJSON}))
}

func BenchmarkZerologSlogHandlerGrouped(b *testing.B) {
	runSlogGrouped(b, zerologSlog(zerolog.New(io.Discard)))
}

func BenchmarkPhusluSlogHandlerGrouped(b *testing.B) {
	runSlogGrouped(b, phusluSlog(phuslog.Logger{Level: phuslog.InfoLevel, TimeField: ""}))
}

func BenchmarkSlogHandlerConsole(b *testing.B) {
	runSlogSimple(b, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func BenchmarkIQLogSlogHandlerConsole(b *testing.B) {
	runSlogSimple(b, iqlogSlog(iqlog.Config{Format: iqlog.FormatConsole, DisableColor: true}))
}

func BenchmarkSlogHandlerParallel(b *testing.B) {
	runSlogParallel(b, slog.New(slog.NewJSONHandler(io.Discard, nil)))
}

func BenchmarkIQLogSlogHandlerParallel(b *testing.B) {
	runSlogParallel(b, iqlogSlog(iqlog.Config{Format: iqlog.FormatJSON}))
}

func BenchmarkZerologSlogHandlerParallel(b *testing.B) {
	runSlogParallel(b, zerologSlog(zerolog.New(io.Discard)))
}

func BenchmarkPhusluSlogHandlerParallel(b *testing.B) {
	runSlogParallel(b, phusluSlog(phuslog.Logger{Level: phuslog.InfoLevel, TimeField: ""}))
}
