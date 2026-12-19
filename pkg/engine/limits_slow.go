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
	"strconv"
	"strings"

	template "helm.sh/helm/v4/internal/third_party/gotext"
)

// Template execution checks the context only between nodes and function
// calls, so a single call that runs for long cannot be interrupted. These
// are the sprig functions whose time grows faster than their input: the
// regular expression functions that find every match (each search may scan
// to the end of the string, so the total is quadratic) and the list
// functions that compare elements pairwise. They are replaced with versions
// that return the same results but check the context as they go.
//
// The regular expression functions also share compiled patterns within a
// render: sprig compiles the pattern on every call.

var (
	// regexSearchCost bounds len(s) × program size for one search, which
	// cannot be interrupted: about 70 ms (measured 3.6 ns per unit). The
	// largest in 23 widely used charts was 27,965.
	regexSearchCost int64 = 20_000_000
	// regexQuickCost is the len(s)² × program size below which finding every
	// match cannot take long, so it is done without the checks.
	regexQuickCost int64 = 100_000_000
)

type compiledRegexp struct {
	re    *regexp.Regexp
	err   error
	insts int64
}

// regexp compiles pattern once per render.
func (b *budget) regexp(pattern string) *compiledRegexp {
	if c, ok := b.regexps[pattern]; ok {
		return c
	}
	c := &compiledRegexp{insts: -1}
	c.re, c.err = regexp.Compile(pattern)
	if c.err == nil {
		if re, err := syntax.Parse(pattern, syntax.Perl); err == nil {
			if prog, err := syntax.Compile(re.Simplify()); err == nil {
				c.insts = int64(len(prog.Inst))
			}
		}
	}
	if b.regexps == nil {
		b.regexps = map[string]*compiledRegexp{}
	}
	b.regexps[pattern] = c
	return c
}

// mustRegexp is regexp.MustCompile: it panics with the same message.
func (b *budget) mustRegexp(name, pattern, s string) *regexp.Regexp {
	c := b.regexp(pattern)
	if c.err != nil {
		q := strconv.Quote(pattern)
		if strconv.CanBackquote(pattern) {
			q = "`" + pattern + "`"
		}
		panic(`regexp: Compile(` + q + `): ` + c.err.Error())
	}
	b.searchCost(name, c, s)
	return c.re
}

// searchCost refuses, with limits, a single search that would take too long.
func (b *budget) searchCost(name string, c *compiledRegexp, s string) {
	if RegexStatsHook != nil {
		RegexStatsHook(name, c.re.String(), len(s), c.insts)
	}
	if !b.limited || c.insts < 0 {
		return
	}
	if cost := mul(int64(len(s)), c.insts); cost < 0 || cost > regexSearchCost {
		panic(b.errorf("%s: a %d-byte string with a %d-instruction pattern is too slow to search", name, len(s), c.insts))
	}
}

// slowAll reports whether finding every match may take long or build a
// result larger than worstOut.
func (b *budget) slowAll(c *compiledRegexp, s string, worstOut int64) bool {
	n := int64(len(s))
	quick := mul(mul(n, n), max(c.insts, 1))
	return quick < 0 || quick > regexQuickCost || (b.l.MaxValueBytes > 0 && worstOut > b.l.MaxValueBytes)
}

type stopMatches struct{ err error }

// eachMatch returns re.ReplaceAllStringFunc(s, fn), which visits the matches
// in the order and with the rules of the Regexp *All* methods, checking the
// context between matches. It stops after limit matches if limit is not
// negative, and then reports complete as false.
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

// replaceAll is ReplaceAllString or, with literal, ReplaceAllLiteralString.
func (b *budget) replaceAll(name string, re *regexp.Regexp, c *compiledRegexp, s, repl string, literal bool) string {
	refs := int64(0)
	worst := int64(len(s)) + mul(int64(len(s))+1, int64(len(repl)))
	if !literal {
		refs = int64(strings.Count(repl, "$"))
		worst += mul(mul(int64(len(s))+1, refs), int64(len(s)))
	}
	if !b.slowAll(c, s, worst) {
		if literal {
			return re.ReplaceAllLiteralString(s, repl)
		}
		return re.ReplaceAllString(s, repl)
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
		return out // the same iteration as ReplaceAllLiteralString
	}
	return re.ReplaceAllString(s, repl)
}

// visitAll walks the matches that FindAllString(s, n) or Split(s, n) would
// find, checking the context, before they are collected.
func (b *budget) visitAll(name string, re *regexp.Regexp, c *compiledRegexp, s string, n int) {
	if !b.slowAll(c, s, mul(int64(len(s))+1, 32)) {
		return
	}
	var size int64
	b.eachMatch(re, s, n, func(m string) (string, error) {
		size += 32 + int64(len(m))
		return m, b.size(name, size)
	})
}

