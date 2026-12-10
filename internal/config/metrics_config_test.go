// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package config_test

import (
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/config"
)

func TestMetrics_DefaultOff(t *testing.T) {
	clearIGEnv(t)
	t.Setenv("METRICS_ENABLED", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Metrics.Enabled {
		t.Error("default Metrics.Enabled should be false")
	}
}

func TestMetrics_YAMLEnablesAndEnvOverrides(t *testing.T) {
	clearIGEnv(t)
	t.Setenv("METRICS_ENABLED", "")
	path := writeConfigFile(t, "metrics:\n  enabled: true\n")
	cfg, err := config.LoadFromPath(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.Metrics.Enabled {
		t.Error("YAML metrics.enabled=true should enable metrics")
	}

	t.Setenv("METRICS_ENABLED", "false")
	cfg, err = config.LoadFromPath(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Metrics.Enabled {
		t.Error("env METRICS_ENABLED=false should override the YAML value")
	}
}

func TestMetrics_InvalidBoolFailsFast(t *testing.T) {
	clearIGEnv(t)
	t.Setenv("METRICS_ENABLED", "banana")
	_, err := config.Load()
	if err == nil || !strings.Contains(err.Error(), "METRICS_ENABLED") {
		t.Fatalf("want an error naming METRICS_ENABLED, got %v", err)
	}
}
