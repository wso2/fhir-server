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
	"testing"

	"github.com/wso2/fhir-server/internal/store"
)

func TestCreate_IfNoneExist(t *testing.T) {
	var gotQuery string
	var matchCalls, createCalls int
	ms := &mockStore{}
	ms.conditionalMatchFn = func(context.Context, string, string) (string, int, error) {
		matchCalls++
		return "", 0, nil
	}
	ms.createFn = func(context.Context, string, map[string]any) (map[string]any, error) {
		createCalls++
		return nil, nil
	}
	ms.conditionalCreateFn = func(_ context.Context, _ string, rawQuery string, body map[string]any, beforeCreate func() error) (map[string]any, bool, error) {
		gotQuery = rawQuery
		if beforeCreate != nil {
			if err := beforeCreate(); err != nil {
				return nil, false, err
			}
		}
		body["id"] = "created-1"
		body["meta"] = map[string]any{"versionId": "1", "lastUpdated": testLastUpdated}
		return body, true, nil
	}
	h := newRouter(ms)
	patient := map[string]any{"resourceType": "Patient"}

	w := doWithHeaders(t, h, http.MethodPost, "/fhir/r4/Patient", patient,
		map[string]string{"If-None-Exist": "http://localhost/fhir/r4/Patient?identifier=urn:x|1"})
	if w.Code != http.StatusCreated || gotQuery != "identifier=urn:x|1" {
		t.Errorf("full URL: got %d, matched on %q", w.Code, gotQuery)
	}
	// Match and insert are one store call. Separate ConditionalMatch + Create
	// calls are the race this locks against.
	if matchCalls != 0 || createCalls != 0 {
		t.Errorf("conditional create must not match and insert as separate calls (match=%d create=%d)", matchCalls, createCalls)
	}

	w = doWithHeaders(t, h, http.MethodPost, "/fhir/r4/Patient", patient,
		map[string]string{"If-None-Exist": "identifier"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("no value: want 400, got %d", w.Code)
	}

	w = doWithHeaders(t, h, http.MethodPost, "/fhir/r4/Patient", patient,
		map[string]string{"If-None-Exist": " "})
	if w.Code != http.StatusBadRequest {
		t.Errorf("blank: want 400, got %d", w.Code)
	}
}

func TestCreate_IfNoneExist_MatchReturnsExisting(t *testing.T) {
	var createCalls int
	ms := &mockStore{}
	ms.createFn = func(context.Context, string, map[string]any) (map[string]any, error) {
		createCalls++
		return nil, nil
	}
	existing := map[string]any{
		"resourceType": "Patient", "id": "existing-1",
		"meta": map[string]any{"versionId": "3", "lastUpdated": testLastUpdated},
	}
	ms.conditionalCreateFn = func(context.Context, string, string, map[string]any, func() error) (map[string]any, bool, error) {
		return existing, false, nil
	}
	h := newRouter(ms)

	w := doWithHeaders(t, h, http.MethodPost, "/fhir/r4/Patient", map[string]any{"resourceType": "Patient"},
		map[string]string{"If-None-Exist": "identifier=urn:x|1"})
	if w.Code != http.StatusOK {
		t.Fatalf("one match: want 200, got %d", w.Code)
	}
	if createCalls != 0 {
		t.Errorf("one match must not insert, create calls = %d", createCalls)
	}
	if got := decodeJSON(t, w)["id"]; got != "existing-1" {
		t.Errorf("body id = %v, want existing-1", got)
	}
	if loc := w.Header().Get("Location"); loc != "http://localhost:9090/fhir/r4/Patient/existing-1" {
		t.Errorf("Location = %q", loc)
	}
}

func TestCreate_IfNoneExist_MultipleMatches412(t *testing.T) {
	ms := &mockStore{}
	ms.conditionalCreateFn = func(context.Context, string, string, map[string]any, func() error) (map[string]any, bool, error) {
		return nil, false, store.MultipleMatchesError{Diagnostics: "If-None-Exist matched 2 resources"}
	}
	h := newRouter(ms)
	w := doWithHeaders(t, h, http.MethodPost, "/fhir/r4/Patient", map[string]any{"resourceType": "Patient"},
		map[string]string{"If-None-Exist": "identifier=urn:x|1"})
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("many matches: want 412, got %d body=%s", w.Code, w.Body.String())
	}
}
