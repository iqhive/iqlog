package benchmarks

import (
	"encoding/json"
	"flag"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type lastRecord struct {
	mu   sync.Mutex
	text []byte
}

func (r *lastRecord) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text = append(r.text[:0], p...)
	return len(p), nil
}

// payload runs one iteration of a benchmark and returns the message and fields
// it logged, with groups joined to dotted names, and the timestamp or "".
func payload(t *testing.T, benchmark func(*testing.B)) (fields map[string]any, stamp string) {
	t.Helper()
	discard, record := io.Discard, &lastRecord{}
	io.Discard = record
	defer func() { io.Discard = discard }()
	testing.Benchmark(benchmark)
	var decoded map[string]any
	if err := json.Unmarshal(record.text, &decoded); err != nil {
		t.Fatalf("%v: %q", err, record.text)
	}
	fields = map[string]any{}
	for key, value := range decoded {
		switch key {
		case "time":
			stamp, _ = value.(string)
		case "level", "source", "func", "file", "caller", "callerfunc", "goid":
		case "msg":
			fields["message"] = value
		default:
			group, ok := value.(map[string]any)
			if !ok {
				fields[key] = value
			}
			for name, member := range group {
				fields[key+"."+name] = member
			}
		}
	}
	return fields, stamp
}

// The rows of README's benchmark tables compare libraries that do the same
// work, so within a row each has to log the same message and fields.
func TestRowsLogTheSamePayload(t *testing.T) {
	benchtime := flag.Lookup("test.benchtime").Value
	previous := benchtime.String()
	defer func() { _ = benchtime.Set(previous) }()
	if err := benchtime.Set("1x"); err != nil {
		t.Fatal(err)
	}
	for name, row := range map[string][]func(*testing.B){
		"typed event":            {BenchmarkIQLogSimple, BenchmarkZerologSimple, BenchmarkPhusluSimple, BenchmarkSlogSimple},
		"typed event, timestamp": {BenchmarkIQLogSimpleWithTimestamp, BenchmarkZerologSimpleWithTimestamp, BenchmarkPhusluSimpleWithTimestamp},
		"formatted message":      {BenchmarkIQLogPrintf, BenchmarkZerologPrintf, BenchmarkPhusluPrintf, BenchmarkSlogPrintf},
		"struct through Any":     {BenchmarkIQLogAny, BenchmarkZerologAny, BenchmarkPhusluAny, BenchmarkSlogAny},
		"slog handler":           {BenchmarkIQLogSlogHandlerSimple, BenchmarkZerologSlogHandlerSimple, BenchmarkPhusluSlogHandlerSimple, BenchmarkSlogHandlerSimple},
		"slog, timestamp":        {BenchmarkIQLogSlogHandlerSimpleWithTimestamp, BenchmarkZerologSlogHandlerSimpleWithTimestamp, BenchmarkPhusluSlogHandlerSimpleWithTimestamp},
		"slog, groups":           {BenchmarkIQLogSlogHandlerGrouped, BenchmarkZerologSlogHandlerGrouped, BenchmarkPhusluSlogHandlerGrouped, BenchmarkSlogHandlerGrouped},
		"slog, source":           {BenchmarkIQLogSlogHandlerWithSource, BenchmarkPhusluSlogHandlerWithSource, BenchmarkSlogHandlerWithSource},
		"parallel":               {BenchmarkIQLogParallel, BenchmarkZerologParallel, BenchmarkPhusluParallel},
		"slog, parallel":         {BenchmarkIQLogSlogHandlerParallel, BenchmarkZerologSlogHandlerParallel, BenchmarkPhusluSlogHandlerParallel, BenchmarkSlogHandlerParallel},
	} {
		want, wantStamp := payload(t, row[0])
		if (wantStamp != "") != strings.HasSuffix(name, "timestamp") {
			t.Errorf("%s: iqlog writes the timestamp %q", name, wantStamp)
		}
		for i, benchmark := range row[1:] {
			got, stamp := payload(t, benchmark)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: library %d logs %v, iqlog %v", name, i+2, got, want)
			}
			if wantStamp != "" && !strings.Contains(stamp, ".") {
				t.Errorf("%s: library %d writes the timestamp %q, iqlog %q", name, i+2, stamp, wantStamp)
			}
		}
	}
}
