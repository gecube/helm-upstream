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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
)

func renderLimited(t *testing.T, l *Limits, tpl string) (string, error) {
	t.Helper()
	c := &chart.Chart{
		Metadata:  &chart.Metadata{Name: "limits"},
		Templates: []*common.File{{Name: "templates/manifest", Data: []byte(tpl)}},
		Files: []*common.File{
			{Name: "big.txt", Data: []byte(strings.Repeat("x", 1<<20))},
			{Name: "lines.txt", Data: []byte(strings.Repeat("\n", 100_000))},
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := Engine{Limits: l}.RenderWithContext(ctx, c, common.Values{"Values": common.Values{}})
	return out["limits/templates/manifest"], err
}

// TestLimitsRefuse has templates that would each take far more memory than
// allowed. Every one of them gets there in a different way.
func TestLimitsRefuse(t *testing.T) {
	tests := map[string]string{
		"argument sets the size": `{{ repeat 1000000000 "x" | len }}`,
		"doubling a string":      `{{ $s := "x" }}{{ range until 40 }}{{ $s = printf "%s%s" $s $s }}{{ end }}`,
		"shared values printed":  `{{ $l := list "x" }}{{ range until 40 }}{{ $l = list $l $l }}{{ end }}{{ $l }}`,
		"output":                 `{{ range 100000000 }}xxxxxxxxxx{{ end }}`,
		"files.Get":              `{{ $l := list }}{{ range until 1000 }}{{ $l = append $l ($.Files.Get "big.txt") }}{{ end }}`,
		"files.Lines":            `{{ $l := list }}{{ range until 1000 }}{{ $l = append $l ($.Files.Lines "lines.txt") }}{{ end }}`,
		"files.AsConfig":         `{{ $l := list }}{{ range until 1000 }}{{ $l = append $l $.Files.AsConfig }}{{ end }}`,
		"Values.YAML":            `{{ $_ := set .Values "k" (repeat 1000000 "x") }}{{ $l := list }}{{ range until 1000 }}{{ $l = append $l $.Values.YAML }}{{ end }}`,
		"YAML indentation":       `{{ $d := dict "a" (until 20000) }}{{ range until 900 }}{{ $d = dict "a" $d }}{{ end }}{{ toYaml $d | len }}`,
		"JSON indentation":       `{{ $d := dict "a" (until 20000) }}{{ range until 900 }}{{ $d = dict "a" $d }}{{ end }}{{ toPrettyJson $d | len }}`,
		"TOML table names":       `{{ $d := dict }}{{ range $i := until 1000 }}{{ $_ := set $d (toString $i) (dict "a" 1) }}{{ end }}{{ range until 900 }}{{ $d = dict "a" $d }}{{ end }}{{ toToml $d | len }}`,
		"serializing many nodes": `{{ toYaml (until 60000) | len }}`,
		"parsing many nodes":     `{{ fromYamlArray (repeat 200000 "- 1\n") | len }}`,
		"decoded values":         `{{ $l := list }}{{ range until 1000 }}{{ $l = append $l (fromJsonArray (printf "[%s0]" (repeat 10000 "0,"))) }}{{ end }}`,
		"YAML aliases":           `{{ $y := printf "a: &a [%s0]\nc: [%s0]\n" (repeat 1000 "0,") (repeat 90 "*a,") }}{{ $l := list }}{{ range until 1000 }}{{ $l = append $l (fromYaml $y) }}{{ end }}`,
		"output with many nodes": `a:{{ range 200000 }}{{ "\n- 1" }}{{ end }}`,
		"merging shared values":  `{{ $a := dict "x" 1 }}{{ $b := dict "x" 2 }}{{ range until 40 }}{{ $a = dict "l" $a "r" $a }}{{ $b = dict "l" $b "r" $b }}{{ end }}{{ $_ := merge $a $b }}`,
		"merging into an empty":  `{{ $a := dict "x" 1 }}{{ $b := dict "x" 2 }}{{ range until 40 }}{{ $a = dict "l" $a "r" $a }}{{ $b = dict "l" $b "r" $b }}{{ end }}{{ $_ := mergeOverwrite dict $a $b }}`,
		"merging two cycles":     `{{ $a := dict }}{{ $x := $a }}{{ range until 2000 }}{{ $x = dict "a" $x }}{{ end }}{{ $_ := set $a "a" $x }}{{ $b := dict }}{{ $y := $b }}{{ range until 1999 }}{{ $y = dict "a" $y }}{{ end }}{{ $_ := set $b "a" $y }}{{ $_ := merge $a $b }}`,
		"output with many docs":  `{{ range 200000 }}{{ "---\na: 1\n" }}{{ end }}`,
	}
	for name, tpl := range tests {
		t.Run(name, func(t *testing.T) {
			l := LimitsForMemory(32 << 20)
			out, err := renderLimited(t, &l, tpl)
			require.ErrorIs(t, err, ErrLimitExceeded)
			assert.ErrorContains(t, err, "limits/templates/manifest", "the error must name the template")
			assert.Empty(t, out)
		})
	}
}

func TestLimitsAllowOrdinaryTemplates(t *testing.T) {
	l := DefaultLimits()
	l.MaxHeapGrowth = 2 * DefaultRenderMemory
	const tpl = `{{ $v := dict "a" (list 1 "two" (dict "b" true)) }}{{ toYaml $v }}
{{ (toYaml $v | fromYaml).a | len }} {{ toJson $v }} {{ .Files.Get "big.txt" | len }} {{ .Files.Lines "lines.txt" | len }}`
	want, err := renderLimited(t, nil, tpl)
	require.NoError(t, err)
	got, err := renderLimited(t, &l, tpl)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestMaxHeapGrowth(t *testing.T) {
	const tpl = `{{ $l := list }}{{ range until 5000 }}{{ $l = append $l (repeat 1000000 "x") }}{{ end }}`
	_, err := renderLimited(t, &Limits{MaxHeapGrowth: 64 << 20}, tpl)
	require.ErrorIs(t, err, ErrLimitExceeded)
	assert.ErrorContains(t, err, "limits/templates/manifest")

	// Garbage does not count: this allocates 2 GB in total and keeps none of it.
	_, err = renderLimited(t, &Limits{MaxHeapGrowth: 64 << 20}, `{{ range until 2000 }}{{ $_ := repeat 1000000 "x" }}{{ end }}`)
	require.NoError(t, err)
}

// TestCyclicValues has values that contain themselves. Printing or serializing
// one kills the process, so these are refused without limits too.
func TestCyclicValues(t *testing.T) {
	for _, use := range []string{`{{ $e := dict }}{{ $_ := set $e "a" $e }}{{ merge $e $d }}`, `{{ $d }}`, `{{ print $d }}`, `{{ toString $d }}`, `{{ toYaml $d }}`, `{{ toToml $d }}`, `{{ deepCopy $d }}`, `{{ eq $d $d }}`} {
		t.Run(use, func(t *testing.T) {
			_, err := renderLimited(t, nil, `{{ $d := dict }}{{ $_ := set $d "a" $d }}`+use)
			require.Error(t, err)
			assert.False(t, errors.Is(err, context.DeadlineExceeded))
		})
	}
}
