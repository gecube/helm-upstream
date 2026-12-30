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

package cmd

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"

	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/engine"
)

// minRenderMemory catches a missing unit: --max-render-memory 256 is 256 bytes.
const minRenderMemory = 1 << 20

// renderLimits returns the limits set by --max-render-memory and
// --render-timeout, or nil if both are off.
func renderLimits(s *cli.EnvSettings) (*engine.Limits, error) {
	q, err := resource.ParseQuantity(s.MaxRenderMemory)
	if err != nil {
		return nil, fmt.Errorf("invalid max render memory %q: %w", s.MaxRenderMemory, err)
	}
	n := q.Value()
	if n != 0 && n < minRenderMemory {
		return nil, fmt.Errorf("invalid max render memory %q: must be 0 or at least 1Mi", s.MaxRenderMemory)
	}
	if s.RenderTimeout < 0 {
		return nil, fmt.Errorf("invalid render timeout %s: must not be negative", s.RenderTimeout)
	}
	if n == 0 && s.RenderTimeout == 0 {
		return nil, nil
	}
	var l engine.Limits
	if n > 0 {
		l = engine.LimitsForMemory(n)
		// Only one chart renders at a time here, so the heap can be measured too.
		l.MaxHeapGrowth = 2 * n
	}
	l.Timeout = s.RenderTimeout
	return &l, nil
}

// explainRenderLimit says which flag to raise when a chart goes over a limit.
func explainRenderLimit(err error) error {
	if errors.Is(err, engine.ErrLimitExceeded) {
		return fmt.Errorf("%w (if you trust this chart, raise --max-render-memory, now %s)", err, settings.MaxRenderMemory)
	}
	return err
}
