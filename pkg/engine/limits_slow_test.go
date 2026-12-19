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
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/Masterminds/sprig/v3"

	template "helm.sh/helm/v4/internal/third_party/gotext"
)

func call(t *testing.T, fn any, args ...any) (out []any, panicked any) {
	t.Helper()
	defer func() { panicked = recover() }()
	fv := reflect.ValueOf(fn)
	in := make([]reflect.Value, len(args))
	for i, a := range args {
		if a == nil {
			in[i] = reflect.Zero(fv.Type().In(min(i, fv.Type().NumIn()-1)))
			continue
		}
		in[i] = reflect.ValueOf(a)
	}
	var res []reflect.Value
	if fv.Type().IsVariadic() {
		res = fv.Call(in)
	} else {
		res = fv.Call(in)
	}
	for _, r := range res {
		out = append(out, r.Interface())
	}
	return out, nil
}

// norm formats results for comparison: errors by message, the rest with %#v
// so that a nil slice differs from an empty one.
func norm(vals []any) string {
	out := ""
	for _, v := range vals {
		if err, ok := v.(error); ok {
			out += "error(" + err.Error() + ") "
			continue
		}
		out += fmt.Sprintf("%#v ", v)
	}
	return out
}

// TestSlowFunctionsMatchSprig checks that the cooperative versions return
// exactly what sprig returns, with the careful path forced on.
func TestSlowFunctionsMatchSprig(t *testing.T) {
	saved := regexQuickCost
	regexQuickCost = -1 // always take the careful path
	defer func() { regexQuickCost = saved }()

	for _, limited := range []bool{false, true} {
		var l *Limits
		if limited {
			d := DefaultLimits()
			l = &d
		}
		b := newBudget(l)
		b.ctx = context.Background()
		orig := template.FuncMap(sprig.TxtFuncMap())
		f := template.FuncMap(sprig.TxtFuncMap())
		b.guardSlow(f)

		r := rand.New(rand.NewSource(1))
		alphabet := []rune("abxy \né")
		str := func() string {
			n := r.Intn(30)
			s := make([]rune, n)
			for i := range s {
				s[i] = alphabet[r.Intn(len(alphabet))]
			}
			return string(s)
		}
		patterns := []string{"", "a", "a*", "x*", "(x*y)?", "^", "$", "\\b", "\\B", "(?m)^", "(?m)$", "a|", "[^a]", "é", "(a)(b)?", "(a|b)*c", "\\s+", "y$", "^a", "(?s).", "("}
		repls := []string{"", "Z", "$1", "${1}x", "$$", "$0", "[$2]", "é"}
		for i := 0; i < 20000; i++ {
			p, s, repl := patterns[r.Intn(len(patterns))], str(), repls[r.Intn(len(repls))]
			n := r.Intn(6) - 1
			for _, name := range []string{"regexReplaceAll", "mustRegexReplaceAll", "regexReplaceAllLiteral", "mustRegexReplaceAllLiteral"} {
				want, wp := call(t, orig[name], p, s, repl)
				got, gp := call(t, f[name], p, s, repl)
				if norm(want) != norm(got) || fmt.Sprint(wp) != fmt.Sprint(gp) {
					t.Fatalf("%s(%q, %q, %q): want %q (panic %v), got %q (panic %v)", name, p, s, repl, want, wp, got, gp)
				}
			}
			for _, name := range []string{"regexMatch", "mustRegexMatch", "regexFind", "mustRegexFind"} {
				want, wp := call(t, orig[name], p, s)
				got, gp := call(t, f[name], p, s)
				if norm(want) != norm(got) || fmt.Sprint(wp) != fmt.Sprint(gp) {
					t.Fatalf("%s(%q, %q): want %#v (panic %v), got %#v (panic %v)", name, p, s, want, wp, got, gp)
				}
			}
			for _, name := range []string{"regexSplit", "mustRegexSplit", "regexFindAll", "mustRegexFindAll"} {
				want, wp := call(t, orig[name], p, s, n)
				got, gp := call(t, f[name], p, s, n)
				if norm(want) != norm(got) || fmt.Sprint(wp) != fmt.Sprint(gp) {
					t.Fatalf("%s(%q, %q, %d): want %#v (panic %v), got %#v (panic %v)", name, p, s, n, want, wp, got, gp)
				}
			}
		}
		lists := []any{[]any{}, []any{1, 2, 1, "a", "a", []int{1}, []int{1}}, []int{3, 3, 1}, []string{"x", "y", "x"}, [2]int{5, 5}, "notalist", 7}
		for _, list := range lists {
			for _, name := range []string{"uniq", "mustUniq"} {
				want, wp := call(t, orig[name], list)
				got, gp := call(t, f[name], list)
				if norm(want) != norm(got) || fmt.Sprint(wp) != fmt.Sprint(gp) {
					t.Fatalf("%s(%#v): want %#v (%v), got %#v (%v)", name, list, want, wp, got, gp)
				}
			}
			for _, name := range []string{"without", "mustWithout"} {
				want, wp := call(t, orig[name], list, 1, "a")
				got, gp := call(t, f[name], list, 1, "a")
				if norm(want) != norm(got) || fmt.Sprint(wp) != fmt.Sprint(gp) {
					t.Fatalf("%s(%#v): want %#v (%v), got %#v (%v)", name, list, want, wp, got, gp)
				}
			}
			for _, name := range []string{"has", "mustHas"} {
				for _, needle := range []any{1, "a", []int{1}, nil, 9} {
					want, wp := call(t, orig[name], needle, list)
					got, gp := call(t, f[name], needle, list)
					if norm(want) != norm(got) || fmt.Sprint(wp) != fmt.Sprint(gp) {
						t.Fatalf("%s(%#v, %#v): want %#v (%v), got %#v (%v)", name, needle, list, want, wp, got, gp)
					}
				}
			}
		}
		for _, name := range []string{"has", "mustHas"} {
			want, wp := call(t, orig[name], 1, nil)
			got, gp := call(t, f[name], 1, nil)
			if norm(want) != norm(got) || fmt.Sprint(wp) != fmt.Sprint(gp) {
				t.Fatalf("%s(1, nil): want %#v (%v), got %#v (%v)", name, want, wp, got, gp)
			}
		}
	}
}

// TestSlowFunctionsStopOnCancel checks that the quadratic cases end when the
// context does.
func TestSlowFunctionsStopOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := newBudget(nil)
	b.ctx = ctx
	f := template.FuncMap(sprig.TxtFuncMap())
	b.guardSlow(f)
	long := strings.Repeat("x", 200000)
	_, p := call(t, f["regexReplaceAll"], "(x*y)?", long, "")
	if err, ok := p.(error); !ok || err != context.Canceled {
		t.Fatalf("regexReplaceAll: want context.Canceled panic, got %v", p)
	}
	l := make([]any, 3000)
	for i := range l {
		l[i] = i
	}
	_, p = call(t, f["uniq"], l)
	if err, ok := p.(error); !ok || err != context.Canceled {
		t.Fatalf("uniq: want context.Canceled panic, got %v", p)
	}
}
