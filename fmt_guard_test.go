package iqlog

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
)

// loopHidden, loopTagged and loopMasked hold a value where encoding/json does
// not look and fmt does.
type (
	loopHidden struct {
		Name     string
		registry map[string]any
	}
	loopTagged struct {
		Name string
		Deps map[string]any `json:"-"`
	}
	loopMasked struct{ deps []any }
	// loopTree needs no interface to contain itself.
	loopTree []loopTree
	// loopText prints itself, so fmt does not look inside.
	loopText   struct{ V any }
	loopSyntax struct{ V any }
	loopFormat struct{ V any }
)

func (loopMasked) MarshalJSON() ([]byte, error) { return []byte(`"masked"`), nil }
func (loopText) String() string                 { return "text" }
func (loopSyntax) GoString() string             { return "syntax" }
func (loopFormat) Format(s fmt.State, _ rune)   { fmt.Fprint(s, "format") }

func loops() (map[string]any, []any, loopTree) {
	m := map[string]any{"n": 1}
	m["self"] = m
	s := []any{1, nil}
	s[1] = s
	tree := loopTree{nil}
	tree[0] = tree
	return m, s, tree
}

// A value can be safe for one verb and recursive for another. Check the
// operands before calling fmt so a missed cycle here fails without a crash.
func TestFormattedCyclesByVerb(t *testing.T) {
	m, s, _ := loops()
	for _, tc := range []struct {
		format  string
		args    []any
		replace int // index of the recursive operand, or -1
	}{
		{"%T %p %p", []any{m, m, s}, -1},
		{"%[2]T %[2]p", []any{m, s}, -1},
		{"%% %[3]*.[2]*[1]v", []any{m, 80, 3}, 0},
		{"%*.*s %v", []any{4, 2, "ok", s}, 3},
		{"extra", []any{m}, 0},
		{"%999999999T", []any{m}, 0},
		{"%.999999999T", []any{m}, 0},
		{"%v %s %q", []any{loopText{m}, errLoop{s}, []any{loopText{m}}}, -1},
		{"%#v", []any{loopText{m}}, 0},
		{"%#v", []any{[]any{loopText{m}}}, 0},
		{"%#v", []any{loopSyntax{m}}, -1},
		{"%v", []any{loopSyntax{m}}, 0},
		{"%d", []any{loopText{m}}, 0},
		{"%w", []any{errLoop{m}}, 0},
		{"%p", []any{loopText{m}}, 0},
	} {
		want := append([]any(nil), tc.args...)
		if tc.replace >= 0 {
			want[tc.replace] = recursionText(tc.args[tc.replace])
		}
		got := printableFormatArgs(tc.format, tc.args)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q guarded the wrong arguments", tc.format)
			continue
		}
		if tc.replace >= 0 && reflect.TypeOf(tc.args[tc.replace]).Kind() == reflect.String {
			t.Errorf("%q changed the caller's arguments", tc.format)
		}
		if text := string(appendFormatted(nil, tc.format, tc.args)); text != fmt.Sprintf(tc.format, want...) {
			t.Errorf("%q produced %q", tc.format, text)
		}
	}
}

// Which values fmt would not finish depends on the verb: %d calls no String
// method, %p does not look inside a map, and %s follows a nested pointer to
// complain about it. What fmt does finish has to come out as fmt prints it. A
// verb that the guard misses ends the test process.
func TestFormattedValueContainingItself(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(32 << 20))
	verbs := strings.Fields("%v %+v %#v %s %q %x %X %b %d %o %t %c %U %e %w %z %T %p %8.3v %[1]v")
	const text = " %v %+v %s %q %x %X %8.3v %[1]v " // the verbs that ask for an Error or String method
	m, s, tree := loops()
	back := []*errLoop{{nil}}
	back[0].v = back // a verb that follows the pointer goes on as %v, which does not
	for name, tc := range map[string]struct {
		v    any
		ends string // the verbs that fmt finishes
	}{
		"map":                     {m, " %T %p "},
		"slice":                   {s, " %T %p "},
		"tree":                    {tree, " %T %p "},
		"struct":                  {loopHidden{"", m}, " %T "},
		"pointer to struct":       {&loopHidden{"", m}, " %T %p "},
		"reflect.Value":           {reflect.ValueOf(m), " %T "},
		"Stringer":                {loopText{m}, text + "%T "},
		"pointer to Stringer":     {&loopText{m}, text + "%T %p "},
		"error":                   {&errLoop{m}, text + "%T %p "},
		"reflect.Value, Stringer": {reflect.ValueOf(loopText{m}), text + "%T "},
		"GoStringer":              {loopSyntax{m}, " %#v %T "},
		"Formatter":               {loopFormat{m}, text + "%#v %b %d %o %t %c %U %e %z %T "},
		"holds a Stringer":        {[]any{loopText{m}}, text + "%T %p "},
		"holds an error":          {[]error{&errLoop{m}}, text + "%#v %b %d %o %w %T %p "},
		"holds a pointer":         {[]*loopHidden{{"", m}}, " %v %+v %#v %x %X %b %d %o %w %T %p %8.3v %[1]v "},
		"points back":             {back, " " + strings.Join(verbs, " ") + " "},
		"keyed by a pointer":      {map[*loopHidden]int{{"", m}: 1}, " %v %+v %#v %x %X %b %d %o %w %T %p %8.3v %[1]v "},
	} {
		for _, verb := range verbs {
			arg := tc.v
			if !strings.Contains(tc.ends, " "+verb+" ") {
				arg = recursionText(tc.v)
			}
			want := fmt.Sprintf("at "+verb, arg)
			if got := string(appendFormatted(nil, "at "+verb, []any{tc.v})); got != want {
				t.Errorf("%s with %s: %q, want %q", name, verb, got, want)
			}
		}
	}
}

