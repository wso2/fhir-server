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
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/store"
)

// conditionalLastUpdated has a fractional second so If-Modified-Since, which
// is an HTTP-date, must be compared at the same one-second resolution as
// Last-Modified. A raw timestamp compare would treat this instant as newer
// than the validator the server itself sends.
const conditionalLastUpdated = "2024-06-01T12:00:00.900Z"

func conditionalTimes(t *testing.T) (lastMod, earlier string) {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, conditionalLastUpdated)
	if err != nil {
		t.Fatal(err)
	}
	mod := parsed.UTC().Truncate(time.Second)
	return mod.Format(http.TimeFormat), mod.Add(-time.Second).Format(http.TimeFormat)
}

func conditionalPatient(lastUpdated string) map[string]any {
	meta := map[string]any{"versionId": "3"}
	if lastUpdated != "" {
		meta["lastUpdated"] = lastUpdated
	}
	return map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"active":       true,
		"meta":         meta,
	}
}

func conditionalReadRouter(resource map[string]any) http.Handler {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, _, _ string) (map[string]any, error) {
		return resource, nil
	}
	ms.getVersionFn = func(_ context.Context, _, _ string, _ int) (map[string]any, error) {
		return resource, nil
	}
	return newRouter(ms)
}

func TestConditionalRead_IfNoneMatch(t *testing.T) {
	lastMod, _ := conditionalTimes(t)
	h := conditionalReadRouter(conditionalPatient(conditionalLastUpdated))

	tests := []struct {
		name       string
		header     string
		wantStatus int
	}{
		{"weak etag", `W/"3"`, http.StatusNotModified},
		{"strong etag weak-compares", `"3"`, http.StatusNotModified},
		{"unquoted", "3", http.StatusNotModified},
		{"unquoted weak", "W/3", http.StatusNotModified},
		{"list containing current", `W/"1", W/"3"`, http.StatusNotModified},
		{"star", "*", http.StatusNotModified},
		{"stale", `W/"2"`, http.StatusOK},
		{"list of other versions", `W/"1", W/"2"`, http.StatusOK},
		{"weak prefix is case-sensitive", `w/"3"`, http.StatusOK},
		{"star mixed with a miss does not match all", `*, W/"1"`, http.StatusOK},
		{"comma inside a quoted tag", `W/"1,3,5"`, http.StatusOK},
		{"list after a quoted tag with a comma", `W/"1,2", W/"3"`, http.StatusNotModified},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
				"If-None-Match": tc.header,
			})
			assertConditionalRead(t, w, tc.wantStatus, `W/"3"`, lastMod)
		})
	}
}

func TestConditionalRead_IfModifiedSince(t *testing.T) {
	lastMod, earlier := conditionalTimes(t)
	h := conditionalReadRouter(conditionalPatient(conditionalLastUpdated))

	t.Run("equal to Last-Modified", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
			"If-Modified-Since": lastMod,
		})
		assertConditionalRead(t, w, http.StatusNotModified, `W/"3"`, lastMod)
	})
	t.Run("before Last-Modified", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
			"If-Modified-Since": earlier,
		})
		assertConditionalRead(t, w, http.StatusOK, `W/"3"`, lastMod)
	})
	t.Run("invalid date is ignored", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
			"If-Modified-Since": "yesterday",
		})
		assertConditionalRead(t, w, http.StatusOK, `W/"3"`, lastMod)
	})
	t.Run("no lastUpdated is ignored", func(t *testing.T) {
		h := conditionalReadRouter(conditionalPatient(""))
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
			"If-Modified-Since": lastMod,
		})
		assertConditionalRead(t, w, http.StatusOK, `W/"3"`, "")
	})
}

func TestConditionalRead_IfNoneMatchReplacesIfModifiedSince(t *testing.T) {
	lastMod, earlier := conditionalTimes(t)
	h := conditionalReadRouter(conditionalPatient(conditionalLastUpdated))

	t.Run("stale etag wins over a fresh date", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
			"If-None-Match":     `W/"1"`,
			"If-Modified-Since": lastMod,
		})
		assertConditionalRead(t, w, http.StatusOK, `W/"3"`, lastMod)
	})
	t.Run("matching etag wins over an older date", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
			"If-None-Match":     `W/"3"`,
			"If-Modified-Since": earlier,
		})
		assertConditionalRead(t, w, http.StatusNotModified, `W/"3"`, lastMod)
	})
	t.Run("empty If-None-Match does not suppress If-Modified-Since", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
			"If-None-Match":     "  ",
			"If-Modified-Since": lastMod,
		})
		assertConditionalRead(t, w, http.StatusNotModified, `W/"3"`, lastMod)
	})
}

func TestConditionalRead_VReadUsesThatVersion(t *testing.T) {
	lastMod, _ := conditionalTimes(t)
	h := conditionalReadRouter(conditionalPatient(conditionalLastUpdated))

	t.Run("etag of the returned version", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1/_history/1", nil, map[string]string{
			"If-None-Match": `W/"3"`,
		})
		assertConditionalRead(t, w, http.StatusNotModified, `W/"3"`, lastMod)
	})
	t.Run("url version is not the validator", func(t *testing.T) {
		// The path names version 1, but the representation's versionId is 3.
		// The validator is the representation, which is also what ETag carries.
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1/_history/1", nil, map[string]string{
			"If-None-Match": `W/"1"`,
		})
		assertConditionalRead(t, w, http.StatusOK, `W/"3"`, lastMod)
	})
	t.Run("modified since", func(t *testing.T) {
		w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1/_history/3", nil, map[string]string{
			"If-Modified-Since": lastMod,
		})
		assertConditionalRead(t, w, http.StatusNotModified, `W/"3"`, lastMod)
	})
}

