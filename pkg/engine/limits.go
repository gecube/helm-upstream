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
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	template "helm.sh/helm/v4/internal/third_party/gotext"
)

// ErrLimitExceeded is returned, wrapped, when a render goes over one of its Limits.
var ErrLimitExceeded = errors.New("render limit exceeded")

// Limits bounds the memory and CPU a single render may use, so that a chart
// cannot exhaust the process that renders it. A zero field means no limit.
//
// Time is bounded by the context passed to RenderWithContext: execution checks
// it at every template node and before every function call.
type Limits struct {
	// MaxValueBytes is the largest string, list or map that a single template
	// function may return, and the largest expanded size of a value that is
	// printed or serialized. Functions whose result size follows from their
	// arguments (until, repeat, indent, replace, ...) are refused before they
	// allocate.
	MaxValueBytes int64
	// MaxRenderBytes is the total size of all function results and all output
	// of one render, including include and tpl.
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
// the largest function result was 455 KiB and the largest render total 7 MiB.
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
	l       Limits
	used    int64
	output  int64
	limited bool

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

// writer charges everything written through it.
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

type walkRef struct {
	kind reflect.Kind
	ptr  uintptr
	len  int
}

// checkExpanded refuses values that reference themselves, nest deeper than
// MaxValueDepth, or would expand to more than MaxValueBytes when printed or
// serialized. A value shared by several references is charged once per
// reference, as fmt and encoders expand it.
func (b *budget) checkExpanded(what string, values ...any) error {
	w := expandWalker{b: b, left: b.l.MaxValueBytes, path: map[walkRef]struct{}{}}
	if w.left <= 0 {
		w.left = 1 << 62
	}
	start := w.left
	for _, v := range values {
		if err := w.walk(reflect.ValueOf(v), 0); err != nil {
			return b.errorf("%s: %v", what, err)
		}
	}
	b.maxExpanded = max(b.maxExpanded, start-w.left)
	return nil
}

type expandWalker struct {
	b    *budget
	left int64
	path map[walkRef]struct{}
}

func (w *expandWalker) take(n int64) error {
	w.left -= n
	if w.left < 0 {
		return fmt.Errorf("value expands to more than %d bytes", w.b.l.MaxValueBytes)
	}
	return nil
}

func (w *expandWalker) walk(v reflect.Value, depth int) error {
	for v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	if d := w.b.l.MaxValueDepth; d > 0 && depth > d {
		return fmt.Errorf("value is nested deeper than %d", d)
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
		ref := walkRef{kind: v.Kind(), ptr: v.Pointer()}
		if v.Kind() == reflect.Slice {
			ref.len = v.Len()
		}
		if _, ok := w.path[ref]; ok {
			return errValueCyclic
		}
		w.path[ref] = struct{}{}
		defer delete(w.path, ref)
		return w.children(v, depth)
	case reflect.Array, reflect.Struct:
		return w.children(v, depth)
	}
	return nil
}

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

// listLen returns the length of a list argument, or 0.
func listLen(v any) int64 {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		return int64(rv.Len())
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

// regexMatches counts the matches of re in s without allocating per match,
// and returns their count and total length.
func regexMatches(re *regexp.Regexp, s string, limit int64) (n, total int64) {
	for pos := 0; pos <= len(s); {
		loc := re.FindStringIndex(s[pos:])
		if loc == nil {
			break
		}
		n++
		total += int64(loc[1] - loc[0])
		if limit >= 0 && n > limit {
			break
		}
		if loc[1] > loc[0] {
			pos += loc[1]
			continue
		}
		_, w := utf8.DecodeRuneInString(s[pos+loc[1]:])
		pos += loc[1] + max(w, 1)
	}
	return n, total
}

// fmtSize estimates the length of fmt.Sprintf(format, args...): the format,
// every explicit width and precision, and the expanded size of the arguments
// once per verb that uses them.
func (b *budget) fmtSize(what, format string, args []any) (int64, error) {
	if err := b.checkExpanded(what, args...); err != nil {
		return 0, err
	}
	argSize := int64(0)
	for _, a := range args {
		w := expandWalker{b: b, left: 1 << 62, path: map[walkRef]struct{}{}}
		_ = w.walk(reflect.ValueOf(a), 0)
		argSize = max(argSize, (1<<62)-w.left)
	}
	size := int64(len(format))
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		size += argSize + 1
		num := int64(0)
		for i++; i < len(format); i++ {
			c := format[i]
			if c >= '0' && c <= '9' {
				num = min(num*10+int64(c-'0'), 1<<40)
				continue
			}
			if c == '.' || c == '[' || c == ']' || c == '*' || c == '+' || c == '-' || c == '#' || c == ' ' {
				size += min(num, 1_000_000) // fmt refuses widths above 1e6
				num = 0
				continue
			}
			size += min(num, 1_000_000)
			break
		}
	}
	return size, nil
}

// guard replaces the functions whose cost follows from their arguments with
// versions that refuse oversized calls before doing the work, then wraps
// every function so that its result is charged to the render.
func (b *budget) guard(f template.FuncMap) {
	orig := maps2(f)
	if !b.limited {
		b.guardRecursive(f, orig)
		return
	}
	call := func(name string, args ...any) []reflect.Value {
		fv := reflect.ValueOf(orig[name])
		in := make([]reflect.Value, len(args))
		for i, a := range args {
			if a == nil {
				in[i] = reflect.Zero(fv.Type().In(min(i, fv.Type().NumIn()-1)))
				continue
			}
			in[i] = reflect.ValueOf(a)
		}
		return fv.Call(in)
	}
	check := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	// Size known from integer arguments.
	if _, ok := orig["until"]; ok {
		f["until"] = func(n int) []int {
			check(b.size("until", mul(int64(max(n, 0)), 8)))
			return call("until", n)[0].Interface().([]int)
		}
	}
	if _, ok := orig["untilStep"]; ok {
		f["untilStep"] = func(start, stop, step int) []int {
			if step != 0 {
				n := (int64(stop) - int64(start)) / int64(step)
				check(b.size("untilStep", mul(max(n, 0), 8)))
			}
			return call("untilStep", start, stop, step)[0].Interface().([]int)
		}
	}
	if _, ok := orig["seq"]; ok {
		f["seq"] = func(p ...int) string {
			var n int64
			switch len(p) {
			case 1:
				n = int64(p[0])
			case 2:
				n = int64(p[1]) - int64(p[0])
			case 3:
				if p[1] != 0 {
					n = (int64(p[2]) - int64(p[0])) / int64(p[1])
				}
			}
			if n < 0 {
				n = -n
			}
			check(b.size("seq", mul(n, 21)))
			in := make([]reflect.Value, len(p))
			for i := range p {
				in[i] = reflect.ValueOf(p[i])
			}
			return reflect.ValueOf(orig["seq"]).Call(in)[0].String()
		}
	}
	if _, ok := orig["repeat"]; ok {
		f["repeat"] = func(count int, s string) string {
			check(b.size("repeat", mul(int64(max(count, 0)), int64(len(s)))))
			return strings.Repeat(s, max(count, 0))
		}
	}
	for _, name := range []string{"indent", "nindent"} {
		if _, ok := orig[name]; ok {
			f[name] = func(spaces int, s string) string {
				lines := int64(strings.Count(s, "\n")) + 2
				check(b.size(name, mul(int64(max(spaces, 0)), lines)+int64(len(s))))
				return call(name, spaces, s)[0].String()
			}
		}
	}
	for _, name := range []string{"randAlphaNum", "randAlpha", "randNumeric", "randAscii"} {
		if _, ok := orig[name]; ok {
			f[name] = func(n int) string {
				check(b.size(name, int64(n)))
				return call(name, n)[0].String()
			}
		}
	}
	if _, ok := orig["randBytes"]; ok {
		f["randBytes"] = func(n int) (string, error) {
			check(b.size("randBytes", mul(int64(max(n, 0)), 2)))
			out := call("randBytes", n)
			err, _ := out[1].Interface().(error)
			return out[0].String(), err
		}
	}
	// Size is the product of two arguments.
	if _, ok := orig["replace"]; ok {
		f["replace"] = func(old, new, s string) string {
			n := countParts(s, old)
			if old == "" {
				n++
			}
			check(b.size("replace", int64(len(s))+mul(n, int64(max(len(new)-len(old), 0)))))
			return strings.ReplaceAll(s, old, new)
		}
	}
	for _, name := range []string{"regexReplaceAll", "regexReplaceAllLiteral", "mustRegexReplaceAll", "mustRegexReplaceAllLiteral"} {
		if _, ok := orig[name]; ok {
			must := strings.HasPrefix(name, "must")
			guardRe := func(regex, s, repl string) {
				re, err := regexp.Compile(regex)
				if err != nil {
					return // the original reports it
				}
				limit := int64(-1)
				if b.l.MaxValueBytes > 0 {
					limit = b.l.MaxValueBytes
				}
				n, total := regexMatches(re, s, limit)
				refs := int64(strings.Count(repl, "$"))
				check(b.size(name, int64(len(s))+mul(n, int64(len(repl)))+mul(refs, total)))
			}
			if must {
				f[name] = func(regex, s, repl string) (string, error) {
					guardRe(regex, s, repl)
					out := call(name, regex, s, repl)
					err, _ := out[1].Interface().(error)
					return out[0].String(), err
				}
			} else {
				f[name] = func(regex, s, repl string) string {
					guardRe(regex, s, repl)
					return call(name, regex, s, repl)[0].String()
				}
			}
		}
	}
	if _, ok := orig["wrapWith"]; ok {
		f["wrapWith"] = func(n int, sep, s string) string {
			check(b.size("wrapWith", int64(len(s))+mul(int64(len(s))/int64(max(n, 1))+1, int64(len(sep)))))
			return call("wrapWith", n, sep, s)[0].String()
		}
	}
	// Pieces of a string: one list element per piece.
	for _, name := range []string{"split", "splitList"} {
		if _, ok := orig[name]; ok {
			fv := reflect.ValueOf(orig[name])
			f[name] = reflect.MakeFunc(fv.Type(), func(in []reflect.Value) []reflect.Value {
				check(b.size(name, mul(countParts(in[1].String(), in[0].String()), 32)))
				return fv.Call(in)
			}).Interface()
		}
	}
	if _, ok := orig["splitn"]; ok {
		f["splitn"] = func(sep string, n int, s string) map[string]string {
			parts := countParts(s, sep)
			if n >= 0 {
				parts = min(parts, int64(n))
			}
			check(b.size("splitn", mul(parts, 64)))
			return call("splitn", sep, n, s)[0].Interface().(map[string]string)
		}
	}
	for _, name := range []string{"regexSplit", "mustRegexSplit", "regexFindAll", "mustRegexFindAll"} {
		if _, ok := orig[name]; ok {
			fv := reflect.ValueOf(orig[name])
			f[name] = reflect.MakeFunc(fv.Type(), func(in []reflect.Value) []reflect.Value {
				if re, err := regexp.Compile(in[0].String()); err == nil {
					limit := in[2].Int()
					n, _ := regexMatches(re, in[1].String(), limit)
					check(b.size(name, mul(n+1, 32)))
				}
				return fv.Call(in)
			}).Interface()
		}
	}
	// Quadratic list functions.
	for _, name := range []string{"uniq", "mustUniq"} {
		if _, ok := orig[name]; ok {
			fv := reflect.ValueOf(orig[name])
			f[name] = reflect.MakeFunc(fv.Type(), func(in []reflect.Value) []reflect.Value {
				n := listLen(in[0].Interface())
				if c := b.l.MaxComparisons; c > 0 && mul(n, n) > c {
					panic(b.errorf("%s of %d elements needs more than %d comparisons", name, n, c))
				}
				return fv.Call(in)
			}).Interface()
		}
	}
	for _, name := range []string{"without", "mustWithout"} {
		if _, ok := orig[name]; ok {
			fv := reflect.ValueOf(orig[name])
			f[name] = reflect.MakeFunc(fv.Type(), func(in []reflect.Value) []reflect.Value {
				n := listLen(in[0].Interface())
				if c := b.l.MaxComparisons; c > 0 && mul(n, int64(in[1].Len())) > c {
					panic(b.errorf("%s needs more than %d comparisons", name, c))
				}
				return fv.CallSlice(in)
			}).Interface()
		}
	}
	// Lists built from several lists.
	for _, name := range []string{"concat"} {
		if _, ok := orig[name]; ok {
			f[name] = func(lists ...any) any {
				var n int64
				for _, l := range lists {
					n += listLen(l)
				}
				check(b.size(name, mul(n, 16)))
				return call(name, lists...)[0].Interface()
			}
		}
	}
	b.guardRecursive(f, orig)
	if _, ok := orig["join"]; ok {
		f["join"] = func(sep string, v any) string {
			check(b.checkExpanded("join", v))
			check(b.size("join", mul(listLen(v), int64(len(sep)))))
			return call("join", sep, v)[0].String()
		}
	}
	f["printf"] = func(format string, args ...any) string {
		n, err := b.fmtSize("printf", format, args)
		check(err)
		check(b.size("printf", n))
		return fmt.Sprintf(format, args...)
	}
	b.chargeResults(f)
}

// guardRecursive wraps the functions that walk a value recursively: it refuses
// cycles and deep nesting, which would overflow the stack and kill the process,
// and, with limits, expansion of shared references.
func (b *budget) guardRecursive(f, orig template.FuncMap) {
	check := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	for _, name := range []string{
		"toString", "toStrings", "cat", "quote", "squote", "sortAlpha",
		"toJson", "mustToJson", "toPrettyJson", "mustToPrettyJson", "toRawJson", "mustToRawJson",
		"toPrettyRawJson", "mustToPrettyRawJson", "toYaml", "mustToYaml", "toYamlPretty",
		"toToml", "mustToToml", "deepCopy", "mustDeepCopy",
		"print", "println", "html", "js", "urlquery",
	} {
		fn, ok := orig[name]
		if !ok {
			fn, ok = builtinOverrides[name]
		}
		if !ok {
			continue
		}
		fv := reflect.ValueOf(fn)
		f[name] = reflect.MakeFunc(fv.Type(), func(in []reflect.Value) []reflect.Value {
			args := make([]any, 0, len(in))
			for i, v := range in {
				if fv.Type().IsVariadic() && i == len(in)-1 {
					for j := 0; j < v.Len(); j++ {
						args = append(args, v.Index(j).Interface())
					}
					continue
				}
				args = append(args, v.Interface())
			}
			check(b.checkExpanded(name, args...))
			if fv.Type().IsVariadic() {
				return fv.CallSlice(in)
			}
			return fv.Call(in)
		}).Interface()
	}
	if _, ok := f["printf"]; !ok {
		f["printf"] = func(format string, args ...any) string {
			check(b.checkExpanded("printf", args...))
			return fmt.Sprintf(format, args...)
		}
	}
}

// chargeResults wraps every function so that its result is checked against
// MaxValueBytes and charged to the render.
func (b *budget) chargeResults(f template.FuncMap) {
	check := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	for name, fn := range f {
		if name == "include" || name == "tpl" {
			continue // their output is charged by the writer
		}
		fv := reflect.ValueOf(fn)
		if fv.Kind() != reflect.Func || fv.Type().NumOut() == 0 {
			continue
		}
		f[name] = reflect.MakeFunc(fv.Type(), func(in []reflect.Value) []reflect.Value {
			var out []reflect.Value
			if fv.Type().IsVariadic() {
				out = fv.CallSlice(in)
			} else {
				out = fv.Call(in)
			}
			var n int64
			switch name {
			case "set":
				// Returns the map it was given, with one more key.
				n = 64 + int64(in[1].Len())
			case "unset", "get", "hasKey", "dig", "first", "last", "default", "coalesce", "ternary", "index", "slice":
				// Return their argument or part of it.
			case "fromJson", "mustFromJson", "fromJsonArray", "fromYaml", "fromYamlArray", "fromToml":
				// Decoded values take several times the size of their text.
				n = 8 * int64(in[0].Len())
			case "deepCopy", "mustDeepCopy":
				w := expandWalker{b: b, left: 1 << 62, path: map[walkRef]struct{}{}}
				_ = w.walk(in[0], 0)
				n = 2 * ((1 << 62) - w.left)
			case "merge", "mustMerge", "mergeOverwrite", "mustMergeOverwrite":
				// Return the map they were given, with the keys of the others.
				for j := 0; j < in[1].Len(); j++ {
					n += valueSize(in[1].Index(j))
				}
			default:
				n = valueSize(out[0])
			}
			b.maxValue = max(b.maxValue, n)
			check(b.size(name, n))
			check(b.charge(name, n))
			return out
		}).Interface()
	}
}

// builtinOverrides re-implements text/template builtins that print their
// arguments, so that they go through the same checks as the functions above.
var builtinOverrides = map[string]any{
	"print":    fmt.Sprint,
	"println":  fmt.Sprintln,
	"html":     template.HTMLEscaper,
	"js":       template.JSEscaper,
	"urlquery": template.URLQueryEscaper,
}

func maps2(f template.FuncMap) template.FuncMap {
	c := make(template.FuncMap, len(f))
	for k, v := range f {
		c[k] = v
	}
	return c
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
