package iqlog

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// appendFormatted appends the text fmt.Sprintf(format, args...) would
// produce, directly into dst. The plain verbs almost every log line uses are
// rendered without fmt; everything else is handed to fmt.Appendf, which
// still writes straight into dst rather than through a scratch buffer.
func appendFormatted(dst []byte, format string, args []any) []byte {
	start := len(dst)
	if out, ok := appendSimpleFormat(dst, format, args); ok {
		return out
	}
	// The fast path may have appended part of the text before declining, so
	// fmt starts over from where the message began. fmt owns every case the
	// fast path does not: flags, width, precision, argument indexes, the
	// remaining verbs, methods and reflection, and the %! diagnostic forms.
	// Only the fallback can follow a map or slice back into itself.
	return fmt.Appendf(dst[:start], format, printableFormatArgs(format, args)...)
}

// printableFormatArgs guards only values fmt will inspect. In particular,
// %T and %p must not walk a map that the caller may be updating. The simple
// format path never comes here, and scalar arguments need no guard.
func printableFormatArgs(format string, args []any) []any {
	for _, arg := range args {
		switch reflect.ValueOf(arg).Kind() {
		case reflect.Array, reflect.Map, reflect.Slice, reflect.Struct, reflect.Pointer:
			return guardFormatArgs(format, args)
		}
	}
	return args
}

// formatNumber skips a width, precision or index. Like fmt, stop parsing
// on a digit after a number larger than a million. This matters because
// fmt can then print the remaining arguments as extras.
func formatNumber(s string) (int, string) {
	n := 0
	for len(s) > 0 && '0' <= s[0] && s[0] <= '9' {
		if n > 1_000_000 {
			return -1, ""
		}
		n = n*10 + int(s[0]-'0')
		s = s[1:]
	}
	return n, s
}

// Track the operands of each directive, including indexed width and
// precision. Leave all rendering and diagnostics to fmt.
func guardFormatArgs(format string, args []any) []any {
	copied := false
	check := func(i int, methods fmtMethods, pointers bool) {
		if !(fmtPath{methods: methods, pointers: pointers}).recurses(args[i]) {
			return
		}
		if !copied {
			args, copied = slices.Clone(args), true
		}
		args[i] = recursionText(args[i])
	}
	next, indexed := 0, false
	var badIndex bool
	// An explicit index can precede either star or the verb.
	index := func() bool {
		if !strings.HasPrefix(format, "[") {
			return false
		}
		indexed, format = true, format[1:]
		number, rest, found := strings.Cut(format, "]")
		if !found {
			badIndex = true
			return false
		}
		format = rest
		n, left := formatNumber(number)
		if number == "" || left != "" || n < 0 {
			badIndex = true
			return false
		}
		if n == 0 || n > len(args) {
			badIndex = true
		} else {
			next = n - 1
		}
		return true
	}
	// Width and precision each consume an argument only with a star.
	size := func() bool {
		if strings.HasPrefix(format, "*") {
			next++
			format = format[1:]
			return true
		}
		_, format = formatNumber(format)
		return false
	}
	for {
		pos := strings.IndexByte(format, '%')
		if pos < 0 {
			break
		}
		format = format[pos+1:]
		sharp := false
		for len(format) > 0 && strings.IndexByte("+-0 #", format[0]) >= 0 {
			sharp = sharp || format[0] == '#'
			format = format[1:]
		}
		badIndex = false
		afterIndex := index()
		beforeWidth := len(format)
		if size() {
			afterIndex = false
		} else if afterIndex && len(format) != beforeWidth {
			badIndex = true
		}
		if len(format) > 1 && format[0] == '.' {
			badIndex = badIndex || afterIndex
			format = format[1:]
			afterIndex = index()
			if size() {
				afterIndex = false
			}
		}
		if !afterIndex {
			index()
		}
		if format == "" {
			break
		}
		verb := format[0]
		format = format[1:]
		if verb == '%' || badIndex || next >= len(args) {
			continue
		}
		i := next
		next++
		switch verb {
		case 'T':
		case 'p':
			switch reflect.ValueOf(args[i]).Kind() {
			case reflect.Array, reflect.Struct:
				check(i, fmtNoMethods, false) // invalid pointer operand
			}
		case 'w':
			check(i, fmtNoMethods, false)
		case 'v':
			if sharp {
				check(i, fmtSyntax, false)
				continue
			}
			fallthrough
		case 'x', 'X':
			check(i, fmtText, false)
		case 's', 'q':
			check(i, fmtText, true)
		case 'b', 'd', 'o': // an address is a number, which they can print
			check(i, fmtFormatterOnly, false)
		default:
			check(i, fmtFormatterOnly, true)
		}
	}
	if !indexed {
		// fmt prints extra arguments with %v.
		for ; next < len(args); next++ {
			check(next, fmtText, false)
		}
	}
	return args
}

