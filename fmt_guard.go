package iqlog

// fmt's %v follows maps, slices, arrays, structs and interfaces wherever they
// lead, unexported fields included. A value that contains itself sends it
// round until the goroutine stack overflows, which ends the process and cannot
// be recovered. The encoders ask fmtRecurses first and log a text instead.
//
// Other verbs follow them too, but stop at different places: %#v calls no
// String method, and %p does not look into a map at all. So the arguments of a
// format go through printableFormatArgs, which judges each by its verb.

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"
)

// maxFmtDepth is how deep maps and slices may nest before a value is refused
// as if it contained itself. encoding/json gives up at the same depth.
const maxFmtDepth = 10000

var (
	formatterType  = reflect.TypeFor[fmt.Formatter]()
	stringerType   = reflect.TypeFor[fmt.Stringer]()
	errorType      = reflect.TypeFor[error]()
	goStringerType = reflect.TypeFor[fmt.GoStringer]()

	// recursiveTypes caches typeCanRecurse for the types that reach fmt.
	recursiveTypes sync.Map // reflect.Type to bool
)

// fmtRules tells how a verb treats the values it meets inside an argument.
type fmtRules uint8

const (
	callsFormat     fmtRules = 1 << iota // has a value print itself with Format
	callsText                            // the same with Error or String
	callsGoString                        // the same with GoString
	followsPointers                      // a nested pointer is no use to the verb, and fmt shows what it points to

	plainV = callsFormat | callsText // the rules of %v and %+v
)

// verbRecurses reports whether formatting v with a verb would not end. sharp
// tells that the verb has the # flag.
func verbRecurses(v any, verb rune, sharp bool) bool {
	rules := callsFormat
	switch verb {
	case 'T':
		return false // prints the type
	case 'p':
		switch reflect.ValueOf(v).Kind() {
		case reflect.Map, reflect.Pointer, reflect.Slice:
			return false // prints the address
		}
		rules = 0
	case 'w':
		rules = 0 // not for a log message: fmt says so, and calls no methods then
	case 'v', 'x', 'X':
		rules = plainV
		if sharp && verb == 'v' {
			rules = callsFormat | callsGoString
		}
	case 's', 'q':
		rules = plainV | followsPointers
	case 'b', 'd', 'o': // an address is a number, which they can print
	default:
		rules |= followsPointers
	}
	return rules.recurse(v)
}

// fmtRecurses is verbRecurses for %v.
func fmtRecurses(v any) bool { return plainV.recurse(v) }

// recurse reports whether fmt would go round in v. For most types the answer
// follows from the type and is cached; only a value of a type that can contain
// itself is examined.
func (rules fmtRules) recurse(v any) bool {
	t := reflect.TypeOf(v)
	if t == nil {
		return false
	}
	switch t.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice:
		if rules.endAt(t) {
			return false
		}
	case reflect.Pointer, reflect.Struct:
	default:
		return false
	}
	path := fmtPath{rules: rules}
	value := reflect.ValueOf(v)
	switch v := v.(type) {
	case map[string]any, []any:
		return path.holds(v)
	case reflect.Value:
		value = v // fmt prints what it stands for
	case fmt.Formatter, fmt.Stringer, error:
		if rules&callsText != 0 || rules.callMethodOf(t) {
			return false // fmt calls the method instead of looking inside
		}
	case fmt.GoStringer:
		if rules&callsGoString != 0 {
			return false
		}
	default:
		if rules&followsPointers != 0 {
			break // the type alone does not tell
		}
		can, ok := recursiveTypes.Load(t)
		if !ok {
			can, _ = recursiveTypes.LoadOrStore(t, typeCanRecurse(t))
		}
		if !can.(bool) {
			return false
		}
	}
	if value.Kind() == reflect.Pointer {
		value = pointee(value)
	}
	return path.holdsValue(value)
}

// callMethodOf reports whether fmt has a value of type t print itself.
func (rules fmtRules) callMethodOf(t reflect.Type) bool {
	return rules&callsFormat != 0 && t.Implements(formatterType) ||
		rules&callsText != 0 && (t.Implements(stringerType) || t.Implements(errorType)) ||
		rules&callsGoString != 0 && t.Implements(goStringerType)
}

// endAt reports whether an array, map or slice of type t leads nowhere. A map
// key holds no map or slice, but it can point to one.
func (rules fmtRules) endAt(t reflect.Type) bool {
	return planKindSupported(t.Elem().Kind()) &&
		(rules&followsPointers == 0 || t.Kind() != reflect.Map || planKindSupported(t.Key().Kind()))
}