type liveValue struct{ m map[string]any }

// liveText prints itself without a look at what changes.
type liveText struct{ liveValue }

func (*liveText) String() string { return "text" }

// A program may log the address or the type of a value that it is changing, and
// a value whose method takes the lock. fmt does not look inside any of them,
// so the guard must not either. The race detector tells if it does.
func TestFormatLeavesValuesInUseAlone(t *testing.T) {
	v := &liveText{liveValue{map[string]any{}}}
	for _, tc := range []struct {
		format string
		args   []any
	}{
		{"%p", []any{&v.liveValue}},
		{"%p", []any{v.m}},
		{"%T", []any{&v.liveValue}},
		{"%T", []any{v.m}},
		{"%[1]T at %[1]p", []any{&v.liveValue}},
		{"%v %8p %v", []any{1.5, &v.liveValue, 1.5}},
		{"%*d %p", []any{5, 1, &v.liveValue}},
		{"%[2]v", []any{&v.liveValue, 1.5}},
		{"%v %+v %s %q %x", []any{v, v, v, v, v}},
		{"%v %+v %s %q %x", []any{[]any{v}, []any{v}, []any{v}, []any{v}, []any{v}}},
		{"%v %+v %#v %x %d", []any{[]any{&v.liveValue}, []any{&v.liveValue}, []any{&v.liveValue}, []any{&v.liveValue}, []any{&v.liveValue}}},
	} {
		written := make(chan struct{})
		go func() {
			v.m["k"] = 1
			close(written)
		}()
		got := string(appendFormatted(nil, tc.format, tc.args))
		<-written
		if want := fmt.Sprintf(tc.format, tc.args...); got != want {
			t.Errorf("%s: %q, want %q", tc.format, got, want)
		}
	}
}

// verbRecorder is told the verbs that fmt asks it to print itself with.
type verbRecorder func(verb string)

func (r verbRecorder) Format(s fmt.State, verb rune) {
	if verb == 'v' && s.Flag('#') {
		r("#v")
		return
	}
	r(string(verb))
}

// The guard judges an argument by its verb, so it has to match the two the way
// fmt does. fmt finishes each of these values with other verbs, so the ones
// that are replaced show which verb the guard has matched them with.
func TestFormatReaderMatchesFmt(t *testing.T) {
	directives := []string{"text", "%%", "%v", "%+v", "%#v", "% x", "%s", "%5d", "%-5.2f", "%05.f", "%T", "%p", "%é", "%", "100%",
		"%*d", "%.*f", "%*.*f", "%[1]v", "%#[2]v", "%[3]s", "%[2]*d", "%[3]*.[2]*[1]f", "%.[2]*d", "%5[2]d", "%[9]v", "%[0]v", "%[x]v", "%[1",
		"%[1]5d", "%[1].5d", "%.[1]5d", "%[1][2]d", "%[2]#v", "50% 5 ", "%5.", "%**d"}
	m, _, _ := loops()
	values := []struct {
		v    any
		ends string // the verbs that fmt finishes
	}{{m, ""}, {&loopText{m}, " v s q x X "}, {&loopSyntax{m}, " #v "}}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		format := ""
		for range rng.IntN(6) {
			format += directives[rng.IntN(len(directives))]
		}
		args := make([]any, rng.IntN(5))
		recorders, want := make([]any, len(args)), make([]bool, len(args))
		for i := range args {
			value := values[rng.IntN(len(values))]
			args[i] = value.v
			recorders[i] = verbRecorder(func(verb string) {
				want[i] = want[i] || !strings.Contains(value.ends, " "+verb+" ")
			})
		}
		_ = fmt.Sprintf(format, recorders...)
		for i, arg := range printableFormatArgs(format, args) {
			if _, replaced := arg.(string); replaced != want[i] {
				t.Fatalf("%q: argument %d of %d, %T: replaced %t, want %t", format, i+1, len(args), args[i], replaced, want[i])
			}
		}
	}
}

