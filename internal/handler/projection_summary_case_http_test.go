// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/store"
)

// TestSearch_SummaryModeIsCaseInsensitive covers the R4 codes sent with mixed
// or upper case (_summary=Data, _summary=TRUE, _summary=Count). They must be
// matched like their lower-case form instead of falling through to no
// projection at all.
func TestSearch_SummaryModeIsCaseInsensitive(t *testing.T) {
	for _, tc := range []struct {
		name          string
		method        string
		path          string
		form          string
		wantCountOnly bool
		wantKeys      []string
		absentKeys    []string
	}{
		{
			name:       "GET _summary=Data",
			method:     http.MethodGet,
			path:       "/fhir/r4/Patient?_summary=Data",
			wantKeys:   []string{"name"},
			absentKeys: []string{"text"},
		},
		{
			name:       "GET _summary=Text",
			method:     http.MethodGet,
			path:       "/fhir/r4/Patient?_summary=Text",
			wantKeys:   []string{"text"},
			absentKeys: []string{"name"},
		},
		{
			name:       "GET _summary=TRUE",
			method:     http.MethodGet,
			path:       "/fhir/r4/Patient?_summary=TRUE",
			wantKeys:   []string{"name"},
			absentKeys: []string{"text"},
		},
		{
			name:          "GET _summary=Count",
			method:        http.MethodGet,
			path:          "/fhir/r4/Patient?_summary=Count",
			wantCountOnly: true,
		},
		{
			name:          "POST _summary=Count",
			method:        http.MethodPost,
			path:          "/fhir/r4/Patient/_search",
			form:          "_summary=Count",
			wantCountOnly: true,
		},
		{
			name:       "POST _summary=Data",
			method:     http.MethodPost,
			path:       "/fhir/r4/Patient/_search",
			form:       "_summary=Data",
			wantKeys:   []string{"name"},
			absentKeys: []string{"text"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := &mockStore{}
			var countOnly bool
			ms.searchFn = func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
				countOnly = sp.CountOnly
				if sp.CountOnly {
					return store.SearchResult{Total: 1}, nil
				}
				return store.SearchResult{Total: 1, Entries: []map[string]any{{
					"resourceType": "Patient",
					"id":           "p1",
					"text":         map[string]any{"status": "generated", "div": "<div/>"},
					"name":         []any{map[string]any{"family": "Smith"}},
				}}}, nil
			}

			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.form))
			if tc.form != "" {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			w := httptest.NewRecorder()
			newRouter(ms).ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
			}
			if countOnly != tc.wantCountOnly {
				t.Fatalf("store CountOnly = %v, want %v", countOnly, tc.wantCountOnly)
			}
			body := decodeJSON(t, w)
			entries, _ := body["entry"].([]any)
			if tc.wantCountOnly {
				if len(entries) != 0 {
					t.Fatalf("count-only search returned %d entries", len(entries))
				}
				return
			}
			if len(entries) != 1 {
				t.Fatalf("want 1 entry, got %d", len(entries))
			}
			entry, _ := entries[0].(map[string]any)
			res, _ := entry["resource"].(map[string]any)
			if res == nil {
				t.Fatal("entry has no resource object")
			}
			for _, k := range tc.wantKeys {
				if _, ok := res[k]; !ok {
					t.Errorf("projected resource lost %q", k)
				}
			}
			for _, k := range tc.absentKeys {
				if _, ok := res[k]; ok {
					t.Errorf("projected resource kept %q, want it dropped", k)
				}
			}
			if !hasSubsettedTag(res) {
				t.Error("projected resource is missing the SUBSETTED tag")
			}
		})
	}
}

func hasSubsettedTag(res map[string]any) bool {
	meta, _ := res["meta"].(map[string]any)
	tags, _ := meta["tag"].([]any)
	for _, tv := range tags {
		if tm, ok := tv.(map[string]any); ok && tm["code"] == "SUBSETTED" {
			return true
		}
	}
	return false
}