// pointee returns what v points to if fmt shows that, and not the address.
func pointee(v reflect.Value) reflect.Value {
	switch v.Type().Elem().Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.Struct:
		return v.Elem()
	}
	return reflect.Value{}
}

// typeCanRecurse reports whether a value of type t can contain itself in a way
// that %v follows. A pointer counts at the top only, because fmt prints a
// nested one as an address.
func typeCanRecurse(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
		if t.Kind() == reflect.Interface {
			return false // printed as an address as well
		}
	}
	return holdsItself(t, nil)
}

// holdsItself reports whether t reaches an interface, which can hold anything,
// or one of the map and slice types it is within, as in type tree []tree.
func holdsItself(t reflect.Type, within []reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Struct:
		for i := range t.NumField() {
			if holdsItself(t.Field(i).Type, within) {
				return true
			}
		}
	case reflect.Array, reflect.Map, reflect.Slice:
		return slices.Contains(within, t) || holdsItself(t.Elem(), append(within, t))
	}
	return false
}

// container identifies a map or a slice.
type container struct {
	typ reflect.Type
	ptr unsafe.Pointer
	len int
}

// fmtPath stands for the maps and slices that enclose a value. Comparing each
// of them with all the others would take time quadratic in the depth, so it
// keeps one: the last whose depth is a power of two. A path that goes round
// passes that one again as soon as the depth exceeds the length of the loop,
// which is Brent's way to find a cycle.
type fmtPath struct {
	rules fmtRules
	depth int
	mark  container
}

// enter returns the path inside c. It reports false when c is enclosed by
// itself or nests too deep.
func (path fmtPath) enter(c container) (fmtPath, bool) {
	if c == path.mark {
		return path, false
	}
	path.depth++
	if path.depth&(path.depth-1) == 0 {
		path.mark = c
	}
	return path, path.depth <= maxFmtDepth
}

var (
	anyMapType   = reflect.TypeFor[map[string]any]()
	anySliceType = reflect.TypeFor[[]any]()
)

// holds reports whether v leads back to a map or slice that encloses it. The
// two types that carry most dynamic data are walked without reflection.
func (path fmtPath) holds(v any) bool {
	switch v := v.(type) {
	case nil, bool, int, float64, string:
		return false
	case map[string]any:
		inside, ok := path.enter(container{anyMapType, anyData(v), len(v)})
		if !ok {
			return true
		}
		for _, e := range v {
			if inside.holds(e) {
				return true
			}
		}
		return false
	case []any:
		inside, ok := path.enter(container{anySliceType, unsafe.Pointer(unsafe.SliceData(v)), len(v)})
		if !ok {
			return true
		}
		for _, e := range v {
			if inside.holds(e) {
				return true
			}
		}
		return false
	}
	return path.holdsValue(reflect.ValueOf(v))
}

// holdsValue is holds for any type. It follows what fmt follows.
func (path fmtPath) holdsValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Interface:
		if v.CanInterface() {
			return path.holds(v.Interface())
		}
		return path.holdsValue(v.Elem())
	case reflect.Array, reflect.Map, reflect.Slice, reflect.Struct:
	case reflect.Pointer:
		if path.rules&followsPointers == 0 {
			return false
		}
	default:
		return false
	}
	t := v.Type()
	// fmt cannot call a method on what it reached through an unexported field
	if v.CanInterface() && path.rules.callMethodOf(t) {
		return false
	}
	if t.Kind() == reflect.Pointer {
		// From here on fmt calls no methods and shows pointers as addresses, so
		// that it can end at a map or slice which it has come through before.
		return fmtPath{}.holdsValue(pointee(v))
	}
	if t.Kind() == reflect.Struct {
		for i := range v.NumField() {
			if path.holdsValue(v.Field(i)) {
				return true
			}
		}
		return false
	}
	if path.rules.endAt(t) {
		return false
	}
	if t.Kind() != reflect.Array {
		var ok bool
		if path, ok = path.enter(container{t, v.UnsafePointer(), v.Len()}); !ok {
			return true
		}
	}
	if t.Kind() == reflect.Map {
		for it := v.MapRange(); it.Next(); {
			if path.holdsValue(it.Value()) || path.rules&followsPointers != 0 && path.holdsValue(it.Key()) {
				return true
			}
		}
		return false
	}
	for i := range v.Len() {
		if path.holdsValue(v.Index(i)) {
			return true
		}
	}
	return false
}

// recursionText is logged in place of a value that contains itself.
func recursionText(v any) string { return fmt.Sprintf("!ERROR:%T contains itself", v) }

