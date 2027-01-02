package iqlog

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"
)

// jsonKeyNeedsEscaping reports whether name contains a byte that would break
// out of the JSON string it is about to be written into. The scan is a single
// allocation-free pass and is far cheaper than escaping, so the fast append
// path is kept for the identifier-style keys that dominate real workloads
// while a hostile key can no longer forge fields.
func jsonKeyNeedsEscaping(name string) bool {
	for i := 0; i < len(name); i++ {
		if jsonEscapeTable[name[i]] {
			return true
		}
	}
	return false
}

func (bsl *Event) appendJSONKey(name string) {
	if bsl.config.escapeFieldNames || jsonKeyNeedsEscaping(name) {
		bsl.appendEscapedJSONKey(name)
	} else {
		bsl.output = append(bsl.output, ',', '"')
		bsl.output = append(bsl.output, name...)
		bsl.output = append(bsl.output, '"', ':')
	}
}

func (bsl *Event) appendEscapedJSONKey(name string) {
	bsl.output = append(bsl.output, ',', '"')
	bsl.output = appendJSONEscaped(bsl.output, name)
	bsl.output = append(bsl.output, '"', ':')
}

// eventFieldName keeps user fields clear of the record envelope.
//
// The mapping is deliberately not injective: Str("time", a) becomes
// field_time, and so does an explicit Str("field_time", b), so a record
// carrying both emits the key twice and a parser keeps only one value.
// Closing that would mean also prefixing names that already start with
// field_, which measured about 3% of a three-field JSON record and would
// rename every field_* key. Duplicate keys are reachable anyway -- nothing
// stops Str("x", 1).Str("x", 2) -- so the escape is left as the cheap,
// documented approximation it is.
func eventFieldName(name string) string {
	switch name {
	case "time", "level", "message", "func", "file":
		return "field_" + name
	default:
		return name
	}
}

func (bsl *Event) Int(name string, val int) *Event {
	if bsl == nil {
		return bsl
	}
	name = eventFieldName(name)
	if bsl.jsonMode {
		bsl.appendJSONKey(name)
		bsl.output = strconv.AppendInt(bsl.output, int64(val), 10)
	} else {
		if bsl.also != nil {
			bsl.also.Int(name, val)
		}
		bsl.output = append(bsl.output, name...)
		bsl.output = append(bsl.output, '=')
		bsl.output = strconv.AppendInt(bsl.output, int64(val), 10)
		bsl.output = append(bsl.output, ' ')
	}
	return bsl
}

func (bsl *Event) Int64(name string, val int64) *Event {
	if bsl == nil {
		return bsl
	}
	name = eventFieldName(name)
	if bsl.jsonMode {
		bsl.appendJSONKey(name)
		bsl.output = strconv.AppendInt(bsl.output, val, 10)
	} else {
		if bsl.also != nil {
			bsl.also.Int64(name, val)
		}
		bsl.output = append(bsl.output, name...)
		bsl.output = append(bsl.output, '=')
		bsl.output = strconv.AppendInt(bsl.output, val, 10)
		bsl.output = append(bsl.output, ' ')
	}
	return bsl
}

func (bsl *Event) Str(name string, s string) *Event {
	if bsl == nil {
		return bsl
	}
	name = eventFieldName(name)
	if bsl.jsonMode {
		bsl.appendJSONKey(name)
		bsl.output = append(bsl.output, '"')
		bsl.output = appendJSONEscaped(bsl.output, s)
		bsl.output = append(bsl.output, '"')
	} else {
		if bsl.also != nil {
			bsl.also.Str(name, s)
		}
		bsl.output = append(bsl.output, name...)
		bsl.output = append(bsl.output, '=')
		bsl.output = append(bsl.output, s...)
		bsl.output = append(bsl.output, ' ')
	}
	return bsl
}

func (bsl *Event) Float32(name string, f float32) *Event {
	if bsl == nil {
		return bsl
	}
	name = eventFieldName(name)
	if bsl.jsonMode {
		bsl.appendJSONKey(name)
		bsl.output = appendJSONFloat(bsl.output, float64(f), 32)
	} else {
		if bsl.also != nil {
			bsl.also.Float32(name, f)
		}
		bsl.output = append(bsl.output, name...)
		bsl.output = append(bsl.output, '=')
		bsl.output = strconv.AppendFloat(bsl.output, float64(f), 'f', -1, 32)
		bsl.output = append(bsl.output, ' ')
	}
	return bsl
}

