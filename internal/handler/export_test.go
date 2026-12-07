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

package handler_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/exportstore"
	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/store"
)

const exportJobID = "0b8f6c1e-3f4a-4b1c-9d2e-5a6b7c8d9e0f"

func exportRouter(ms *mockStore) http.Handler {
	return newRouter(ms, handler.Options{ExportEnabled: true})
}

func TestExport_DisabledRoutesAre404(t *testing.T) {
	h := newRouter(&mockStore{})
	for _, req := range []struct{ method, path string }{
		{http.MethodGet, "/fhir/r4/$export"},
		{http.MethodPost, "/fhir/r4/$export"},
		{http.MethodGet, "/fhir/r4/_operations/export/" + exportJobID},
		{http.MethodDelete, "/fhir/r4/_operations/export/" + exportJobID},
		{http.MethodGet, "/fhir/r4/_operations/export/" + exportJobID + "/files/f1"},
		{http.MethodGet, "/fhir/r4/Patient/$export"},
		{http.MethodGet, "/fhir/r4/Group/g1/$export"},
		{http.MethodGet, "/fhir/r4/Patient/p1/$export"},
	} {
		if w := do(t, h, req.method, req.path, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: status = %d, want 404", req.method, req.path, w.Code)
		}
	}
}

func TestExportKickoff_Accepted(t *testing.T) {
	var got store.ExportOptions
	ms := &mockStore{startExportFn: func(_ context.Context, o store.ExportOptions) (store.ExportJob, error) {
		got = o
		return store.ExportJob{ID: exportJobID, Status: store.ExportQueued}, nil
	}}
	w := doWithHeaders(t, exportRouter(ms), http.MethodGet, "/fhir/r4/$export?_outputFormat=application%2Ffhir%2Bndjson", nil,
		map[string]string{"Accept": "application/fhir+json", "Prefer": "respond-async"})
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Content-Location"); loc != "http://localhost:9090/fhir/r4/_operations/export/"+exportJobID {
		t.Errorf("Content-Location = %q", loc)
	}
	if got.RequestURL != "http://localhost:9090/fhir/r4/$export?_outputFormat=application%2Ffhir%2Bndjson" {
		t.Errorf("RequestURL = %q", got.RequestURL)
	}
	if len(got.Ignored) != 0 {
		t.Errorf("Ignored = %v, want none", got.Ignored)
	}
}

func TestExportKickoff_TenantStatusURL(t *testing.T) {
	ms := &mockStore{startExportFn: func(context.Context, store.ExportOptions) (store.ExportJob, error) {
		return store.ExportJob{ID: exportJobID}, nil
	}}
	w := do(t, exportRouter(ms), http.MethodGet, "/t/acme/fhir/r4/$export", nil)
	if loc := w.Header().Get("Content-Location"); loc != "http://localhost:9090/t/acme/fhir/r4/_operations/export/"+exportJobID {
		t.Errorf("Content-Location = %q", loc)
	}
}