// Logging a value that contains itself costs the record that value, not the
// process its life: fmt would follow it until the stack overflows, and no
// recover catches that.
func TestValueContainingItselfIsLogged(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(32 << 20)) // a regression fails early
	m, s, tree := loops()
	args := []any{m, s, tree, loopHidden{"api", m}, &loopTagged{"api", m}, loopMasked{s}}
	calls := map[string]func(*Logger, any){
		"Any":        func(l *Logger, v any) { l.InfoEvent().Any("v", v).Msg("alive") },
		"WithFields": func(l *Logger, v any) { l.WithFields(map[string]any{"v": v}).Info("alive") },
		"slog":       func(l *Logger, v any) { slog.New(l.SlogHandler()).Info("alive", "v", v) },
		"slog With":  func(l *Logger, v any) { slog.New(l.SlogHandler()).With("v", v).Info("alive") },
		"Info":       func(l *Logger, v any) { l.Info("alive", v) },
		"Infof":      func(l *Logger, v any) { l.Infof("alive %v", v) },
		"Msgf":       func(l *Logger, v any) { l.InfoEvent().Msgf("alive %d: %+[2]v", 1, v) },
		"Msgs":       func(l *Logger, v any) { l.InfoEvent().Msgs("alive", v) },
		"Infoln":     func(l *Logger, v any) { l.Infoln("alive", v) },
		"Print":      func(l *Logger, v any) { l.Print("alive", v) },
		"Println":    func(l *Logger, v any) { l.Println("alive", v) },
		"Logln":      func(l *Logger, v any) { l.Logln(LevelInfo, "alive", v) },
		"PanicEvent": func(l *Logger, v any) {
			defer func() { _ = recover() }()
			l.PanicEvent().Msgs("alive", v)
		},
		"Panicf": func(l *Logger, v any) {
			defer func() {
				if got, want := recover(), "alive "+recursionText(v); got != want {
					t.Errorf("panic = %v, want %q", got, want)
				}
			}()
			l.Panicf("alive %v", v)
		},
	}
	for name, call := range calls {
		for _, arg := range args {
			for _, format := range []Format{FormatConsole, FormatJSON} {
				buf := &syncBuffer{}
				call(MustNew(Config{Format: format, Writer: buf}), arg)
				out := buf.String()
				if strings.Count(out, "\n") != 1 || !strings.Contains(out, "alive") {
					t.Errorf("%s of a %T, format %d: %q", name, arg, format, out)
				}
				if format == FormatJSON && !json.Valid([]byte(out)) {
					t.Errorf("%s of a %T: invalid JSON %q", name, arg, out)
				}
				if format == FormatConsole && !strings.Contains(out, "!ERROR:") {
					t.Errorf("%s of a %T does not say that the value is left out: %q", name, arg, out)
				}
			}
		}
	}
}