// printableArgs returns args with recursionText in place of every argument
// that fmt would not finish. The slice is copied only then.
func printableArgs(args []any) []any {
	copied := false
	for i, arg := range args {
		switch arg.(type) {
		case nil, bool, int, float64, string:
			continue // most arguments, and cheaper than the call below
		}
		if !fmtRecurses(arg) {
			continue
		}
		if !copied {
			args, copied = slices.Clone(args), true
		}
		args[i] = recursionText(arg)
	}
	return args
}

// printableFormatArgs is printableArgs for the arguments of a format. It looks
// into an argument only if fmt would: a program may log the address of a map
// while it writes to that map.
func printableFormatArgs(format string, args []any) []any {
	if !slices.ContainsFunc(args, hasInside) {
		return args
	}
	given, copied := args, false
	r := formatReader{rest: format, args: len(args)}
	for i, verb, sharp := r.next(); i >= 0; i, verb, sharp = r.next() {
		if !verbRecurses(given[i], verb, sharp) {
			continue
		}
		if !copied {
			args, copied = slices.Clone(args), true
		}
		args[i] = recursionText(given[i])
	}
	return args
}

// hasInside reports whether fmt may find a map or a slice in v.
func hasInside(v any) bool {
	t := reflect.TypeOf(v)
	if t == nil {
		return false
	}
	switch t.Kind() {
	case reflect.Array, reflect.Slice:
		return !planKindSupported(t.Elem().Kind())
	case reflect.Map, reflect.Pointer, reflect.Struct:
		return true
	}
	return false
}

// formatReader finds the verbs in a format and the argument each of them
// prints. It reads a format the way fmt does, mistakes included.
type formatReader struct {
	rest      string // of the format
	args      int    // how many there are
	arg       int    // the one that is next in line
	indexed   bool   // the last thing read was an index such as [2], which sets arg
	reordered bool   // there was an index, so that fmt does not print the arguments left over
	bad       bool   // an index is wrong, so that the verb prints no argument
}

// next returns the argument that is printed next, or -1, with its verb and
// whether that has the # flag. Arguments left over are printed with %v.
func (r *formatReader) next() (arg int, verb rune, sharp bool) {
	for {
		i := strings.IndexByte(r.rest, '%')
		if i < 0 {
			break
		}
		r.rest = r.rest[i+1:]
		sharp = r.flags()
		if r.rest == "" || r.rest[0] < 'a' || r.rest[0] > 'z' {
			r.options()
		}
		verb, size := utf8.DecodeRuneInString(r.rest)
		r.rest = r.rest[size:]
		if size == 0 || verb == '%' || r.bad || r.arg == r.args {
			r.bad = false
			continue
		}
		r.arg++
		return r.arg - 1, verb, sharp
	}
	if r.rest = ""; r.reordered || r.arg == r.args {
		return -1, 0, false
	}
	r.arg++
	return r.arg - 1, 'v', false
}

// flags reads the flags and reports whether # is one of them.
func (r *formatReader) flags() (sharp bool) {
	for i := range len(r.rest) {
		switch r.rest[i] {
		case '#':
			sharp = true
		case '0', '+', '-', ' ':
		default:
			r.rest = r.rest[i:]
			return sharp
		}
	}
	r.rest = ""
	return sharp
}

// options reads what stands between the flags and the verb.
func (r *formatReader) options() {
	r.index()
	if r.size() && r.indexed {
		r.bad = true // %[1]5d
	}
	if len(r.rest) > 1 && r.rest[0] == '.' {
		r.rest, r.bad = r.rest[1:], r.bad || r.indexed // %[1].5d
		r.index()
		r.size()
	}
	if !r.indexed {
		r.index()
	}
	r.indexed = false
}

// index reads an index such as [2], if there is one.
func (r *formatReader) index() {
	r.indexed = false
	if !strings.HasPrefix(r.rest, "[") {
		return
	}
	number, rest, closed := strings.Cut(r.rest[1:], "]")
	if !closed {
		rest = r.rest[1:]
	}
	n, err := strconv.ParseUint(number, 10, 32)
	r.rest, r.reordered, r.indexed = rest, true, closed && err == nil
	if !r.indexed || n < 1 || n > uint64(r.args) {
		r.bad = true
		return
	}
	r.arg = int(n) - 1
}

// size reads a width or a precision and reports whether it has digits. A *
// takes it from the next argument.
func (r *formatReader) size() bool {
	if strings.HasPrefix(r.rest, "*") {
		r.rest, r.indexed = r.rest[1:], false
		r.arg = min(r.arg+1, r.args)
		return false
	}
	n := 0
	for n < len(r.rest) && '0' <= r.rest[n] && r.rest[n] <= '9' {
		n++
	}
	r.rest = r.rest[n:]
	return n > 0
}