// The IG makes Accept and Prefer SHOULDs for clients: missing headers are
// accepted, all three _outputFormat spellings are accepted, and "+" survives
// query decoding when encoded.
func TestExportKickoff_HeadersAndOutputFormats(t *testing.T) {
	ms := &mockStore{startExportFn: func(context.Context, store.ExportOptions) (store.ExportJob, error) {
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	for _, path := range []string{
		"/fhir/r4/$export",
		"/fhir/r4/$export?_outputFormat=application%2Ffhir%2Bndjson",
		"/fhir/r4/$export?_outputFormat=application/fhir+ndjson", // unencoded "+"
		"/fhir/r4/$export?_outputFormat=application/ndjson",
		"/fhir/r4/$export?_outputFormat=ndjson",
	} {
		if w := do(t, h, http.MethodGet, path, nil); w.Code != http.StatusAccepted {
			t.Errorf("GET %s: status = %d, want 202: %s", path, w.Code, w.Body.String())
		}
	}
	w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/$export", nil, map[string]string{"Accept": "text/html"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("Accept text/html: status = %d, want 400", w.Code)
	}
}

func TestExportKickoff_UnsupportedParams(t *testing.T) {
	var got store.ExportOptions
	ms := &mockStore{startExportFn: func(_ context.Context, o store.ExportOptions) (store.ExportJob, error) {
		got = o
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	for _, path := range []string{"/fhir/r4/$export?_until=2024-01-01T00:00:00Z", "/fhir/r4/$export?_outputFormat=text/csv"} {
		w := do(t, h, http.MethodGet, path, nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET %s: status = %d, want 400", path, w.Code)
		}
		if body := decodeJSON(t, w); body["resourceType"] != "OperationOutcome" {
			t.Errorf("GET %s: body is not an OperationOutcome", path)
		}
	}

	w := doWithHeaders(t, h, http.MethodGet, "/fhir/r4/$export?_type=Patient&_until=2024-01-01T00:00:00Z", nil,
		map[string]string{"Prefer": "respond-async, handling=lenient"})
	if w.Code != http.StatusAccepted {
		t.Fatalf("lenient: status = %d, want 202: %s", w.Code, w.Body.String())
	}
	if want := []string{"_type", "_until"}; !reflect.DeepEqual(got.Ignored, want) {
		t.Errorf("Ignored = %v, want %v", got.Ignored, want)
	}
}

func TestExportKickoff_Post(t *testing.T) {
	var got store.ExportOptions
	ms := &mockStore{startExportFn: func(_ context.Context, o store.ExportOptions) (store.ExportJob, error) {
		got = o
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	w := do(t, h, http.MethodPost, "/fhir/r4/$export", map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{map[string]any{"name": "_outputFormat", "valueString": "application/fhir+ndjson"}},
	})
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", w.Code, w.Body.String())
	}
	if got.RequestURL != "http://localhost:9090/fhir/r4/$export" {
		t.Errorf("RequestURL = %q, want the URL without parameters", got.RequestURL)
	}
	if w := do(t, h, http.MethodPost, "/fhir/r4/$export", nil); w.Code != http.StatusAccepted {
		t.Errorf("empty POST: status = %d, want 202", w.Code)
	}
	w = do(t, h, http.MethodPost, "/fhir/r4/$export", map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{map[string]any{"name": "patient", "valueReference": map[string]any{"reference": "Patient/1"}}},
	})
	if w.Code != http.StatusBadRequest {
		t.Errorf("unsupported POST parameter: status = %d, want 400", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/fhir/r4/$export", map[string]any{"resourceType": "Patient"}); w.Code != http.StatusBadRequest {
		t.Errorf("non-Parameters body: status = %d, want 400", w.Code)
	}
}

func TestExportKickoff_InProgressIs429(t *testing.T) {
	ms := &mockStore{startExportFn: func(context.Context, store.ExportOptions) (store.ExportJob, error) {
		return store.ExportJob{}, store.ExportInProgressError{}
	}}
	w := do(t, exportRouter(ms), http.MethodGet, "/fhir/r4/$export", nil)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Errorf("status = %d, Retry-After = %q; want 429 with Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
}

func TestExportStatus(t *testing.T) {
	txTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	future, past := time.Now().Add(time.Hour), time.Now().Add(-time.Minute)
	jobs := map[string]store.ExportJob{
		"running": {ID: exportJobID, Status: store.ExportRunning, ResourcesExported: 42},
		"done": {ID: exportJobID, Status: store.ExportCompleted, TransactionTime: txTime, ExpiresAt: &future,
			RequestURL: "http://localhost:9090/fhir/r4/$export",
			Files: []store.ExportFile{
				{ID: "f1", Kind: "output", ResourceType: "Patient", Count: 3},
				{ID: "e1", Kind: "error", ResourceType: "OperationOutcome", Count: 1},
			}},
		"expired":   {ID: exportJobID, Status: store.ExportCompleted, ExpiresAt: &past},
		"failed":    {ID: exportJobID, Status: store.ExportFailed, Error: "boom"},
		"cancelled": {ID: exportJobID, Status: store.ExportCancelled},
	}
	var current string
	ms := &mockStore{getExportFn: func(context.Context, string, string) (store.ExportJob, error) { return jobs[current], nil }}
	h := exportRouter(ms)
	status := func(name string) *httptest.ResponseRecorder {
		current = name
		return do(t, h, http.MethodGet, "/fhir/r4/_operations/export/"+exportJobID, nil)
	}

	if w := status("running"); w.Code != http.StatusAccepted || w.Header().Get("Retry-After") == "" ||
		!strings.Contains(w.Header().Get("X-Progress"), "42") {
		t.Errorf("running: status = %d, headers = %v", w.Code, w.Header())
	}

	w := status("done")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Expires") == "" {
		t.Fatalf("done: status = %d, headers = %v", w.Code, w.Header())
	}
	m := decodeJSON(t, w)
	if m["transactionTime"] != "2026-12-01T10:00:00.000Z" || m["requiresAccessToken"] != true ||
		m["request"] != "http://localhost:9090/fhir/r4/$export" {
		t.Errorf("manifest = %v", m)
	}
	output, _ := m["output"].([]any)
	errs, _ := m["error"].([]any)
	if len(output) != 1 || len(errs) != 1 {
		t.Fatalf("output = %v, error = %v", output, errs)
	}
	if o := output[0].(map[string]any); o["type"] != "Patient" || o["count"] != float64(3) ||
		o["url"] != "http://localhost:9090/fhir/r4/_operations/export/"+exportJobID+"/files/f1" {
		t.Errorf("output[0] = %v", o)
	}

	for name, want := range map[string]int{"expired": 404, "failed": 500, "cancelled": 404} {
		w := status(name)
		if w.Code != want {
			t.Errorf("%s: status = %d, want %d", name, w.Code, want)
		}
		if body := decodeJSON(t, w); body["resourceType"] != "OperationOutcome" {
			t.Errorf("%s: body is not an OperationOutcome", name)
		}
	}

	if w := do(t, exportRouter(&mockStore{}), http.MethodGet, "/fhir/r4/_operations/export/"+exportJobID, nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown job: status = %d, want 404", w.Code)
	}
}

func TestExportCancel(t *testing.T) {
	var cancelled string
	ms := &mockStore{cancelExportFn: func(_ context.Context, id, _ string) error {
		if id != exportJobID {
			return store.NotFoundError{ResourceType: "export job", ResourceID: id}
		}
		cancelled = id
		return nil
	}}
	h := exportRouter(ms)
	if w := do(t, h, http.MethodDelete, "/fhir/r4/_operations/export/"+exportJobID, nil); w.Code != http.StatusAccepted || cancelled != exportJobID {
		t.Errorf("status = %d, cancelled = %q; want 202", w.Code, cancelled)
	}
	if w := do(t, h, http.MethodDelete, "/fhir/r4/_operations/export/other", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown job: status = %d, want 404", w.Code)
	}
}

func TestExportFile_ServesNDJSONWithRanges(t *testing.T) {
	files, err := exportstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := exportstore.Key("default", exportJobID, "f1")
	fw, _ := files.Create(context.Background(), key)
	io.WriteString(fw, "{\"resourceType\":\"Patient\",\"id\":\"a\"}\n")
	fw.Commit()
	// Like the store: a file missing from storage is a 404.
	ms := &mockStore{openExportFileFn: func(ctx context.Context, jobID, fileID, _ string) (exportstore.File, error) {
		f, err := files.Open(ctx, exportstore.Key("default", jobID, fileID))
		if errors.Is(err, exportstore.ErrNotFound) {
			return nil, store.NotFoundError{ResourceType: "export file", ResourceID: fileID}
		}
		return f, err
	}}
	h := exportRouter(ms)
	path := "/fhir/r4/_operations/export/" + exportJobID + "/files/f1"

	w := do(t, h, http.MethodGet, path, nil)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/fhir+ndjson" ||
		w.Body.String() != "{\"resourceType\":\"Patient\",\"id\":\"a\"}\n" {
		t.Errorf("status = %d, type = %q, body = %q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	w = doWithHeaders(t, h, http.MethodGet, path, nil, map[string]string{"Range": "bytes=0-0"})
	if w.Code != http.StatusPartialContent || w.Header().Get("Content-Range") != "bytes 0-0/36" {
		t.Errorf("range: status = %d, Content-Range = %q", w.Code, w.Header().Get("Content-Range"))
	}
	if w := do(t, h, http.MethodGet, "/fhir/r4/_operations/export/"+exportJobID+"/files/missing", nil); w.Code != http.StatusNotFound {
		t.Errorf("missing file: status = %d, want 404", w.Code)
	}
}

// With client binding on, every export route requires the client header
// (strict), and passes its value to the store so jobs are scoped to it.
func TestExport_ClientBinding(t *testing.T) {
	var got []string
	ms := &mockStore{
		startExportFn: func(_ context.Context, o store.ExportOptions) (store.ExportJob, error) {
			got = append(got, "start:"+o.ClientID)
			return store.ExportJob{ID: exportJobID}, nil
		},
		getExportFn: func(_ context.Context, _, client string) (store.ExportJob, error) {
			got = append(got, "get:"+client)
			return store.ExportJob{ID: exportJobID, Status: store.ExportRunning}, nil
		},
		cancelExportFn: func(_ context.Context, _, client string) error {
			got = append(got, "cancel:"+client)
			return nil
		},
		openExportFileFn: func(_ context.Context, _, fileID, client string) (exportstore.File, error) {
			got = append(got, "file:"+client)
			return nil, store.NotFoundError{ResourceType: "export file", ResourceID: fileID}
		},
	}
	h := newRouter(ms, handler.Options{ExportEnabled: true, ExportClientIDHeader: "X-Client-Id"})
	routes := []struct{ method, path string }{
		{http.MethodGet, "/fhir/r4/$export"},
		{http.MethodGet, "/fhir/r4/_operations/export/" + exportJobID},
		{http.MethodDelete, "/fhir/r4/_operations/export/" + exportJobID},
		{http.MethodGet, "/fhir/r4/_operations/export/" + exportJobID + "/files/f1"},
	}
	for _, rt := range routes {
		w := do(t, h, rt.method, rt.path, nil)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without the header: status = %d, want 401", rt.method, rt.path, w.Code)
		}
		if body := decodeJSON(t, w); body["resourceType"] != "OperationOutcome" {
			t.Errorf("%s %s: body is not an OperationOutcome", rt.method, rt.path)
		}
	}
	if len(got) != 0 {
		t.Fatalf("store called without a client ID: %v", got)
	}
	for _, rt := range routes {
		doWithHeaders(t, h, rt.method, rt.path, nil, map[string]string{"X-Client-Id": " client-a "})
	}
	want := []string{"start:client-a", "get:client-a", "cancel:client-a", "file:client-a"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("store calls = %v, want %v", got, want)
	}

	// Binding off (the default): no header needed, and jobs carry no client ID.
	got = nil
	off := newRouter(ms, handler.Options{ExportEnabled: true})
	for _, rt := range routes {
		do(t, off, rt.method, rt.path, nil)
	}
	if want := []string{"start:", "get:", "cancel:", "file:"}; !reflect.DeepEqual(got, want) {
		t.Errorf("binding off: store calls = %v, want %v", got, want)
	}
}

func TestExport_CapabilityStatement(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		h := newRouter(&mockStore{}, handler.Options{ExportEnabled: enabled})
		cs := decodeJSON(t, do(t, h, http.MethodGet, "/fhir/r4/metadata", nil))
		instantiates, _ := cs["instantiates"].([]any)
		hasOp := false
		rest := cs["rest"].([]any)[0].(map[string]any)
		for _, op := range rest["operation"].([]any) {
			if op.(map[string]any)["name"] == "export" {
				hasOp = true
			}
		}
		// Each field on its own: with export disabled, neither may remain.
		wantInstantiates := 0
		if enabled {
			wantInstantiates = 1
		}
		if len(instantiates) != wantInstantiates {
			t.Errorf("enabled=%v: instantiates = %v, want %d entries", enabled, instantiates, wantInstantiates)
		}
		if hasOp != enabled {
			t.Errorf("enabled=%v: export operation present = %v", enabled, hasOp)
		}
	}
}

// Parameter edge cases: an unsupported parameter with an empty value is still
// rejected, a Parameters body must carry an array, and an oversized body is
// 413 as on every other route.
func TestExportKickoff_ParameterEdgeCases(t *testing.T) {
	ms := &mockStore{startExportFn: func(context.Context, store.ExportOptions) (store.ExportJob, error) {
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	if w := do(t, h, http.MethodGet, "/fhir/r4/$export?unknown=", nil); w.Code != http.StatusBadRequest {
		t.Errorf("GET ?unknown=: status = %d, want 400", w.Code)
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/$export", map[string]any{
		"resourceType": "Parameters",
		"parameter":    map[string]any{"name": "_type", "valueString": "Patient"},
	})
	if w.Code != http.StatusBadRequest {
		t.Errorf("non-array parameter: status = %d, want 400", w.Code)
	}

	small := newRouter(ms, handler.Options{ExportEnabled: true, MaxRequestBodyBytes: 64})
	w = do(t, small, http.MethodPost, "/fhir/r4/$export", map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{"name": "_outputFormat",
			"valueString": strings.Repeat("x", 200)}},
	})
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: status = %d, want 413", w.Code)
	}
}

func TestExportKickoff_Since(t *testing.T) {
	var got store.ExportOptions
	ms := &mockStore{startExportFn: func(_ context.Context, o store.ExportOptions) (store.ExportJob, error) {
		got = o
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, path := range []string{
		"/fhir/r4/$export?_since=2026-12-01T00:00:00Z",
		"/fhir/r4/$export?_since=2026-12-01T05:30:00%2B05:30",
		"/fhir/r4/$export?_since=2026-12-01T05:30:00+05:30", // unencoded "+"
		"/fhir/r4/Patient/$export?_since=2026-12-01T00:00:00.000Z",
	} {
		got = store.ExportOptions{}
		w := do(t, h, http.MethodGet, path, nil)
		if w.Code != http.StatusAccepted || got.Since == nil || !got.Since.Equal(want) {
			t.Errorf("GET %s: status = %d, Since = %v; want 202 and %v", path, w.Code, got.Since, want)
		}
	}
	got = store.ExportOptions{}
	w := do(t, h, http.MethodPost, "/fhir/r4/$export", map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{map[string]any{"name": "_since", "valueInstant": "2026-12-01T00:00:00Z"}},
	})
	if w.Code != http.StatusAccepted || got.Since == nil || !got.Since.Equal(want) {
		t.Errorf("POST _since: status = %d, Since = %v", w.Code, got.Since)
	}
	for _, path := range []string{
		"/fhir/r4/$export?_since=2026-12-01",          // a date, not an instant
		"/fhir/r4/$export?_since=2026-12-01T00:00:00", // no timezone
		"/fhir/r4/$export?_since=yesterday",
		"/fhir/r4/$export?_since=",
		"/fhir/r4/$export?_since=2026-12-01T00:00:00Z&_since=2026-12-02T00:00:00Z",
	} {
		if w := do(t, h, http.MethodGet, path, nil); w.Code != http.StatusBadRequest {
			t.Errorf("GET %s: status = %d, want 400", path, w.Code)
		}
	}

	// Under lenient handling a malformed _since is ignored and reported.
	got = store.ExportOptions{}
	w = doWithHeaders(t, h, http.MethodGet, "/fhir/r4/$export?_since=2026-12-01", nil,
		map[string]string{"Prefer": "respond-async, handling=lenient"})
	if w.Code != http.StatusAccepted || got.Since != nil || !reflect.DeepEqual(got.Ignored, []string{"_since=2026-12-01"}) {
		t.Errorf("lenient malformed _since: status = %d, Since = %v, Ignored = %v", w.Code, got.Since, got.Ignored)
	}
}

// XML decodes a single repeating element as an object, so a one-parameter XML
// body must be accepted; JSON still has to send an array.
func TestExportKickoff_XMLSingleParameter(t *testing.T) {
	ms := &mockStore{startExportFn: func(context.Context, store.ExportOptions) (store.ExportJob, error) {
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	req := httptest.NewRequest(http.MethodPost, "/fhir/r4/$export", strings.NewReader(
		`<Parameters xmlns="http://hl7.org/fhir"><parameter><name value="_outputFormat"/>`+
			`<valueString value="application/fhir+ndjson"/></parameter></Parameters>`))
	req.Header.Set("Content-Type", "application/fhir+xml")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Errorf("XML single parameter: status = %d, want 202: %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, "/fhir/r4/$export", map[string]any{
		"resourceType": "Parameters",
		"parameter":    map[string]any{"name": "_outputFormat", "valueString": "ndjson"},
	}); w.Code != http.StatusBadRequest {
		t.Errorf("JSON object parameter: status = %d, want 400", w.Code)
	}
}

// Patient/$export, Group/[id]/$export, and Patient/[id]/$export reach the
// store with the right level and scope; other types are not supported.
func TestExportKickoff_Levels(t *testing.T) {
	var got store.ExportOptions
	ms := &mockStore{startExportFn: func(_ context.Context, o store.ExportOptions) (store.ExportJob, error) {
		got = o
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	for _, tc := range []struct {
		path string
		want store.ExportOptions
	}{
		{"/fhir/r4/Patient/$export", store.ExportOptions{Level: store.ExportLevelPatient,
			RequestURL: "http://localhost:9090/fhir/r4/Patient/$export"}},
		{"/fhir/r4/Group/g1/$export", store.ExportOptions{Level: store.ExportLevelGroup, GroupID: "g1",
			RequestURL: "http://localhost:9090/fhir/r4/Group/g1/$export"}},
		{"/fhir/r4/Patient/p1/$export", store.ExportOptions{Level: store.ExportLevelPatient, PatientIDs: []string{"p1"},
			PatientInstance: true, RequestURL: "http://localhost:9090/fhir/r4/Patient/p1/$export"}},
		{"/t/acme/fhir/r4/Group/g1/$export", store.ExportOptions{Level: store.ExportLevelGroup, GroupID: "g1",
			RequestURL: "http://localhost:9090/t/acme/fhir/r4/Group/g1/$export"}},
	} {
		got = store.ExportOptions{}
		w := do(t, h, http.MethodGet, tc.path, nil)
		if w.Code != http.StatusAccepted {
			t.Errorf("GET %s: status = %d, want 202: %s", tc.path, w.Code, w.Body.String())
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("GET %s: options = %+v, want %+v", tc.path, got, tc.want)
		}
	}
	for _, path := range []string{"/fhir/r4/Observation/$export", "/fhir/r4/Observation/o1/$export"} {
		w := do(t, h, http.MethodGet, path, nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET %s: status = %d, want 400", path, w.Code)
		}
		if body := decodeJSON(t, w); body["resourceType"] != "OperationOutcome" {
			t.Errorf("GET %s: body is not an OperationOutcome", path)
		}
	}
}

// The patient parameter is accepted only in a POST to Patient/$export or
// Group/[id]/$export, and must reference Patients.
func TestExportKickoff_PatientParameter(t *testing.T) {
	var got store.ExportOptions
	ms := &mockStore{startExportFn: func(_ context.Context, o store.ExportOptions) (store.ExportJob, error) {
		got = o
		return store.ExportJob{ID: exportJobID}, nil
	}}
	h := exportRouter(ms)
	params := func(refs ...string) map[string]any {
		var ps []any
		for _, ref := range refs {
			ps = append(ps, map[string]any{"name": "patient", "valueReference": map[string]any{"reference": ref}})
		}
		return map[string]any{"resourceType": "Parameters", "parameter": ps}
	}

	for _, path := range []string{"/fhir/r4/Patient/$export", "/fhir/r4/Group/g1/$export"} {
		got = store.ExportOptions{}
		w := do(t, h, http.MethodPost, path, params("Patient/a", "Patient/b"))
		if w.Code != http.StatusAccepted || !reflect.DeepEqual(got.PatientIDs, []string{"a", "b"}) {
			t.Errorf("POST %s: status = %d, PatientIDs = %v; want 202 and [a b]", path, w.Code, got.PatientIDs)
		}
	}
	for name, req := range map[string]struct {
		method, path string
		body         any
	}{
		"GET query":          {http.MethodGet, "/fhir/r4/Patient/$export?patient=Patient/a", nil},
		"system level":       {http.MethodPost, "/fhir/r4/$export", params("Patient/a")},
		"patient instance":   {http.MethodPost, "/fhir/r4/Patient/p1/$export", params("Patient/a")},
		"not a Patient":      {http.MethodPost, "/fhir/r4/Patient/$export", params("Observation/1")},
		"not a reference":    {http.MethodPost, "/fhir/r4/Patient/$export", params("a")},
		"absolute or nested": {http.MethodPost, "/fhir/r4/Patient/$export", params("Patient/a/_history/1")},
	} {
		if w := do(t, h, req.method, req.path, req.body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, w.Code)
		}
	}
}

// A missing Group or patient is reported as the store says: 404 for an
// unknown Group or Patient/[id], 400 for a bad patient parameter.
func TestExportKickoff_StoreErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{store.NotFoundError{ResourceType: "Group", ResourceID: "g1"}, http.StatusNotFound},
		{&store.InvalidParamError{Msg: "Patient/x is not a member of Group/g1"}, http.StatusBadRequest},
	} {
		ms := &mockStore{startExportFn: func(context.Context, store.ExportOptions) (store.ExportJob, error) {
			return store.ExportJob{}, tc.err
		}}
		if w := do(t, exportRouter(ms), http.MethodGet, "/fhir/r4/Group/g1/$export", nil); w.Code != tc.want {
			t.Errorf("%v: status = %d, want %d", tc.err, w.Code, tc.want)
		}
	}
}
