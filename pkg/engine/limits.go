/*
Copyright The Helm Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"helm.sh/helm/v4/pkg/chart/common"
)

// ErrLimitExceeded is returned, wrapped, when a render goes over one of its Limits.
var ErrLimitExceeded = errors.New("render limit exceeded")

// Limits bounds the memory and CPU a single render may use, so that a chart
// cannot exhaust the process that renders it. A zero field means no limit.
//
// Time is bounded by the context passed to RenderWithContext and by Timeout:
// execution checks the context at every template node, before every function
// call, and inside the functions whose time grows faster than their input.
type Limits struct {
	// MaxValueBytes is the largest string, list or map that a single template
	// function may return, and the largest expanded size of a value that is
	// printed or serialized. Functions whose result size follows from their
	// arguments (until, repeat, indent, replace, ...) are refused before they
	// allocate.
	MaxValueBytes int64
	// MaxRenderBytes is the total size of all function results, parse trees
	// and output of one render, including include and tpl.
	MaxRenderBytes int64
	// MaxComparisons is the number of element comparisons a single call of
	// uniq, without or has may make.
	MaxComparisons int64
	// MaxValueDepth is the deepest nesting of a value that is printed or
	// serialized.
	MaxValueDepth int
	// MaxOutputBytes is the total output of one render, including include and tpl.
	MaxOutputBytes int64
	// Timeout ends the render if it runs longer, in addition to any deadline
	// of the context passed in.
	Timeout time.Duration
}

// DefaultLimits returns limits that leave ample room for real charts. Across
// 23 widely used charts (gitlab, kube-prometheus-stack, airflow, mimir, ...)
// the largest function result was 1.7 MiB and the largest render total
// 34 MiB, including parse trees.
func DefaultLimits() Limits {
	return Limits{
		MaxValueBytes:  16 << 20,
		MaxRenderBytes: 256 << 20,
		MaxComparisons: 10_000_000,
		MaxValueDepth:  1000,
		MaxOutputBytes: 32 << 20,
		Timeout:        time.Minute,
	}
}

// budget tracks one render against its Limits.
type budget struct {
	ctx     context.Context
	l       Limits
	used    int64
	output  int64
	limited bool

	// regexps caches compiled patterns for the render: sprig compiles the
	// pattern on every call, and charts call the same few patterns often.
	regexps map[string]*compiledRegexp

	// stack is reused by the walkers of this render.
	stack []uintptr

	// Experiment only: the largest function result and expanded value seen.
	maxValue, maxExpanded int64
}

// StatsHook is an experiment-only hook that receives the totals of each render.
var StatsHook func(used, maxValue, maxExpanded int64)

// crashDepth bounds the nesting of printed and serialized values even without
// Limits: fmt and the encoders recurse once per level, and a template can
// build values nested deeply enough to overflow the stack, which kills the
// process instead of failing the render.
const crashDepth = 10_000

func newBudget(l *Limits) *budget {
	if l == nil {
		return &budget{l: Limits{MaxValueDepth: crashDepth}}
	}
	b := &budget{l: *l, limited: true}
	if b.l.MaxValueDepth <= 0 || b.l.MaxValueDepth > crashDepth {
		b.l.MaxValueDepth = crashDepth
	}
	return b
}

// writer returns w, charging what is written to it when limits are set.
func (b *budget) writer(w io.Writer) io.Writer {
	if !b.limited || (b.l.MaxRenderBytes <= 0 && b.l.MaxOutputBytes <= 0) {
		return w
	}
	return budgetWriter{w: w, b: b}
}

func (b *budget) errorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrLimitExceeded, fmt.Sprintf(format, args...))
}

// charge adds n bytes to the render total.
func (b *budget) charge(what string, n int64) error {
	b.used += n
	if b.l.MaxRenderBytes > 0 && b.used > b.l.MaxRenderBytes {
		return b.errorf("%s: render produced more than %d bytes", what, b.l.MaxRenderBytes)
	}
	return nil
}

// size refuses a value of n bytes.
func (b *budget) size(what string, n int64) error {
	if b.l.MaxValueBytes > 0 && (n < 0 || n > b.l.MaxValueBytes) {
		return b.errorf("%s would build %d bytes, limit is %d", what, n, b.l.MaxValueBytes)
	}
	return nil
}

// mul returns a*b, or -1 if it overflows or either is negative.
func mul(a, b int64) int64 {
	if a < 0 || b < 0 {
		return -1
	}
	if a != 0 && b > (1<<62)/a {
		return -1
	}
	return a * b
}

// budgetWriter charges everything written through it.
type budgetWriter struct {
	w io.Writer
	b *budget
}

func (w budgetWriter) Write(p []byte) (int, error) {
	w.b.output += int64(len(p))
	if m := w.b.l.MaxOutputBytes; m > 0 && w.b.output > m {
		return 0, w.b.errorf("output is larger than %d bytes", m)
	}
	// strings.Builder doubles its buffer as it grows, so the memory held is
	// up to twice what was written.
	if err := w.b.charge("output", 2*int64(len(p))); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

// valueSize is the shallow size of a function result.
func valueSize(v reflect.Value) int64 {
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return 0
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.String:
		return int64(v.Len())
	case reflect.Slice:
		return 24 + int64(v.Cap())*int64(max(v.Type().Elem().Size(), 1))
	case reflect.Array:
		return int64(v.Len()) * int64(max(v.Type().Elem().Size(), 1))
	case reflect.Map:
		return mapSize(v.Len(), v.Type())
	}
	return 0
}

// mapSize approximates the memory of a Go map: slots come in groups of
// eight, kept at most 7/8 full, each slot holding a key, a value and a
// control byte, plus the map header.
func mapSize(n int, t reflect.Type) int64 {
	slots := (int64(max(n, 1))*8/7 + 7) / 8 * 8
	return 48 + slots*int64(t.Key().Size()+t.Elem().Size()+1)
}

var errValueCyclic = errors.New("value references itself")

// expandWalker walks a value the way fmt and the encoders do, charging one
// per value plus the printed length of strings and numbers, and once per
// reference to a shared value. It refuses cycles, which would recurse
// forever, and nesting deeper than MaxValueDepth.
type expandWalker struct {
	b     *budget
	left  int64
	stack []uintptr // maps and slices on the current path
}

func (b *budget) newWalker() expandWalker {
	w := expandWalker{b: b, left: b.l.MaxValueBytes, stack: b.stack[:0]}
	if !b.limited || w.left <= 0 {
		w.left = 1 << 62
	}
	return w
}

func (w *expandWalker) used() int64 {
	if !w.b.limited || w.b.l.MaxValueBytes <= 0 {
		return (1 << 62) - w.left
	}
	return w.b.l.MaxValueBytes - w.left
}

func (w *expandWalker) take(n int64) error {
	w.left -= n
	if w.left < 0 {
		return fmt.Errorf("value expands to more than %d bytes", w.b.l.MaxValueBytes)
	}
	return nil
}

func (w *expandWalker) push(p uintptr, depth int) error {
	if d := w.b.l.MaxValueDepth; d > 0 && depth > d {
		return fmt.Errorf("value is nested deeper than %d", d)
	}
	for _, q := range w.stack {
		if q == p {
			return errValueCyclic
		}
	}
	w.stack = append(w.stack, p)
	return nil
}

func (w *expandWalker) pop() { w.stack = w.stack[:len(w.stack)-1] }

// walkAny handles the types template values have in practice without
// reflection, and falls back to walk for the rest.
func (w *expandWalker) walkAny(v any, depth int) error {
	switch x := v.(type) {
	case nil:
		return w.take(1)
	case string:
		return w.take(1 + int64(len(x)))
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return w.take(25) // A list of numbers prints far more than one byte per element
	case map[string]any:
		return w.walkMap(x, depth)
	case common.Values:
		return w.walkMap(x, depth)
	case []any:
		if x == nil {
			return w.take(1)
		}
		if err := w.push(reflect.ValueOf(x).Pointer()^uintptr(len(x)), depth); err != nil {
			return err
		}
		defer w.pop()
		if err := w.take(1); err != nil {
			return err
		}
		for _, e := range x {
			if err := w.walkAny(e, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return w.walk(reflect.ValueOf(v), depth)
}

func (w *expandWalker) walkMap(m map[string]any, depth int) error {
	if m == nil {
		return w.take(1)
	}
	if err := w.push(reflect.ValueOf(m).Pointer(), depth); err != nil {
		return err
	}
	defer w.pop()
	if err := w.take(1); err != nil {
		return err
	}
	for k, e := range m {
		if err := w.take(1 + int64(len(k))); err != nil {
			return err
		}
		if err := w.walkAny(e, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (w *expandWalker) walk(v reflect.Value, depth int) error {
	for v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	if v.IsValid() && v.CanInterface() {
		switch v.Kind() {
		case reflect.Map, reflect.Slice:
			if t := v.Type(); t == mapStringAny || t == sliceAny || t == valuesType {
				return w.walkAny(v.Interface(), depth)
			}
		}
	}
	if err := w.take(1); err != nil {
		return err
	}
	switch v.Kind() {
	case reflect.String:
		return w.take(int64(v.Len()))
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return w.take(24)
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if v.IsNil() {
			return nil
		}
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return w.take(int64(v.Len()) * 2)
		}
		p := v.Pointer()
		if v.Kind() == reflect.Slice {
			p ^= uintptr(v.Len()) // A sub-slice shares the pointer, but not the length
		}
		if err := w.push(p, depth); err != nil {
			return err
		}
		defer w.pop()
		return w.children(v, depth)
	case reflect.Array, reflect.Struct:
		if d := w.b.l.MaxValueDepth; d > 0 && depth > d {
			return fmt.Errorf("value is nested deeper than %d", d)
		}
		return w.children(v, depth)
	}
	return nil
}

var (
	mapStringAny = reflect.TypeFor[map[string]any]()
	sliceAny     = reflect.TypeFor[[]any]()
	valuesType   = reflect.TypeFor[common.Values]()
)

func (w *expandWalker) children(v reflect.Value, depth int) error {
	switch v.Kind() {
	case reflect.Pointer:
		return w.walk(v.Elem(), depth+1)
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if err := w.walk(it.Key(), depth+1); err != nil {
				return err
			}
			if err := w.walk(it.Value(), depth+1); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if err := w.walk(v.Index(i), depth+1); err != nil {
				return err
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			if err := w.walk(v.Field(i), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// scalar reports whether printing v cannot recurse.
func scalar(v any) bool {
	switch v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	}
	return false
}

// checkPrinted vets the values an action prints (the PrintCheck hook).
func (b *budget) checkPrinted(values ...any) error {
	if len(values) == 1 && scalar(values[0]) {
		if s, ok := values[0].(string); ok && b.limited {
			return b.size("print", int64(len(s)))
		}
		return nil
	}
	return b.checkExpanded("print", values...)
}

// checkExpanded refuses values that reference themselves, nest deeper than
// MaxValueDepth, or, with limits, would expand to more than MaxValueBytes
// when printed or serialized.
func (b *budget) checkExpanded(what string, values ...any) error {
	w := b.newWalker()
	defer func() { b.stack = w.stack[:0] }()
	for _, v := range values {
		if err := w.walkAny(v, 0); err != nil {
			return b.errorf("%s: %v", what, err)
		}
	}
	b.maxExpanded = max(b.maxExpanded, w.used())
	return nil
}

// checkExpandedArgs is checkExpanded for call arguments.
func (b *budget) checkExpandedArgs(what string, args []reflect.Value) (int64, error) {
	w := b.newWalker()
	defer func() { b.stack = w.stack[:0] }()
	for _, a := range args {
		var err error
		if a.CanInterface() {
			err = w.walkAny(a.Interface(), 0)
		} else {
			err = w.walk(a, 0)
		}
		if err != nil {
			return 0, b.errorf("%s: %v", what, err)
		}
	}
	n := w.used()
	b.maxExpanded = max(b.maxExpanded, n)
	return n, nil
}

// listLen returns the length of a list argument, or 0.
func listLen(v reflect.Value) int64 {
	for v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
		return int64(v.Len())
	}
	return 0
}

// countParts returns how many pieces strings.Split(s, sep) would return.
func countParts(s, sep string) int64 {
	if sep == "" {
		return int64(utf8.RuneCountInString(s))
	}
	return int64(strings.Count(s, sep)) + 1
}

// fmtWidths sums the explicit widths and precisions in a fmt format, and
// counts its verbs.
func fmtWidths(format string) (widths, verbs int64) {
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		verbs++
		num := int64(0)
		for i++; i < len(format); i++ {
			c := format[i]
			if c >= '0' && c <= '9' {
				num = min(num*10+int64(c-'0'), 1<<40)
				continue
			}
			widths += min(num, 1_000_000) // fmt refuses widths above 1e6
			num = 0
			if c == '.' || c == '[' || c == ']' || c == '*' || c == '+' || c == '-' || c == '#' || c == ' ' {
				continue
			}
			break
		}
	}
	return widths, verbs
}

// recursive are the functions, including builtins, that walk a value the way
// fmt or an encoder does. Printing a value that references itself, or one
// nested deeply enough, overflows the stack and kills the process, so these
// are checked even without Limits.
var recursive = map[string]bool{
	"print": true, "println": true, "printf": true, "html": true, "js": true, "urlquery": true,
	"toString": true, "toStrings": true, "cat": true, "quote": true, "squote": true, "sortAlpha": true, "join": true,
	"toJson": true, "mustToJson": true, "toPrettyJson": true, "mustToPrettyJson": true, "toRawJson": true, "mustToRawJson": true,
	"toPrettyRawJson": true, "mustToPrettyRawJson": true, "toYaml": true, "mustToYaml": true, "toYamlPretty": true,
	"toToml": true, "mustToToml": true, "deepCopy": true, "mustDeepCopy": true,
}

func argInt(args []reflect.Value, i int) (int64, bool) {
	if i >= len(args) {
		return 0, false
	}
	switch args[i].Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return args[i].Int(), true
	}
	return 0, false
}

func argString(args []reflect.Value, i int) (string, bool) {
	if i >= len(args) || args[i].Kind() != reflect.String {
		return "", false
	}
	return args[i].String(), true
}

// before is the CallCheck hook that runs before every template function.
// The functions whose result size follows from their arguments are refused
// before they allocate.
func (b *budget) before(name string, args []reflect.Value) error {
	if recursive[name] {
		n, err := b.checkExpandedArgs(name, args)
		if err != nil {
			return err
		}
		if !b.limited {
			return nil
		}
		switch name {
		case "printf":
			if format, ok := argString(args, 0); ok {
				widths, verbs := fmtWidths(format)
				return b.size(name, int64(len(format))+widths+mul(verbs, n))
			}
		case "join":
			if sep, ok := argString(args, 0); ok && len(args) > 1 {
				return b.size(name, n+mul(listLen(args[1]), int64(len(sep))))
			}
		}
		return nil
	}
	if !b.limited {
		return nil
	}
	switch name {
	case "until":
		if n, ok := argInt(args, 0); ok {
			return b.size(name, mul(max(n, 0), 8))
		}
	case "untilStep":
		start, ok1 := argInt(args, 0)
		stop, ok2 := argInt(args, 1)
		step, ok3 := argInt(args, 2)
		if ok1 && ok2 && ok3 && step != 0 {
			return b.size(name, mul(max((stop-start)/step, 0), 8))
		}
	case "seq":
		var p []int64
		for i := range args {
			if v, ok := argInt(args, i); ok {
				p = append(p, v)
			}
		}
		var n int64
		switch len(p) {
		case 1:
			n = p[0]
		case 2:
			n = p[1] - p[0]
		case 3:
			if p[1] != 0 {
				n = (p[2] - p[0]) / p[1]
			}
		}
		return b.size(name, mul(max(n, -n), 21))
	case "repeat":
		count, ok1 := argInt(args, 0)
		s, ok2 := argString(args, 1)
		if ok1 && ok2 {
			return b.size(name, mul(max(count, 0), int64(len(s))))
		}
	case "indent", "nindent":
		spaces, ok1 := argInt(args, 0)
		s, ok2 := argString(args, 1)
		if ok1 && ok2 {
			lines := int64(strings.Count(s, "\n")) + 2
			return b.size(name, mul(max(spaces, 0), lines)+int64(len(s)))
		}
	case "randAlphaNum", "randAlpha", "randNumeric", "randAscii":
		if n, ok := argInt(args, 0); ok {
			return b.size(name, n)
		}
	case "randBytes":
		if n, ok := argInt(args, 0); ok {
			return b.size(name, mul(max(n, 0), 2))
		}
	case "replace":
		old, ok1 := argString(args, 0)
		repl, ok2 := argString(args, 1)
		s, ok3 := argString(args, 2)
		if ok1 && ok2 && ok3 {
			n := countParts(s, old)
			if old == "" {
				n++
			}
			return b.size(name, int64(len(s))+mul(n, int64(max(len(repl)-len(old), 0))))
		}
	case "wrapWith":
		n, ok1 := argInt(args, 0)
		sep, ok2 := argString(args, 1)
		s, ok3 := argString(args, 2)
		if ok1 && ok2 && ok3 {
			return b.size(name, int64(len(s))+mul(int64(len(s))/max(n, 1)+1, int64(len(sep))))
		}
	case "split", "splitList":
		sep, ok1 := argString(args, 0)
		s, ok2 := argString(args, 1)
		if ok1 && ok2 {
			return b.size(name, mul(countParts(s, sep), 32))
		}
	case "splitn":
		sep, ok1 := argString(args, 0)
		n, ok2 := argInt(args, 1)
		s, ok3 := argString(args, 2)
		if ok1 && ok2 && ok3 {
			parts := countParts(s, sep)
			if n >= 0 {
				parts = min(parts, n)
			}
			return b.size(name, mul(parts, 64))
		}
	case "concat":
		var n int64
		for _, a := range args {
			n += listLen(a)
		}
		return b.size(name, mul(n, 16))
	}
	return nil
}

// after is the CallCheck hook that runs after every template function when
// limits are set: it holds the result to MaxValueBytes and charges it.
func (b *budget) after(name string, args []reflect.Value, result reflect.Value) error {
	var n int64
	switch name {
	case "include", "tpl":
		return nil // their output is charged by the writer
	case "set":
		// Returns the map it was given, with one more key.
		if k, ok := argString(args, 1); ok {
			n = 64 + int64(len(k))
		}
	case "unset", "get", "hasKey", "dig", "first", "last", "default", "coalesce", "ternary", "index", "slice":
		// Return their argument or part of it.
	case "fromJson", "mustFromJson", "fromJsonArray", "fromYaml", "fromYamlArray", "fromToml":
		// Decoded values take several times the size of their text.
		if s, ok := argString(args, 0); ok {
			n = 8 * int64(len(s))
		}
	case "deepCopy", "mustDeepCopy":
		w := b.newWalker()
		w.left = 1 << 62
		if len(args) > 0 && args[0].CanInterface() {
			_ = w.walkAny(args[0].Interface(), 0)
		}
		n = 2 * ((1 << 62) - w.left)
	case "merge", "mustMerge", "mergeOverwrite", "mustMergeOverwrite":
		// Return the map they were given, with the keys of the others.
		for _, a := range args[min(1, len(args)):] {
			n += valueSize(a)
		}
	default:
		n = valueSize(result)
	}
	b.maxValue = max(b.maxValue, n)
	if err := b.size(name, n); err != nil {
		return err
	}
	return b.charge(name, n)
}

// callChecks returns the CallCheck hooks for this render.
func (b *budget) callChecks() (func(string, []reflect.Value) error, func(string, []reflect.Value, reflect.Value) error) {
	if !b.limited {
		return b.before, nil
	}
	return b.before, b.after
}

// parseCost approximates the memory of parsing text: a parse tree takes
// 400-850 bytes per action (measured), and dense actions reach 80 bytes per
// byte of text. Checked before parsing, which cannot be interrupted.
func parseCost(text string) int64 {
	return 1024*int64(strings.Count(text, "{{")) + 4*int64(len(text))
}

// chargeParse charges parsing a chart file or, with perCall, a tpl string,
// which is also held to MaxValueBytes.
func (b *budget) chargeParse(what, text string, perCall bool) error {
	if !b.limited {
		return nil
	}
	n := parseCost(text)
	if perCall {
		if err := b.size(what, n); err != nil {
			return err
		}
	}
	return b.charge(what, n)
}