func (bsl *Event) Float64(name string, f float64) *Event {
	if bsl == nil {
		return bsl
	}
	name = eventFieldName(name)
	if bsl.jsonMode {
		bsl.appendJSONKey(name)
		bsl.output = appendJSONFloat(bsl.output, f, 64)
	} else {
		if bsl.also != nil {
			bsl.also.Float64(name, f)
		}
		bsl.output = append(bsl.output, name...)
		bsl.output = append(bsl.output, '=')
		bsl.output = strconv.AppendFloat(bsl.output, f, 'f', -1, 64)
		bsl.output = append(bsl.output, ' ')
	}
	return bsl
}

func (bsl *Event) Bool(name string, b bool) *Event {
	if bsl == nil {
		return bsl
	}
	name = eventFieldName(name)
	if bsl.jsonMode {
		bsl.appendJSONKey(name)
		if b {
			bsl.output = append(bsl.output, "true"...)
		} else {
			bsl.output = append(bsl.output, "false"...)
		}
	} else {
		if bsl.also != nil {
			bsl.also.Bool(name, b)
		}
		if b {
			bsl.output = append(bsl.output, name...)
			bsl.output = append(bsl.output, "=true "...)
		} else {
			bsl.output = append(bsl.output, name...)
			bsl.output = append(bsl.output, "=false "...)
		}
	}
	return bsl
}

func (bsl *Event) Any(name string, v any) *Event {
	if bsl == nil {
		return bsl
	}
	switch value := v.(type) {
	case nil:
		name = eventFieldName(name)
		if bsl.jsonMode {
			bsl.appendJSONKey(name)
			bsl.output = append(bsl.output, "null"...)
		} else {
			if bsl.also != nil {
				bsl.also.Any(name, nil)
			}
			bsl.output = append(bsl.output, name...)
			bsl.output = append(bsl.output, "=null "...)
		}
		return bsl
	case string:
		return bsl.Str(name, value)
	case bool:
		return bsl.Bool(name, value)
	case int:
		return bsl.Int(name, value)
	case int8:
		return bsl.Int64(name, int64(value))
	case int16:
		return bsl.Int64(name, int64(value))
	case int32:
		return bsl.Int64(name, int64(value))
	case int64:
		return bsl.Int64(name, value)
	case uint:
		return bsl.Uint(name, value)
	case uint8:
		return bsl.Uint64(name, uint64(value))
	case uint16:
		return bsl.Uint64(name, uint64(value))
	case uint32:
		return bsl.Uint64(name, uint64(value))
	case uint64:
		return bsl.Uint64(name, value)
	case float32:
		return bsl.Float32(name, value)
	case float64:
		return bsl.Float64(name, value)
	case error:
		if isNilPointer(value) {
			// a nil pointer's Error would dereference it; encode the nil
			break
		}
		return bsl.Str(name, errorText(value))
	case time.Time:
		return bsl.Time(name, value)
	case time.Duration:
		return bsl.Duration(name, value)
	case json.RawMessage:
		if value == nil {
			return bsl.Any(name, nil) // null, as encoding/json writes it
		}
		return bsl.RawJSON(name, value)
	case []byte:
		return bsl.Bytes(name, value)
	}
	name = eventFieldName(name)
	if bsl.jsonMode {
		bsl.appendJSONKey(name)
	} else {
		if bsl.also != nil {
			bsl.also.Any(name, v)
		}
		bsl.output = append(bsl.output, name...)
		bsl.output = append(bsl.output, '=')
	}
	bsl.appendGenericValue(v)
	return bsl
}