func TestConditionalRead_NotModifiedHasValidatorsAndNoBody(t *testing.T) {
	lastMod, _ := conditionalTimes(t)
	h := conditionalReadRouter(conditionalPatient(conditionalLastUpdated))
	w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
		"Accept":        "application/fhir+xml",
		"If-None-Match": `W/"3"`,
	})
	assertConditionalRead(t, w, http.StatusNotModified, `W/"3"`, lastMod)
	if ct := w.Header().Get("Content-Type"); ct != "" {
		t.Errorf("Content-Type = %q, want none", ct)
	}
}

func TestConditionalRead_MultipleIfNoneMatchFields(t *testing.T) {
	lastMod, _ := conditionalTimes(t)
	h := conditionalReadRouter(conditionalPatient(conditionalLastUpdated))
	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Patient/p1", nil)
	req.Header.Add("If-None-Match", `W/"1"`)
	req.Header.Add("If-None-Match", `W/"3"`)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	assertConditionalRead(t, w, http.StatusNotModified, `W/"3"`, lastMod)
}

func TestConditionalRead_MissingAndDeletedStayErrors(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		return nil, store.NotFoundError{ResourceType: rt, ResourceID: id}
	}
	h := newRouter(ms)
	w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/missing", nil, map[string]string{
		"If-None-Match": "*",
	})
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing: want 404, got %d", w.Code)
	}

	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		return nil, store.GoneError{ResourceType: rt, ResourceID: id}
	}
	w = doWithHeaders(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil, map[string]string{
		"If-None-Match":     "*",
		"If-Modified-Since": "Sat, 01 Jun 2024 12:00:00 GMT",
	})
	if w.Code != http.StatusGone {
		t.Fatalf("deleted: want 410, got %d", w.Code)
	}
}

func TestConditionalRead_IgnoredOnSearchAndHistory(t *testing.T) {
	ms := &mockStore{}
	ms.searchFn = func(context.Context, store.SearchParams) (store.SearchResult, error) {
		return store.SearchResult{Total: -1, PageSize: 20}, nil
	}
	ms.getHistoryFn = func(context.Context, string, string) ([]store.HistoryEntry, error) {
		return []store.HistoryEntry{{
			VersionID: 3,
			Operation: "PUT",
			Resource:  conditionalPatient(conditionalLastUpdated),
		}}, nil
	}
	h := newRouter(ms)
	for _, path := range []string{"/fhir/r4/Patient", "/fhir/r4/Patient/p1/_history"} {
		w := doWithHeaders(t, h, http.MethodGet, path, nil, map[string]string{
			"If-None-Match": "*",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("%s: want 200, got %d", path, w.Code)
		}
		if w.Body.Len() == 0 {
			t.Fatalf("%s: conditional headers must not strip the body", path)
		}
	}
}

func TestMetadata_AdvertisesConditionalRead(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "name", ParamType: "string"})
	var ready atomic.Int32
	ready.Store(1)
	h := handler.NewRouter(&mockStore{}, nil, reg, "http://localhost:9090/fhir/r4", &ready)

	w := do(t, h, http.MethodGet, "/fhir/r4/metadata", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	rest, _ := body["rest"].([]any)
	if len(rest) == 0 {
		t.Fatal("rest is empty")
	}
	r0, _ := rest[0].(map[string]any)
	resources, _ := r0["resource"].([]any)
	var patient map[string]any
	for _, raw := range resources {
		entry, _ := raw.(map[string]any)
		if entry["type"] == "Patient" {
			patient = entry
			break
		}
	}
	if patient == nil {
		t.Fatal("Patient not advertised")
	}
	if patient["conditionalRead"] != "full-support" {
		t.Errorf("conditionalRead = %v, want full-support", patient["conditionalRead"])
	}
}

func assertConditionalRead(t *testing.T, w *httptest.ResponseRecorder, wantStatus int, wantETag, wantLM string) {
	t.Helper()
	if w.Code != wantStatus {
		t.Fatalf("status = %d, want %d, body = %s", w.Code, wantStatus, w.Body.String())
	}
	if got := w.Header().Get("ETag"); got != wantETag {
		t.Errorf("ETag = %q, want %q", got, wantETag)
	}
	if got := w.Header().Get("Last-Modified"); got != wantLM {
		t.Errorf("Last-Modified = %q, want %q", got, wantLM)
	}
	if wantStatus == http.StatusNotModified {
		if w.Body.Len() != 0 {
			t.Errorf("304 body = %q, want empty", w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "" {
			t.Errorf("304 Content-Type = %q, want none", ct)
		}
		return
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "Patient" || body["id"] != "p1" {
		t.Errorf("body = %v, want Patient/p1", body)
	}
}