// appendSimpleFormat is the fast path behind Msgf. It handles the verbs
// %d, %s, %v, %t and %% with no flag, width, precision or argument index,
// applied to the basic types fmt prints for those verbs without consulting
// methods or reflection: the integer types, string and bool. For that subset
// fmt's output is fixed -- the decimal digits, the string verbatim, "true" or
// "false" -- and is reproduced here with the strconv routines fmt itself
// uses, so the record skips fmt's printer state machine, its pooled printer
// and its intermediate buffer.
//
// It reports false, possibly after appending part of the text, for anything
// outside that subset: a flag or width byte after the %, an unknown verb, a
// lone % at the end, an argument whose dynamic type is not one the verb
// prints verbatim (including nil and every named or composite type), a
// missing argument, or a surplus one. The caller then truncates and runs the
// whole format through fmt, which is the only way to keep fmt's exact
// diagnostics for those cases.
func appendSimpleFormat(dst []byte, format string, args []any) ([]byte, bool) {
	next := 0 // index of the next argument to consume
	for {
		i := strings.IndexByte(format, '%')
		if i < 0 {
			break
		}
		dst = append(dst, format[:i]...)
		if i+1 == len(format) {
			return dst, false // fmt writes %!(NOVERB)
		}
		verb := format[i+1]
		format = format[i+2:]
		if verb == '%' {
			dst = append(dst, '%')
			continue
		}
		if next == len(args) {
			return dst, false // fmt writes %!d(MISSING)
		}
		var ok bool
		if dst, ok = appendSimpleVerb(dst, verb, args[next]); !ok {
			return dst, false
		}
		next++
	}
	if next != len(args) {
		return dst, false // fmt appends %!(EXTRA ...)
	}
	return append(dst, format...), true
}

// appendSimpleVerb appends arg as fmt renders it for verb when arg's dynamic
// type is one of the basic types that verb prints without flags. The type
// switch matches exact types only, as fmt's own does, so a named integer or
// string type falls through to fmt, which may find a String or Format method
// on it.
func appendSimpleVerb(dst []byte, verb byte, arg any) ([]byte, bool) {
	switch verb {
	case 'd', 'v':
		switch v := arg.(type) {
		case int:
			return strconv.AppendInt(dst, int64(v), 10), true
		case int64:
			return strconv.AppendInt(dst, v, 10), true
		case int32:
			return strconv.AppendInt(dst, int64(v), 10), true
		case int16:
			return strconv.AppendInt(dst, int64(v), 10), true
		case int8:
			return strconv.AppendInt(dst, int64(v), 10), true
		case uint:
			return strconv.AppendUint(dst, uint64(v), 10), true
		case uint64:
			return strconv.AppendUint(dst, v, 10), true
		case uint32:
			return strconv.AppendUint(dst, uint64(v), 10), true
		case uint16:
			return strconv.AppendUint(dst, uint64(v), 10), true
		case uint8:
			return strconv.AppendUint(dst, uint64(v), 10), true
		case string:
			if verb == 'v' {
				return append(dst, v...), true
			}
		case bool:
			if verb == 'v' {
				return strconv.AppendBool(dst, v), true
			}
		}
	case 's':
		if v, ok := arg.(string); ok {
			return append(dst, v...), true
		}
	case 't':
		if v, ok := arg.(bool); ok {
			return strconv.AppendBool(dst, v), true
		}
	}
	return dst, false
}