// appendGenericValue encodes a value none of the concrete fast paths
// recognised: encoding/json in JSON mode, fmt in console mode. The key has
// already been written.
//
// A struct of primitive fields is encoded by its plan (see any_encode.go),
// which produces json.Marshal's bytes without its reflective walk or result
// allocation. In console mode it goes straight to fmt once its floats are
// known to be finite.
//
// Otherwise encoding/json runs first in both modes, through a pooled encoder
// that appends into the record. A value it rejects, such as a slice that
// contains itself, is reported as an error text, the way slog.JSONHandler
// reports it, and never handed to fmt. encoding/json does not see everything
// fmt prints: it skips unexported fields, fields tagged "-", and whatever a
// marshal method leaves out. fmtRecurses covers those. This is the reflective
// slow path; the typed field methods never reach it.
func (bsl *Event) appendGenericValue(v any) {
	if p := structPlanFor(v); p != nil {
		if bsl.jsonMode {
			if out, ok := p.appendJSON(bsl.output, v); ok {
				bsl.output = out
				return
			}
		} else if p.finite(v) && !(p.canRecurse && fmtRecurses(v)) {
			bsl.output = fmt.Appendf(bsl.output, "%v", v)
			bsl.output = append(bsl.output, ' ')
			return
		}
		// a NaN or Inf: encoding/json refuses it and words the error
	}
	start := len(bsl.output)
	encoded, err := appendMarshalJSON(bsl.output, v)
	if err != nil {
		bsl.output = encoded[:start]
		bsl.appendUnencodable(err)
		return
	}
	if !bsl.jsonMode {
		// the encoding was only a guard; the console shows fmt's form
		bsl.output = encoded[:start]
		if fmtRecurses(v) {
			bsl.output = append(bsl.output, recursionText(v)...)
		} else {
			bsl.output = fmt.Appendf(bsl.output, "%v", v)
		}
		bsl.output = append(bsl.output, ' ')
		return
	}
	// A custom MarshalJSON can return ill-formed UTF-8; encoding/json
	// does not check it, and passing it through would make the whole
	// record ill-formed. The bytes sit inside JSON strings, so each is
	// replaced where it stands. Formatting the value with fmt instead would
	// log what its JSON encoding leaves out.
	if !utf8.Valid(encoded[start:]) {
		// the conversion turns every ill-formed byte into U+FFFD
		encoded = append(encoded[:start], string([]rune(string(encoded[start:])))...)
	}
	bsl.output = encoded
}

// appendUnencodable writes the value slot for a value encoding/json refused.
func (bsl *Event) appendUnencodable(err error) {
	if bsl.jsonMode {
		bsl.output = append(bsl.output, '"', '!', 'E', 'R', 'R', 'O', 'R', ':')
		bsl.output = appendJSONEscaped(bsl.output, errorText(err))
		bsl.output = append(bsl.output, '"')
		return
	}
	bsl.output = append(bsl.output, "!ERROR:"...)
	bsl.output = append(bsl.output, errorText(err)...)
	bsl.output = append(bsl.output, ' ')
}

func (e *Event) Uint(name string, value uint) *Event {
	return e.Uint64(name, uint64(value))
}

func (e *Event) Uint64(name string, value uint64) *Event {
	if e == nil {
		return e
	}
	name = eventFieldName(name)
	if e.jsonMode {
		e.appendJSONKey(name)
	} else {
		if e.also != nil {
			e.also.Uint64(name, value)
		}
		e.output = append(e.output, name...)
		e.output = append(e.output, '=')
	}
	e.output = strconv.AppendUint(e.output, value, 10)
	if !e.jsonMode {
		e.output = append(e.output, ' ')
	}
	return e
}

// Err adds err under "error". A nil error, including a typed nil pointer
// whose Error method would dereference it, adds nothing.
func (e *Event) Err(err error) *Event {
	if e == nil || err == nil || isNilPointer(err) {
		return e
	}
	return e.Str("error", errorText(err))
}

// errorText returns err.Error(). A non-nil error can still hold a nil its
// method dereferences, so a panic there becomes text, as it does in log/slog.
// Err is on the typed path, so recover is called only when there is a panic.
func errorText(err error) (text string) {
	returned := false
	defer func() {
		if !returned {
			text = panicText(recover())
		}
	}()
	text = err.Error()
	returned = true
	return text
}

