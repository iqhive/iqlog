package iqlog

// fmt's %v follows maps, slices, arrays, structs and interfaces wherever they
// lead, unexported fields included. A value that contains itself sends it
// round until the goroutine stack overflows, which ends the process and cannot
// be recovered. The encoders ask fmtRecurses first and log a text instead.

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
	"unsafe"
)

// maxFmtDepth is how deep maps and slices may nest before a value is refused
// as if it contained itself. encoding/json gives up at the same depth.
const maxFmtDepth = 10000

var (
	formatterType  = reflect.TypeFor[fmt.Formatter]()
	stringerType   = reflect.TypeFor[fmt.Stringer]()
	goStringerType = reflect.TypeFor[fmt.GoStringer]()
	errorType      = reflect.TypeFor[error]()

	// recursiveTypes caches typeCanRecurse for the types that reach fmt.
	recursiveTypes sync.Map // reflect.Type to bool
)

// fmtRecurses reports whether formatting v with %v would not end. For most
// types the answer follows from the type and is cached; only a value of a type
// that can contain itself is examined.
func fmtRecurses(v any) bool {
	return fmtPath{}.recurses(v)
}

func (path fmtPath) recurses(v any) bool {
	t := reflect.TypeOf(v)
	if t == nil {
		return false
	}
	switch t.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice:
		if path.endsAt(t) {
			return false
		}
	case reflect.Pointer, reflect.Struct:
	default:
		return false
	}
	value := reflect.ValueOf(v)
	switch v := v.(type) {
	case map[string]any, []any:
		return path.holds(v)
	case reflect.Value:
		value = v // fmt prints what it stands for
	case fmt.Formatter, fmt.Stringer, error:
		if path.methods == fmtText || path.callsMethod(t) {
			return false
		}
	case fmt.GoStringer:
		if path.methods == fmtSyntax {
			return false
		}
	default:
		if path.pointers {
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
	depth    int32
	methods  fmtMethods
	pointers bool // a nested pointer is no use to the verb, and fmt shows what it points to
	mark     container
}

// endsAt reports whether an array, map or slice of type t leads nowhere. A map
// key holds no map or slice, but it can point to one.
func (path fmtPath) endsAt(t reflect.Type) bool {
	return planKindSupported(t.Elem().Kind()) &&
		(!path.pointers || t.Kind() != reflect.Map || planKindSupported(t.Key().Kind()))
}

// Which methods stop fmt from descending into a value depends on the verb.
type fmtMethods uint8

const (
	fmtText          fmtMethods = iota // %v, %s, %q, %x, %X
	fmtSyntax                          // %#v
	fmtFormatterOnly                   // e.g. %d
	fmtNoMethods                       // fmt's bad-verb diagnostics
)

func (path fmtPath) callsMethod(t reflect.Type) bool {
	if path.methods == fmtNoMethods {
		return false
	}
	if t.Implements(formatterType) {
		return true
	}
	switch path.methods {
	case fmtText:
		return t.Implements(stringerType) || t.Implements(errorType)
	case fmtSyntax:
		return t.Implements(goStringerType)
	}
	return false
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

// holdsValue is holds for any type. It follows what %v follows, except map
// keys, which can hold neither a map nor a slice.
func (path fmtPath) holdsValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Interface:
		if v.CanInterface() {
			return path.holds(v.Interface())
		}
		return path.holdsValue(v.Elem())
	case reflect.Array, reflect.Map, reflect.Slice, reflect.Struct:
	case reflect.Pointer:
		if !path.pointers {
			return false
		}
	default:
		return false
	}
	t := v.Type()
	// fmt cannot call a method on what it reached through an unexported field
	if v.CanInterface() && path.callsMethod(t) {
		return false
	}
	if t.Kind() == reflect.Pointer {
		// From here on fmt calls no methods and shows pointers as addresses, so
		// that it can end at a map or slice which it has come through before.
		return fmtPath{methods: fmtNoMethods}.holdsValue(pointee(v))
	}
	if t.Kind() == reflect.Struct {
		for i := range v.NumField() {
			if path.holdsValue(v.Field(i)) {
				return true
			}
		}
		return false
	}
	if path.endsAt(t) {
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
			if path.holdsValue(it.Value()) || path.pointers && path.holdsValue(it.Key()) {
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
