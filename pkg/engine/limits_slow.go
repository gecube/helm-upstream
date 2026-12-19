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
	"fmt"
	"reflect"
	"regexp"
	"regexp/syntax"
	"strings"

	template "helm.sh/helm/v4/internal/third_party/gotext"
)

// Template execution checks the context only between nodes and function
// calls, so a single call that runs for long cannot be interrupted. These
// are the sprig functions whose time grows faster than their input: the
// regular expression functions that find every match (each search may scan
// to the end of the string, so the total is quadratic) and the list
// functions that compare elements pairwise. They are replaced with versions
// that behave the same but check the context as they go.

var (
	// regexSearchCost bounds len(s) × program size for one search, which
	// cannot be interrupted: about a second in the worst case.
	regexSearchCost int64 = 2_000_000_000
	// regexQuickCost is the len(s)² × program size below which finding every
	// match cannot take long, so the functions run unchanged.
	regexQuickCost int64 = 100_000_000
)

// regexProgSize returns the number of instructions of the compiled pattern,
// or -1 if it does not compile (the original function reports that).
func regexProgSize(pattern string) int64 {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return -1
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return -1
	}
	return int64(len(prog.Inst))
}

type stopMatches struct{ err error }

// eachMatch calls fn for every match of re in s, in the order and with the
// rules of the Regexp *All* methods, and stops after limit matches if limit
// is not negative. It checks the context between matches. It returns the
// result of re.ReplaceAllStringFunc(s, fn) when all matches were visited.
func (b *budget) eachMatch(re *regexp.Regexp, s string, limit int, fn func(m string) (string, error)) (out string, complete bool) {
	defer func() {
		if r := recover(); r != nil {
			st, ok := r.(stopMatches)
			if !ok {
				panic(r)
			}
			if st.err != nil {
				panic(st.err)
			}
			complete = false
		}
	}()
	count := 0
	out = re.ReplaceAllStringFunc(s, func(m string) string {
		if err := b.ctx.Err(); err != nil {
			panic(stopMatches{err})
		}
		if limit >= 0 && count >= limit {
			panic(stopMatches{})
		}
		count++
		r, err := fn(m)
		if err != nil {
			panic(stopMatches{err})
		}
		return r
	})
	return out, true
}

// regexNeedsCare reports whether finding every match of pattern in s may
// take long or build a large result, and refuses a single search that would
// take too long.
func (b *budget) regexNeedsCare(name, pattern, s string, worstOut int64) bool {
	m := regexProgSize(pattern)
	if m < 0 {
		return false
	}
	n := int64(len(s))
	if c := mul(n, m); b.limited && (c < 0 || c > regexSearchCost) {
		panic(b.errorf("%s: a %d-byte string with a %d-instruction pattern is too slow to search", name, n, m))
	}
	quick := mul(mul(n, n), m)
	return quick < 0 || quick > regexQuickCost || (b.l.MaxValueBytes > 0 && worstOut > b.l.MaxValueBytes)
}