// Only a value that fmt would not finish may be left out. Every other value is
// handed to fmt here, which ends the test process if the guard missed one.
func TestFmtRecursesIsExact(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(64 << 20))
	m, s, tree := loops()
	shared := []any{1, "x"}
	view := []any{1, nil}
	view[1] = view[:1]
	array := [1]any{}
	array[0] = array[:]
	type node struct {
		Next *node
		V    any
	}
	ring := &node{}
	ring.Next, ring.V = ring, ring
	long := []any{nil}
	last := long
	for range 3000 {
		next := []any{nil}
		last[0] = next
		last = next
	}
	last[0] = long
	nested := func(depth int) any {
		var v any
		for range depth {
			v = []any{v}
		}
		return v
	}
	inInterface := any(m)
	for name, tc := range map[string]struct {
		v    any
		want bool
	}{
		"nil":                        {nil, false},
		"scalar":                     {1, false},
		"string slice":               {[]string{"a"}, false},
		"nil map":                    {map[string]any(nil), false},
		"nil slice":                  {[]any(nil), false},
		"nil struct pointer":         {(*loopHidden)(nil), false},
		"slice held twice":           {[]any{shared, shared}, false},
		"map holding a slice twice":  {map[string]any{"a": shared, "b": shared}, false},
		"shorter view of itself":     {view, false},
		"pointer ring":               {ring, false},
		"pointer ring by value":      {*ring, false},
		"pointer to an interface":    {&inInterface, false},
		"prints itself":              {loopText{m}, false},
		"holds one printing itself":  {[]any{loopText{m}}, false},
		"error holding a loop":       {fmt.Errorf("%w", errLoop{m}), false},
		"empty tree":                 {loopTree{nil, loopTree{}}, false},
		"deep":                       {nested(maxFmtDepth), false},
		"map":                        {m, true},
		"long way round":             {long, true},
		"slice":                      {s, true},
		"tree":                       {tree, true},
		"array":                      {array, true},
		"pointer to map":             {&m, true},
		"unexported field":           {loopHidden{"", m}, true},
		"pointer to struct":          {&loopTagged{"", m}, true},
		"inside other values":        {[]any{1, map[string][1]any{"k": {s}}}, true},
		"unexported printing itself": {struct{ v loopText }{loopText{m}}, true},
		"too deep":                   {nested(maxFmtDepth + 1), true},
		"reflect.Value":              {reflect.ValueOf(m), true},
		"reflect.Value of a pointer": {reflect.ValueOf(&loopHidden{"", m}), true},
		"zero reflect.Value":         {reflect.Value{}, false},
		"holds a reflect.Value":      {[]any{reflect.ValueOf(m)}, false},
	} {
		if got := fmtRecurses(tc.v); got != tc.want {
			t.Errorf("%s: fmtRecurses = %v, want %v", name, got, tc.want)
			continue
		}
		if !tc.want {
			_ = fmt.Sprintf("%v", tc.v)
		}
	}
}

type errLoop struct{ v any }

func (errLoop) Error() string { return "loop" }

// Random graphs of maps, slices and structs find shapes the table does not.
// The reference answer comes from a walk that remembers nothing and gives up
// at a depth no graph this small reaches without going round.
func TestFmtRecursesOnRandomGraphs(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(64 << 20))
	type holder struct {
		Open   any
		hidden any
	}
	var endless func(v any, depth int) bool
	endless = func(v any, depth int) bool {
		if depth > 40 {
			return true
		}
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				if endless(e, depth+1) {
					return true
				}
			}
		case map[int]any:
			for _, e := range v {
				if endless(e, depth+1) {
					return true
				}
			}
		case holder:
			return endless(v.Open, depth+1) || endless(v.hidden, depth+1)
		}
		return false
	}
	rng := rand.New(rand.NewPCG(1, 2))
	counts := map[bool]int{}
	for range 3000 {
		// the containers exist first, so that edges can lead anywhere
		nodes := make([]any, 2+rng.IntN(6))
		for i := range nodes {
			if rng.IntN(2) == 0 {
				nodes[i] = make([]any, 1+rng.IntN(2))
			} else {
				nodes[i] = map[int]any{}
			}
		}
		edge := func() any {
			target := nodes[rng.IntN(len(nodes))]
			switch rng.IntN(6) {
			case 0:
				return rng.IntN(100)
			case 1:
				return "leaf"
			case 2:
				return holder{Open: target}
			case 3:
				return holder{hidden: target}
			case 4:
				return &holder{Open: target} // printed as an address
			}
			return target
		}
		for _, n := range nodes {
			switch n := n.(type) {
			case []any:
				for i := range n {
					n[i] = edge()
				}
			case map[int]any:
				for i := range rng.IntN(3) {
					n[i] = edge()
				}
			}
		}
		want := endless(nodes[0], 0)
		counts[want]++
		if got := fmtRecurses(nodes[0]); got != want {
			t.Fatalf("fmtRecurses = %v, want %v", got, want)
		}
		if !want {
			_ = fmt.Sprintf("%v", nodes[0])
		}
	}
	if counts[true] < 300 || counts[false] < 300 {
		t.Errorf("the graphs are too one-sided to prove much: %v", counts)
	}
}

// The guard runs for every argument of a message, so for a type that cannot
// contain itself it has to be free of allocations.
func TestFmtRecursesDoesNotAllocate(t *testing.T) {
	values := []any{1, "s", []string{"a"}, struct{ A, B int }{1, 2}, &loopHidden{}, fmt.Errorf("e"), map[string]int{"a": 1}}
	if n := testing.AllocsPerRun(100, func() {
		for _, v := range values {
			fmtRecurses(v)
		}
	}); n > 0 && !raceEnabled {
		t.Errorf("fmtRecurses allocated %.0f times", n)
	}
}
