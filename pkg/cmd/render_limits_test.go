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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"helm.sh/helm/v4/pkg/cli"
)

func TestRenderLimits(t *testing.T) {
	tests := []struct {
		name, memory string
		timeout      time.Duration
		wantBytes    int64
		wantNil      bool
		wantErr      string
	}{
		{name: "both", memory: "256Mi", timeout: time.Minute, wantBytes: 256 << 20},
		{name: "memory only", memory: "1Gi", wantBytes: 1 << 30},
		{name: "timeout only", memory: "0", timeout: time.Minute},
		{name: "off", memory: "0", wantNil: true},
		{name: "not a quantity", memory: "lots", wantErr: "invalid max render memory"},
		{name: "no unit", memory: "256", wantErr: "at least 1Mi"},
		{name: "negative timeout", memory: "0", timeout: -1, wantErr: "invalid render timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := renderLimits(&cli.EnvSettings{MaxRenderMemory: tt.memory, RenderTimeout: tt.timeout})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.wantNil {
				assert.Nil(t, l)
				return
			}
			assert.Equal(t, tt.wantBytes, l.MaxRenderBytes)
			assert.Equal(t, 2*tt.wantBytes, l.MaxHeapGrowth)
			assert.Equal(t, tt.timeout, l.Timeout)
		})
	}
}
