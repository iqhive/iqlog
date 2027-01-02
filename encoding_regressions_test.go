package iqlog

// Regression coverage for values whose own methods misbehave, encodings that
// must not show what encoding/json leaves out, and raw JSON fields.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// embeddingError has a nil error inside, so its Error method dereferences nil.
type embeddingError struct {
	error
	Op string
}

type panickingMarshaler struct{}

func (panickingMarshaler) MarshalJSON() ([]byte, error) { return nil, embeddingError{} }

// A value that is not nil itself can hold a nil that its Error, String or
// MarshalJSON method dereferences. Logging it must not panic, as it does not
// in log/slog.
func TestPanickingValueMethodsBecomeText(t *testing.T) {
	opErr := embeddingError{Op: "read"}
	stamp := struct{ *time.Time }{}
	var addr fmt.Stringer = struct{ *netip.Addr }{}
	for name, call := range map[string]func(*Logger){
		"Err":             func(l *Logger) { l.InfoEvent().Err(opErr).Msg("m") },
		"Any error":       func(l *Logger) { l.InfoEvent().Any("v", opErr).Msg("m") },
		"Any marshaler":   func(l *Logger) { l.InfoEvent().Any("v", stamp).Msg("m") },
		"Any marshal err": func(l *Logger) { l.InfoEvent().Any("v", panickingMarshaler{}).Msg("m") },
		"Stringer":        func(l *Logger) { l.InfoEvent().Stringer("v", addr).Msg("m") },
		"WithError":       func(l *Logger) { l.WithError(opErr).Info("m") },
		"WithFields":      func(l *Logger) { l.WithFields(map[string]any{"v": stamp}).Info("m") },
		"slog error":      func(l *Logger) { slog.New(l.SlogHandler()).Info("m", "v", opErr) },
		"slog marshaler":  func(l *Logger) { slog.New(l.SlogHandler()).Info("m", "v", stamp) },
	} {
		for _, format := range []Format{FormatConsole, FormatJSON} {
			buf := &syncBuffer{}
			l := MustNew(Config{Format: format, Writer: buf})
			call(l)
			out := buf.String()
			if !strings.Contains(out, "nil pointer") || strings.Count(out, "\n") != 1 {
				t.Errorf("%s, format %d: %q", name, format, out)
			}
			if format == FormatJSON && !json.Valid([]byte(out)) {
				t.Errorf("%s: invalid JSON %q", name, out)
			}
			// the pooled encoder that was interrupted must not come back
			buf.Reset()
			for range 10 {
				l.InfoEvent().Any("v", map[string]int{"a": 1}).Msg("m")
			}
			want := "INFO v=map[a:1] m\n"
			if format == FormatJSON {
				want = `{"level":"INFO","v":{"a":1},"message":"m"}` + "\n"
			}
			if buf.String() != strings.Repeat(want, 10) {
				t.Errorf("%s, format %d: later records are damaged: %q", name, format, buf.String())
			}
		}
	}
}

type maskedCard struct{ Number string }

func (c maskedCard) MarshalJSON() ([]byte, error) {
	return []byte("\"ends in " + c.Number[len(c.Number)-4:] + " \xff\""), nil
}

// encoding/json leaves out Token and secret and maskedCard hides its number. An
// ill-formed byte in the encoding must not bring them back.
func TestIllFormedEncodingKeepsFieldsHidden(t *testing.T) {
	type request struct {
		ID     int
		Token  string `json:"-"`
		secret string
		Body   json.RawMessage
	}
	for want, v := range map[string]any{
		`{"ID":7,"Body":{"q":"` + "\ufffd" + `"}}`: request{ID: 7, Token: "HIDDEN", secret: "HIDDEN", Body: json.RawMessage("{\"q\":\"\xff\"}")},
		`"ends in 1234 ` + "\ufffd" + `"`:          maskedCard{"HIDDEN1234"},
	} {
		buf := &syncBuffer{}
		l := MustNew(Config{Format: FormatJSON, Writer: buf})
		l.InfoEvent().Any("v", v).Msg("m")
		out := buf.String()
		if !strings.Contains(out, `"v":`+want+`,`) || !utf8.ValidString(out) || !json.Valid([]byte(out)) {
			t.Errorf("logged %q, want the value %s", out, want)
		}
	}
}

// json.RawMessage documents a nil value as null, so an unset optional field is
// not a build error.
func TestNilRawMessageIsNull(t *testing.T) {
	var unset json.RawMessage
	for _, format := range []Format{FormatConsole, FormatJSON} {
		buf := &syncBuffer{}
		l := MustNew(Config{Format: format, Writer: buf})
		for _, e := range []*Event{
			l.InfoEvent().Any("extra", unset),
			l.WithFields(map[string]any{"extra": unset}).InfoEvent(),
		} {
			if err := e.BuildError(); err != nil {
				t.Error(err)
			}
			e.Msg("m")
		}
		r := slog.NewRecord(time.Time{}, slog.LevelInfo, "m", 0)
		r.AddAttrs(slog.Any("extra", unset))
		if err := l.SlogHandler().Handle(context.Background(), r); err != nil {
			t.Error(err)
		}
		want := "extra=null "
		if format == FormatJSON {
			want = `"extra":null,`
		}
		if n := strings.Count(buf.String(), want); n != 3 {
			t.Errorf("format %d: %d of 3 records carry null: %q", format, n, buf.String())
		}
	}
	// an empty message is still a mistake
	if err := MustNew(Config{Writer: io.Discard}).InfoEvent().Any("extra", json.RawMessage{}).BuildError(); err == nil {
		t.Error("an empty RawMessage is accepted")
	}
}

// RawJSON is a typed field, and those do not allocate. A document with
// newlines is compacted on its way into the record.
func TestRawJSONDoesNotAllocate(t *testing.T) {
	for _, format := range []Format{FormatConsole, FormatJSON} {
		l := MustNew(Config{Format: format, Writer: io.Discard})
		for _, doc := range []string{`{"a":1}`, "{\n  \"a\": 1\r\n}"} {
			value := []byte(doc)
			if n := testing.AllocsPerRun(1000, func() {
				l.InfoEvent().RawJSON("doc", value).Msg("m")
			}); n != 0 && !raceEnabled {
				t.Errorf("format %d: RawJSON of %q allocated %.0f times", format, doc, n)
			}
		}
	}
	buf := &syncBuffer{}
	MustNew(Config{Format: FormatJSON, Writer: buf}).InfoEvent().Str("a", "b").RawJSON("doc", []byte("{\n \"k\": [1,\r\n 2]\n}")).Msg("m")
	if want := `{"level":"INFO","a":"b","doc":{"k":[1,2]},"message":"m"}` + "\n"; buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

// A marshal error is reported once with its own text, also when it wraps an
// error whose text cannot be read.
func TestMarshalErrorText(t *testing.T) {
	buf := &syncBuffer{}
	l := MustNew(Config{Writer: buf})
	l.InfoEvent().Any("v", func() {}).Msg("m")
	if got := buf.String(); !strings.Contains(got, "v=!ERROR:json: unsupported type: func() m") {
		t.Errorf("got %q", got)
	}
	if got := errorText(errors.New("plain")); got != "plain" {
		t.Errorf("errorText = %q", got)
	}
}