// stringerText is errorText for a fmt.Stringer.
func stringerText(value fmt.Stringer) (text string) {
	returned := false
	defer func() {
		if !returned {
			text = panicText(recover())
		}
	}()
	text = value.String()
	returned = true
	return text
}

func panicText(v any) string { return fmt.Sprintf("!PANIC: %v", v) }

// Stringer adds value.String() under name. A nil value, including a typed
// nil pointer whose String method would dereference it, adds nothing.
func (e *Event) Stringer(name string, value fmt.Stringer) *Event {
	if e == nil || value == nil || isNilPointer(value) {
		return e
	}
	return e.Str(name, stringerText(value))
}

func (e *Event) Time(name string, value time.Time) *Event {
	if e == nil {
		return nil
	}
	name = eventFieldName(name)
	if e.jsonMode {
		e.appendJSONKey(name)
		e.output = append(e.output, '"')
		e.output = value.AppendFormat(e.output, time.RFC3339Nano)
		e.output = append(e.output, '"')
	} else {
		if e.also != nil {
			e.also.Time(name, value)
		}
		e.output = append(e.output, name...)
		e.output = append(e.output, '=')
		e.output = value.AppendFormat(e.output, time.RFC3339Nano)
		e.output = append(e.output, ' ')
	}
	return e
}

func (e *Event) Duration(name string, value time.Duration) *Event {
	if e == nil {
		return nil
	}
	return e.Str(name, value.String())
}

func (e *Event) Bytes(name string, value []byte) *Event {
	if e == nil {
		return nil
	}
	name = eventFieldName(name)
	if e.jsonMode {
		e.appendJSONKey(name)
		e.output = append(e.output, '"')
		e.output = base64.StdEncoding.AppendEncode(e.output, value)
		e.output = append(e.output, '"')
	} else {
		if e.also != nil {
			e.also.Bytes(name, value)
		}
		e.output = append(e.output, name...)
		e.output = append(e.output, '=')
		e.output = base64.StdEncoding.AppendEncode(e.output, value)
		e.output = append(e.output, ' ')
	}
	return e
}

func (e *Event) RawJSON(name string, value []byte) *Event {
	if e == nil {
		return e
	}
	name = eventFieldName(name)
	if e.jsonMode {
		e.appendJSONKey(name)
		e.appendRawJSON(name, value)
	} else {
		if e.also != nil {
			e.also.RawJSON(name, value)
		}
		e.output = append(e.output, name...)
		e.output = append(e.output, '=')
		e.appendRawJSON(name, value)
		e.output = append(e.output, ' ')
	}
	return e
}

// appendRawJSON validates a raw JSON value and appends what should be written:
// the value itself, its compact form when it carried newlines, or null when it
// is unusable. Problems are recorded for BuildError under name.
func (e *Event) appendRawJSON(name string, value []byte) {
	switch {
	case !json.Valid(value):
		e.buildErr = fmt.Errorf("iqlog: invalid raw JSON for field %q", name)
	case !utf8.Valid(value):
		// json.Valid does not check UTF-8 inside strings, but JSON text has to
		// be UTF-8 (RFC 8259 section 8.1). Passing the bytes through would
		// make the whole record ill-formed.
		e.buildErr = fmt.Errorf("iqlog: raw JSON for field %q is not valid UTF-8", name)
	case bytes.IndexByte(value, '\n') >= 0 || bytes.IndexByte(value, '\r') >= 0:
		// Valid JSON may carry insignificant newlines between tokens, which
		// would split the record for a newline-delimited reader. Compacting
		// is lossless: a raw newline inside a JSON string is not valid JSON,
		// so json.Valid already rejected that case.
		compact := bytes.NewBuffer(e.output)
		err := json.Compact(compact, value)
		if err == nil {
			e.output = compact.Bytes()
			return
		}
		e.buildErr = fmt.Errorf("iqlog: raw JSON for field %q could not be compacted: %w", name, err)
	default:
		e.output = append(e.output, value...)
		return
	}
	e.output = append(e.output, "null"...)
}

// BuildError reports a field-construction error such as invalid raw JSON.
func (e *Event) BuildError() error {
	if e == nil {
		return nil
	}
	return e.buildErr
}
