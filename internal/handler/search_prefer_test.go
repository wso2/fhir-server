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
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/store"
)

func TestSearch_PreferHandlingStrictPassedToStore(t *testing.T) {
	var got store.SearchParams
	ms := &mockStore{}
	ms.searchFn = func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
		got = sp
		return store.SearchResult{Total: 0, PageSize: 20}, nil
	}
	h := newRouter(ms)

	w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient?name=a", nil,
		map[string]string{"Prefer": "handling=strict"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !got.StrictHandling {
		t.Fatal("expected StrictHandling=true for Prefer: handling=strict")
	}
}

func TestSearch_PreferHandlingLenientOmitsIgnoredFromSelf(t *testing.T) {
	ms := &mockStore{}
	ms.searchFn = func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
		if sp.StrictHandling {
			t.Error("default Prefer should not be strict")
		}
		return store.SearchResult{
			Total:    1,
			PageSize: 20,
			Entries: []map[string]any{
				{"resourceType": "Patient", "id": "p1", "name": []any{map[string]any{"family": "Reyes"}}},
			},
			Ignored: []string{"bogus-param"},
		}, nil
	}
	h := newRouter(ms)

	w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient?name=Reyes&bogus-param=1", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var bundle map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &bundle); err != nil {
		t.Fatal(err)
	}
	links, _ := bundle["link"].([]any)
	var self string
	for _, raw := range links {
		l, _ := raw.(map[string]any)
		if l["relation"] == "self" {
			self, _ = l["url"].(string)
		}
	}
	if self == "" {
		t.Fatal("missing self link")
	}
	if strings.Contains(self, "bogus-param") {
		t.Fatalf("self link still lists ignored param: %s", self)
	}
	if !strings.Contains(self, "name=Reyes") {
		t.Fatalf("self link dropped applied param: %s", self)
	}

	entries, _ := bundle["entry"].([]any)
	foundOutcome := false
	for _, raw := range entries {
		e, _ := raw.(map[string]any)
		search, _ := e["search"].(map[string]any)
		if search["mode"] == "outcome" {
			foundOutcome = true
			res, _ := e["resource"].(map[string]any)
			if res["resourceType"] != "OperationOutcome" {
				t.Fatalf("outcome entry resource = %v", res["resourceType"])
			}
		}
	}
	if !foundOutcome {
		t.Fatal("expected search.mode=outcome warning entry for ignored param")
	}
}

func TestSearch_UnsupportedModifierReturns400(t *testing.T) {
	ms := &mockStore{}
	ms.searchFn = func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
		return store.SearchResult{}, &store.UnsupportedParamError{
			Msg: `modifier :bogus is not supported for parameter "status" on DiagnosticReport`,
		}
	}
	h := newRouter(ms)

	w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/DiagnosticReport?status:bogus=final", nil,
		map[string]string{"Prefer": "handling=lenient"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (unsupported modifiers are not Prefer-gated)", w.Code)
	}
}