// guardSlow installs the replacements. They are used with or without
// Limits: they only add cancellation, the shared compiled patterns and, with
// Limits, size checks. They follow sprig's implementations
// (github.com/Masterminds/sprig/v3, regex.go and list.go).
func (b *budget) guardSlow(f template.FuncMap) {
	has := func(name string) bool { _, ok := f[name]; return ok }
	if has("regexMatch") {
		f["regexMatch"] = func(regex, s string) bool {
			c := b.regexp(regex)
			if c.err != nil {
				return false
			}
			b.searchCost("regexMatch", c, s)
			return c.re.MatchString(s)
		}
	}
	if has("mustRegexMatch") {
		f["mustRegexMatch"] = func(regex, s string) (bool, error) {
			c := b.regexp(regex)
			if c.err != nil {
				return false, c.err
			}
			b.searchCost("mustRegexMatch", c, s)
			return c.re.MatchString(s), nil
		}
	}
	if has("regexFind") {
		f["regexFind"] = func(regex, s string) string {
			return b.mustRegexp("regexFind", regex, s).FindString(s)
		}
	}
	if has("mustRegexFind") {
		f["mustRegexFind"] = func(regex, s string) (string, error) {
			c := b.regexp(regex)
			if c.err != nil {
				return "", c.err
			}
			b.searchCost("mustRegexFind", c, s)
			return c.re.FindString(s), nil
		}
	}
	if has("regexFindAll") {
		f["regexFindAll"] = func(regex, s string, n int) []string {
			re := b.mustRegexp("regexFindAll", regex, s)
			b.visitAll("regexFindAll", re, b.regexp(regex), s, n)
			return re.FindAllString(s, n)
		}
	}
	if has("mustRegexFindAll") {
		f["mustRegexFindAll"] = func(regex, s string, n int) ([]string, error) {
			c := b.regexp(regex)
			if c.err != nil {
				return []string{}, c.err
			}
			b.searchCost("mustRegexFindAll", c, s)
			b.visitAll("mustRegexFindAll", c.re, c, s, n)
			return c.re.FindAllString(s, n), nil
		}
	}
	if has("regexSplit") {
		f["regexSplit"] = func(regex, s string, n int) []string {
			re := b.mustRegexp("regexSplit", regex, s)
			b.visitAll("regexSplit", re, b.regexp(regex), s, n)
			return re.Split(s, n)
		}
	}
	if has("mustRegexSplit") {
		f["mustRegexSplit"] = func(regex, s string, n int) ([]string, error) {
			c := b.regexp(regex)
			if c.err != nil {
				return []string{}, c.err
			}
			b.searchCost("mustRegexSplit", c, s)
			b.visitAll("mustRegexSplit", c.re, c, s, n)
			return c.re.Split(s, n), nil
		}
	}
	for _, literal := range []bool{false, true} {
		name := "regexReplaceAll"
		if literal {
			name += "Literal"
		}
		if has(name) {
			f[name] = func(regex, s, repl string) string {
				re := b.mustRegexp(name, regex, s)
				return b.replaceAll(name, re, b.regexp(regex), s, repl, literal)
			}
		}
		if mustName := "must" + strings.ToUpper(name[:1]) + name[1:]; has(mustName) {
			f[mustName] = func(regex, s, repl string) (string, error) {
				c := b.regexp(regex)
				if c.err != nil {
					return "", c.err
				}
				b.searchCost(mustName, c, s)
				return b.replaceAll(mustName, c.re, c, s, repl, literal), nil
			}
		}
	}
	if has("uniq") {
		f["uniq"] = func(list any) []any {
			l, err := b.mustUniq(list)
			if err != nil {
				panic(err)
			}
			return l
		}
	}
	if has("mustUniq") {
		f["mustUniq"] = b.mustUniq
	}
	if has("without") {
		f["without"] = func(list any, omit ...any) []any {
			l, err := b.mustWithout(list, omit...)
			if err != nil {
				panic(err)
			}
			return l
		}
	}
	if has("mustWithout") {
		f["mustWithout"] = b.mustWithout
	}
	if has("has") {
		f["has"] = func(needle, haystack any) bool {
			l, err := b.mustHas(needle, haystack)
			if err != nil {
				panic(err)
			}
			return l
		}
	}
	if has("mustHas") {
		f["mustHas"] = b.mustHas
	}
}

// RegexStatsHook is experiment only: it receives every regex function call.
var RegexStatsHook func(name, pattern string, inputLen int, insts int64)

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