// guardSlow installs the cooperative versions. They are used with or
// without Limits: they only add cancellation, and with Limits, size checks.
func (b *budget) guardSlow(f, orig template.FuncMap) {
	for _, name := range []string{"regexReplaceAll", "mustRegexReplaceAll", "regexReplaceAllLiteral", "mustRegexReplaceAllLiteral"} {
		if _, ok := orig[name]; !ok {
			continue
		}
		literal := strings.HasSuffix(name, "Literal")
		run := func(regex, s, repl string) (string, error) {
			worst := int64(len(s)) + mul(int64(len(s))+1, int64(len(repl)))
			refs := int64(0)
			if !literal {
				refs = int64(strings.Count(repl, "$"))
				worst += mul(mul(int64(len(s))+1, refs), int64(len(s)))
			}
			if !b.regexNeedsCare(name, regex, s, worst) {
				return "", errUseOriginal
			}
			re, err := regexp.Compile(regex)
			if err != nil {
				return "", errUseOriginal
			}
			size := int64(len(s))
			out, _ := b.eachMatch(re, s, -1, func(m string) (string, error) {
				size += int64(len(repl)) + refs*int64(len(m)) - int64(len(m))
				if err := b.size(name, size); err != nil {
					return "", err
				}
				if literal {
					return repl, nil
				}
				return m, nil
			})
			if literal {
				return out, nil // ReplaceAllLiteralString(s, repl) visits the same matches
			}
			return re.ReplaceAllString(s, repl), nil
		}
		fv := reflect.ValueOf(orig[name])
		if strings.HasPrefix(name, "must") {
			f[name] = func(regex, s, repl string) (string, error) {
				if out, err := run(regex, s, repl); err != errUseOriginal {
					return out, err
				}
				res := fv.Call([]reflect.Value{reflect.ValueOf(regex), reflect.ValueOf(s), reflect.ValueOf(repl)})
				err, _ := res[1].Interface().(error)
				return res[0].String(), err
			}
		} else {
			f[name] = func(regex, s, repl string) string {
				if out, err := run(regex, s, repl); err != errUseOriginal {
					return out
				}
				return fv.Call([]reflect.Value{reflect.ValueOf(regex), reflect.ValueOf(s), reflect.ValueOf(repl)})[0].String()
			}
		}
	}
	for _, name := range []string{"regexSplit", "mustRegexSplit", "regexFindAll", "mustRegexFindAll"} {
		if _, ok := orig[name]; !ok {
			continue
		}
		fv := reflect.ValueOf(orig[name])
		f[name] = reflect.MakeFunc(fv.Type(), func(in []reflect.Value) []reflect.Value {
			regex, s, n := in[0].String(), in[1].String(), int(in[2].Int())
			worst := mul(int64(len(s))+1, 32)
			if b.regexNeedsCare(name, regex, s, worst) {
				if re, err := regexp.Compile(regex); err == nil {
					var size int64
					b.eachMatch(re, s, n, func(m string) (string, error) {
						size += 32 + int64(len(m))
						return m, b.size(name, size)
					})
				}
			}
			return fv.Call(in)
		}).Interface()
	}
	if _, ok := orig["uniq"]; ok {
		f["uniq"] = func(list any) []any {
			l, err := b.mustUniq(list)
			if err != nil {
				panic(err)
			}
			return l
		}
	}
	if _, ok := orig["mustUniq"]; ok {
		f["mustUniq"] = b.mustUniq
	}
	if _, ok := orig["without"]; ok {
		f["without"] = func(list any, omit ...any) []any {
			l, err := b.mustWithout(list, omit...)
			if err != nil {
				panic(err)
			}
			return l
		}
	}
	if _, ok := orig["mustWithout"]; ok {
		f["mustWithout"] = b.mustWithout
	}
	if _, ok := orig["has"]; ok {
		f["has"] = func(needle, haystack any) bool {
			l, err := b.mustHas(needle, haystack)
			if err != nil {
				panic(err)
			}
			return l
		}
	}
	if _, ok := orig["mustHas"]; ok {
		f["mustHas"] = b.mustHas
	}
}

var errUseOriginal = fmt.Errorf("use the original function")

// equal is reflect.DeepEqual that checks the context and counts comparisons.
func (b *budget) equal(x, y any, n *int64) bool {
	*n++
	if c := b.l.MaxComparisons; b.limited && c > 0 && *n > c {
		panic(b.errorf("more than %d comparisons in one call", c))
	}
	if err := b.ctx.Err(); err != nil {
		panic(err)
	}
	return reflect.DeepEqual(x, y)
}

func (b *budget) inList(haystack []any, needle any, n *int64) bool {
	for _, h := range haystack {
		if b.equal(needle, h, n) {
			return true
		}
	}
	return false
}

// mustUniq, mustWithout and mustHas follow sprig's implementations
// (github.com/Masterminds/sprig/v3, list.go), adding the checks in equal.

func (b *budget) mustUniq(list any) ([]any, error) {
	tp := reflect.TypeOf(list).Kind()
	switch tp {
	case reflect.Slice, reflect.Array:
		l2 := reflect.ValueOf(list)
		l := l2.Len()
		dest := []any{}
		var n int64
		for i := 0; i < l; i++ {
			item := l2.Index(i).Interface()
			if !b.inList(dest, item, &n) {
				dest = append(dest, item)
			}
		}
		return dest, nil
	default:
		return nil, fmt.Errorf("Cannot find uniq on type %s", tp)
	}
}

func (b *budget) mustWithout(list any, omit ...any) ([]any, error) {
	tp := reflect.TypeOf(list).Kind()
	switch tp {
	case reflect.Slice, reflect.Array:
		l2 := reflect.ValueOf(list)
		l := l2.Len()
		res := []any{}
		var n int64
		for i := 0; i < l; i++ {
			item := l2.Index(i).Interface()
			if !b.inList(omit, item, &n) {
				res = append(res, item)
			}
		}
		return res, nil
	default:
		return nil, fmt.Errorf("Cannot find without on type %s", tp)
	}
}

func (b *budget) mustHas(needle, haystack any) (bool, error) {
	if haystack == nil {
		return false, nil
	}
	tp := reflect.TypeOf(haystack).Kind()
	switch tp {
	case reflect.Slice, reflect.Array:
		l2 := reflect.ValueOf(haystack)
		l := l2.Len()
		var n int64
		for i := 0; i < l; i++ {
			if b.equal(needle, l2.Index(i).Interface(), &n) {
				return true, nil
			}
		}
		return false, nil
	default:
		return false, fmt.Errorf("Cannot find has on type %s", tp)
	}
}
