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
	"time"

	"github.com/wso2/fhir-server/internal/config"
)

func clearExportEnv(t *testing.T) {
	clearIGEnv(t)
	for _, k := range []string{"EXPORT_ENABLED", "EXPORT_DIR", "EXPORT_WORKERS", "EXPORT_MAX_FILE_RESOURCES", "EXPORT_RETENTION", "EXPORT_CLIENT_ID_HEADER"} {
		t.Setenv(k, "")
	}
}

func TestExport_Defaults(t *testing.T) {
	clearExportEnv(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := config.ExportConfig{Enabled: true, Dir: ".fhir-export", Workers: 2, MaxFileResources: 100_000, Retention: 24 * time.Hour}
	if cfg.Export != want {
		t.Errorf("Export = %+v, want %+v", cfg.Export, want)
	}
}

func TestExport_Disable(t *testing.T) {
	clearExportEnv(t)
	t.Setenv("EXPORT_ENABLED", "false")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Export.Enabled {
		t.Error("EXPORT_ENABLED=false: export still enabled")
	}

	clearExportEnv(t)
	cfg, err = config.LoadFromPath(writeConfigFile(t, "export:\n  enabled: false\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Export.Enabled {
		t.Error("export.enabled: false: export still enabled")
	}
}

func TestExport_YAMLAndEnvOverride(t *testing.T) {
	clearExportEnv(t)
	path := writeConfigFile(t, `
export:
  enabled: true
  dir: /data/export
  workers: 4
  maxFileResources: 5000
  retention: 2h
  clientIdHeader: X-Client-Id
`)
	t.Setenv("EXPORT_WORKERS", "8")
	cfg, err := config.LoadFromPath(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := config.ExportConfig{Enabled: true, Dir: "/data/export", Workers: 8, MaxFileResources: 5000,
		Retention: 2 * time.Hour, ClientIDHeader: "X-Client-Id"}
	if cfg.Export != want {
		t.Errorf("Export = %+v, want %+v", cfg.Export, want)
	}
}

func TestExport_InvalidValuesFailFast(t *testing.T) {
	for env, value := range map[string]string{
		"EXPORT_ENABLED":            "banana",
		"EXPORT_WORKERS":            "0",
		"EXPORT_MAX_FILE_RESOURCES": "10",
		"EXPORT_RETENTION":          "30s",
		"EXPORT_CLIENT_ID_HEADER":   "X Client Id",
	} {
		t.Run(env, func(t *testing.T) {
			clearExportEnv(t)
			t.Setenv(env, value)
			_, err := config.Load()
			if err == nil {
				t.Fatalf("%s=%s: expected an error", env, value)
			}
			if env != "EXPORT_RETENTION" && !strings.Contains(err.Error(), env) {
				t.Errorf("error should name %s, got: %v", env, err)
			}
		})
	}
}
