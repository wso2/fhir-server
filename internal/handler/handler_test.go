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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/exportstore"
	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/version"
)

// ─── Mock store ───────────────────────────────────────────────────────────────

type mockStore struct {
	startReindexFn      func(context.Context, store.ReindexOptions) (store.ReindexJob, error)
	getReindexFn        func(context.Context, string) (store.ReindexJob, error)
	readFn              func(ctx context.Context, rt, id string) (map[string]any, error)
	getVersionFn        func(ctx context.Context, rt, id string, vid int) (map[string]any, error)
	createFn            func(ctx context.Context, rt string, body map[string]any) (map[string]any, error)
	updateFn            func(ctx context.Context, rt, id string, body map[string]any, ifMatchVersion int) (map[string]any, error)
	updateOrCreateFn    func(ctx context.Context, rt, id string, body map[string]any, ifMatchVersion int) (map[string]any, bool, error)
	patchFn             func(ctx context.Context, rt, id string, patch map[string]any) (map[string]any, error)
	deleteFn            func(ctx context.Context, rt, id string) error
	getHistoryFn        func(ctx context.Context, rt, id string) ([]store.HistoryEntry, error)
	getTypeHistoryFn    func(ctx context.Context, p store.HistoryParams) (store.HistoryResult, error)
	aggregateMetaFn     func(ctx context.Context, resourceType string) (map[string]any, error)
	searchFn            func(ctx context.Context, sp store.SearchParams) (store.SearchResult, error)
	lastNFn             func(ctx context.Context, params map[string][]string, maxN int) (store.SearchResult, error)
	conditionalMatchFn  func(ctx context.Context, rt, rawQuery string) (string, int, error)
	fetchReferencesFn   func(ctx context.Context, rt, id string, reverse bool) ([]map[string]any, error)
	syncSearchParamFn   func(ctx context.Context, body map[string]any) error
	deleteSearchParamFn func(ctx context.Context, id string) error
	executeBundleFn     func(ctx context.Context, bundleType, baseURL string, entries []store.BundleEntryRequest) ([]store.BundleEntryResult, error)
	startExportFn       func(context.Context, store.ExportOptions) (store.ExportJob, error)
	getExportFn         func(ctx context.Context, id, clientID string) (store.ExportJob, error)
	cancelExportFn      func(ctx context.Context, id, clientID string) error
	openExportFileFn    func(ctx context.Context, jobID, fileID, clientID string) (exportstore.File, error)
}

func (m *mockStore) StartExport(ctx context.Context, options store.ExportOptions) (store.ExportJob, error) {
	if m.startExportFn != nil {
		return m.startExportFn(ctx, options)
	}
	return store.ExportJob{}, nil
}
func (m *mockStore) GetExport(ctx context.Context, id, clientID string) (store.ExportJob, error) {
	if m.getExportFn != nil {
		return m.getExportFn(ctx, id, clientID)
	}
	return store.ExportJob{}, store.NotFoundError{ResourceType: "export job", ResourceID: id}
}
func (m *mockStore) CancelExport(ctx context.Context, id, clientID string) error {
	if m.cancelExportFn != nil {
		return m.cancelExportFn(ctx, id, clientID)
	}
	return nil
}
func (m *mockStore) OpenExportFile(ctx context.Context, jobID, fileID, clientID string) (exportstore.File, error) {
	if m.openExportFileFn != nil {
		return m.openExportFileFn(ctx, jobID, fileID, clientID)
	}
	return nil, store.NotFoundError{ResourceType: "export file", ResourceID: fileID}
}

func (m *mockStore) StartReindex(ctx context.Context, options store.ReindexOptions) (store.ReindexJob, error) {
	if m.startReindexFn != nil {
		return m.startReindexFn(ctx, options)
	}
	return store.ReindexJob{}, nil
}
func (m *mockStore) GetReindex(ctx context.Context, id string) (store.ReindexJob, error) {
	if m.getReindexFn != nil {
		return m.getReindexFn(ctx, id)
	}
	return store.ReindexJob{}, nil
}

func (m *mockStore) Read(ctx context.Context, rt, id string) (map[string]any, error) {
	return m.readFn(ctx, rt, id)
}
func (m *mockStore) GetVersion(ctx context.Context, rt, id string, vid int) (map[string]any, error) {
	return m.getVersionFn(ctx, rt, id, vid)
}
func (m *mockStore) Create(ctx context.Context, rt string, body map[string]any) (map[string]any, error) {
	return m.createFn(ctx, rt, body)
}
func (m *mockStore) Update(ctx context.Context, rt, id string, body map[string]any, ifMatchVersion int) (map[string]any, error) {
	return m.updateFn(ctx, rt, id, body, ifMatchVersion)
}
func (m *mockStore) UpdateOrCreate(ctx context.Context, rt, id string, body map[string]any, ifMatchVersion int) (map[string]any, bool, error) {
	return m.updateOrCreateFn(ctx, rt, id, body, ifMatchVersion)
}
func (m *mockStore) Patch(ctx context.Context, rt, id string, patch map[string]any) (map[string]any, error) {
	return m.patchFn(ctx, rt, id, patch)
}
func (m *mockStore) Delete(ctx context.Context, rt, id string) error {
	return m.deleteFn(ctx, rt, id)
}
func (m *mockStore) GetHistory(ctx context.Context, rt, id string) ([]store.HistoryEntry, error) {
	return m.getHistoryFn(ctx, rt, id)
}
func (m *mockStore) GetTypeHistory(ctx context.Context, p store.HistoryParams) (store.HistoryResult, error) {
	if m.getTypeHistoryFn != nil {
		return m.getTypeHistoryFn(ctx, p)
	}
	return store.HistoryResult{}, nil
}
func (m *mockStore) AggregateMeta(ctx context.Context, resourceType string) (map[string]any, error) {
	if m.aggregateMetaFn != nil {
		return m.aggregateMetaFn(ctx, resourceType)
	}
	return map[string]any{}, nil
}
func (m *mockStore) Search(ctx context.Context, sp store.SearchParams) (store.SearchResult, error) {
	return m.searchFn(ctx, sp)
}
func (m *mockStore) LastN(ctx context.Context, params map[string][]string, maxN int) (store.SearchResult, error) {
	if m.lastNFn != nil {
		return m.lastNFn(ctx, params, maxN)
	}
	return store.SearchResult{}, nil
}
func (m *mockStore) ConditionalMatch(ctx context.Context, rt, rawQuery string) (string, int, error) {
	if m.conditionalMatchFn != nil {
		return m.conditionalMatchFn(ctx, rt, rawQuery)
	}
	return "", 0, nil
}
func (m *mockStore) FetchReferences(ctx context.Context, rt, id string, reverse bool) ([]map[string]any, error) {
	return m.fetchReferencesFn(ctx, rt, id, reverse)
}
func (m *mockStore) SyncSearchParameter(ctx context.Context, body map[string]any) error {
	if m.syncSearchParamFn != nil {
		return m.syncSearchParamFn(ctx, body)
	}
	return nil
}
func (m *mockStore) DeleteSearchParameter(ctx context.Context, id string) error {
	if m.deleteSearchParamFn != nil {
		return m.deleteSearchParamFn(ctx, id)
	}
	return nil
}
func (m *mockStore) ExecuteBundle(ctx context.Context, bundleType, baseURL string, entries []store.BundleEntryRequest) ([]store.BundleEntryResult, error) {
	if m.executeBundleFn != nil {
		return m.executeBundleFn(ctx, bundleType, baseURL, entries)
	}
	return nil, nil
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func newRouter(s handler.StoreAPI, opts ...handler.Options) http.Handler {
	var ready atomic.Int32
	ready.Store(1)
	return handler.NewRouter(s, nil, nil, "http://localhost:9090/fhir/r4", &ready, opts...)
}

func do(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	return doWithCT(t, h, method, path, body, "application/fhir+json")
}

func doWithCT(t *testing.T, h http.Handler, method, path string, body any, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func doWithHeaders(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/fhir+json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(w.Body).Decode(&m); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return m
}

// ─── Health endpoints ─────────────────────────────────────────────────────────

func TestHealth_Live(t *testing.T) {
	h := newRouter(&mockStore{})
	w := do(t, h, http.MethodGet, "/health/live", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestHealth_Ready_WhenReady(t *testing.T) {
	h := newRouter(&mockStore{})
	w := do(t, h, http.MethodGet, "/health/ready", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestHealth_Ready_WhenNotReady(t *testing.T) {
	var ready atomic.Int32
	// ready == 0 means not ready
	h := handler.NewRouter(&mockStore{}, nil, nil, "http://localhost/fhir/r4", &ready)
	req := httptest.NewRequest(http.MethodGet, "/health/ready", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", w.Code)
	}
}

// ─── Read ─────────────────────────────────────────────────────────────────────

func TestRead_Found(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		return map[string]any{
			"resourceType": rt,
			"id":           id,
			"meta":         map[string]any{"versionId": "1"},
		}, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	if body["id"] != "p1" {
		t.Errorf("unexpected id: %v", body["id"])
	}
	if w.Header().Get("ETag") == "" {
		t.Error("ETag header should be set")
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options: want nosniff, got %q", got)
	}
}

func TestRead_InternalErrorHidesCause(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, _, _ string) (map[string]any, error) {
		return nil, errors.New(`ERROR: relation "resources" does not exist (SQLSTATE 42P01)`)
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "SQLSTATE") || strings.Contains(w.Body.String(), "relation") {
		t.Errorf("response exposes the underlying error: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "request id ") {
		t.Errorf("response should carry the request id: %s", w.Body.String())
	}
}

func TestRead_NotFound(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		return nil, store.NotFoundError{ResourceType: rt, ResourceID: id}
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/missing", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "OperationOutcome" {
		t.Errorf("want OperationOutcome, got %v", body["resourceType"])
	}
}

// ─── VRead ────────────────────────────────────────────────────────────────────

func TestVRead_Found(t *testing.T) {
	ms := &mockStore{}
	ms.getVersionFn = func(_ context.Context, rt, id string, vid int) (map[string]any, error) {
		return map[string]any{"resourceType": rt, "id": id, "meta": map[string]any{"versionId": "2"}}, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1/_history/2", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestVRead_InvalidVersionID(t *testing.T) {
	h := newRouter(&mockStore{})
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1/_history/not-a-number", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
}

// ─── Create ───────────────────────────────────────────────────────────────────

func TestCreate_Success(t *testing.T) {
	ms := &mockStore{}
	ms.createFn = func(_ context.Context, rt string, body map[string]any) (map[string]any, error) {
		body["id"] = "generated-id"
		body["meta"] = map[string]any{"versionId": "1"}
		return body, nil
	}

	h := newRouter(ms)
	payload := map[string]any{"resourceType": "Patient", "name": []any{map[string]any{"family": "Smith"}}}
	w := do(t, h, http.MethodPost, "/fhir/r4/Patient", payload)
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d", w.Code)
	}
	if w.Header().Get("Location") == "" {
		t.Error("Location header should be set")
	}
}

func TestCreate_InvalidJSON(t *testing.T) {
	h := newRouter(&mockStore{})
	req := httptest.NewRequest(http.MethodPost, "/fhir/r4/Patient", bytes.NewBufferString("not-json"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_Condition_MissingSubject(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{"resourceType": "Condition", "code": map[string]any{"text": "headache"}}
	w := do(t, h, http.MethodPost, "/fhir/r4/Condition", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	issue := body["issue"].([]any)[0].(map[string]any)
	if got := issue["diagnostics"]; got != `missing or empty required field "subject" for Condition` {
		t.Errorf("unexpected diagnostics: %v", got)
	}
}

func TestCreate_RequiredFields_Condition_NullSubject(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{
		"resourceType": "Condition",
		"subject":      nil,
		"code":         map[string]any{"text": "headache"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/Condition", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_Condition_EmptySubjectObject(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{
		"resourceType": "Condition",
		"subject":      map[string]any{},
		"code":         map[string]any{"text": "headache"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/Condition", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_AllergyIntolerance_EmptyPatientArray(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{
		"resourceType": "AllergyIntolerance",
		"patient":      []any{},
		"code":         map[string]any{"text": "peanuts"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/AllergyIntolerance", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_DiagnosticReport_MissingStatus(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{
		"resourceType": "DiagnosticReport",
		"code":         map[string]any{"text": "blood panel"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/DiagnosticReport", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_DiagnosticReport_EmptyStatus(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{
		"resourceType": "DiagnosticReport",
		"status":       "",
		"code":         map[string]any{"text": "blood panel"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/DiagnosticReport", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_DiagnosticReport_MissingCode(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{
		"resourceType": "DiagnosticReport",
		"status":       "final",
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/DiagnosticReport", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_AllergyIntolerance_MissingPatient(t *testing.T) {
	h := newRouter(&mockStore{})
	payload := map[string]any{
		"resourceType": "AllergyIntolerance",
		"code":         map[string]any{"text": "peanuts"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/AllergyIntolerance", payload)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_DiagnosticReport_Valid(t *testing.T) {
	ms := &mockStore{}
	ms.createFn = func(_ context.Context, rt string, body map[string]any) (map[string]any, error) {
		body["id"] = "generated-id"
		body["meta"] = map[string]any{"versionId": "1"}
		return body, nil
	}

	h := newRouter(ms)
	payload := map[string]any{
		"resourceType": "DiagnosticReport",
		"status":       "final",
		"code":         map[string]any{"text": "blood panel"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/DiagnosticReport", payload)
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_Condition_Valid(t *testing.T) {
	ms := &mockStore{}
	ms.createFn = func(_ context.Context, rt string, body map[string]any) (map[string]any, error) {
		body["id"] = "generated-id"
		body["meta"] = map[string]any{"versionId": "1"}
		return body, nil
	}

	h := newRouter(ms)
	payload := map[string]any{
		"resourceType": "Condition",
		"subject":      map[string]any{"reference": "Patient/p1"},
		"code":         map[string]any{"text": "headache"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/Condition", payload)
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d", w.Code)
	}
}

func TestCreate_RequiredFields_AllergyIntolerance_Valid(t *testing.T) {
	ms := &mockStore{}
	ms.createFn = func(_ context.Context, rt string, body map[string]any) (map[string]any, error) {
		body["id"] = "generated-id"
		body["meta"] = map[string]any{"versionId": "1"}
		return body, nil
	}

	h := newRouter(ms)
	payload := map[string]any{
		"resourceType": "AllergyIntolerance",
		"patient":      map[string]any{"reference": "Patient/p1"},
		"code":         map[string]any{"text": "peanuts"},
	}
	w := do(t, h, http.MethodPost, "/fhir/r4/AllergyIntolerance", payload)
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d", w.Code)
	}
}

// ─── Update ───────────────────────────────────────────────────────────────────

func TestUpdate_Success(t *testing.T) {
	ms := &mockStore{}
	ms.updateOrCreateFn = func(_ context.Context, rt, id string, body map[string]any, _ int) (map[string]any, bool, error) {
		body["meta"] = map[string]any{"versionId": "2"}
		return body, false, nil
	}

	h := newRouter(ms)
	payload := map[string]any{"resourceType": "Patient", "id": "p1", "active": true}
	w := do(t, h, http.MethodPut, "/fhir/r4/Patient/p1", payload)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

func TestUpdate_CreatesWhenMissing(t *testing.T) {
	ms := &mockStore{}
	ms.updateOrCreateFn = func(_ context.Context, rt, id string, body map[string]any, _ int) (map[string]any, bool, error) {
		body["meta"] = map[string]any{"versionId": "1"}
		return body, true, nil
	}

	h := newRouter(ms)
	payload := map[string]any{"resourceType": "Patient", "id": "new-id", "active": true}
	w := do(t, h, http.MethodPut, "/fhir/r4/Patient/new-id", payload)
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); !strings.HasSuffix(loc, "/Patient/new-id/_history/1") {
		t.Errorf("want Location ending in /Patient/new-id/_history/1, got %q", loc)
	}
	if et := w.Header().Get("ETag"); et != `W/"1"` {
		t.Errorf(`want ETag W/"1", got %q`, et)
	}
}

func TestUpdate_IfMatchMissingResourceIs404(t *testing.T) {
	ms := &mockStore{}
	ms.updateOrCreateFn = func(_ context.Context, rt, id string, _ map[string]any, ifMatchVersion int) (map[string]any, bool, error) {
		if ifMatchVersion != 2 {
			t.Errorf("want ifMatchVersion=2 passed through, got %d", ifMatchVersion)
		}
		return nil, false, store.NotFoundError{ResourceType: rt, ResourceID: id}
	}

	h := newRouter(ms)
	payload := map[string]any{"resourceType": "Patient", "id": "missing"}
	w := doWithHeaders(t, h, http.MethodPut, "/fhir/r4/Patient/missing", payload,
		map[string]string{"If-Match": `W/"2"`})
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

// ─── $validate: Parameters envelope ─────────────────────────────────────────────

func wrapInParameters(resource map[string]any) map[string]any {
	return map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{map[string]any{"name": "resource", "resource": resource}},
	}
}

func TestValidate_ParametersWrappedValidResource(t *testing.T) {
	h := newRouter(&mockStore{})
	patient := map[string]any{"resourceType": "Patient", "id": "example"}

	for _, path := range []string{"/fhir/r4/Patient/$validate", "/fhir/r4/$validate"} {
		w := do(t, h, http.MethodPost, path, wrapInParameters(patient))
		if w.Code != http.StatusOK {
			t.Errorf("%s: want 200, got %d: %s", path, w.Code, w.Body.String())
		}
	}
}

func TestValidate_ParametersWrappedTypeMismatchIs422(t *testing.T) {
	h := newRouter(&mockStore{})
	obs := map[string]any{"resourceType": "Observation", "code": map[string]any{"text": "x"}}
	w := do(t, h, http.MethodPost, "/fhir/r4/Patient/$validate", wrapInParameters(obs))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d", w.Code)
	}
}

func TestValidate_ParametersWithoutResourceIsRejected(t *testing.T) {
	h := newRouter(&mockStore{})
	w := do(t, h, http.MethodPost, "/fhir/r4/Patient/$validate", map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{},
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "OperationOutcome" {
		t.Fatalf("want OperationOutcome, got %v", body["resourceType"])
	}
}

func TestValidate_ParametersModeDeleteWithoutResourceIsValid(t *testing.T) {
	h := newRouter(&mockStore{})
	w := do(t, h, http.MethodPost, "/fhir/r4/Patient/$validate", map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{map[string]any{"name": "mode", "valueCode": "delete"}},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
}

// ─── Patch ────────────────────────────────────────────────────────────────────

func TestPatch_Success(t *testing.T) {
	ms := &mockStore{}
	ms.patchFn = func(_ context.Context, rt, id string, patch map[string]any) (map[string]any, error) {
		return map[string]any{"resourceType": rt, "id": id, "meta": map[string]any{"versionId": "3"}}, nil
	}

	h := newRouter(ms)
	payload := map[string]any{"active": false}
	w := doWithCT(t, h, http.MethodPatch, "/fhir/r4/Patient/p1", payload, "application/merge-patch+json")
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
}

// ─── Delete ───────────────────────────────────────────────────────────────────

func TestDelete_Success(t *testing.T) {
	ms := &mockStore{}
	ms.deleteFn = func(_ context.Context, rt, id string) error { return nil }

	h := newRouter(ms)
	w := do(t, h, http.MethodDelete, "/fhir/r4/Patient/p1", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("want 204, got %d", w.Code)
	}
}

func TestDelete_NotFound(t *testing.T) {
	ms := &mockStore{}
	ms.deleteFn = func(_ context.Context, rt, id string) error {
		return store.NotFoundError{ResourceType: rt, ResourceID: id}
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodDelete, "/fhir/r4/Patient/missing", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

// ─── Search ───────────────────────────────────────────────────────────────────

func TestSearch_ReturnsBundle(t *testing.T) {
	ms := &mockStore{}
	ms.searchFn = func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
		return store.SearchResult{
			Total: 1,
			Entries: []map[string]any{
				{"resourceType": "Patient", "id": "p1", "meta": map[string]any{"versionId": "1"}},
			},
		}, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient?name=Smith", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "Bundle" {
		t.Errorf("want Bundle, got %v", body["resourceType"])
	}
	if body["type"] != "searchset" {
		t.Errorf("want searchset, got %v", body["type"])
	}
}

func TestSearch_EmptyResult(t *testing.T) {
	ms := &mockStore{}
	ms.searchFn = func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
		return store.SearchResult{Total: 0, Entries: nil}, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Observation", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	total, _ := body["total"].(float64)
	if total != 0 {
		t.Errorf("want total=0, got %v", body["total"])
	}
}

// TestSearch_LinksUseStorePageSize pins that paging links follow the page size
// the store ran with, which search.maxPageSize or search.defaultPageSize can make
// different from _count.
func TestSearch_LinksUseStorePageSize(t *testing.T) {
	for _, tc := range []struct {
		path  string
		total int
	}{
		{"/fhir/r4/Patient?_count=500", -1},
		{"/fhir/r4/Patient", -1},
		{"/fhir/r4/Patient?_count=500&_total=accurate", 5},
	} {
		ms := &mockStore{}
		ms.searchFn = func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
			return store.SearchResult{
				Total:    tc.total,
				PageSize: 2,
				Entries: []map[string]any{
					{"resourceType": "Patient", "id": "p1"},
					{"resourceType": "Patient", "id": "p2"},
				},
			}, nil
		}

		body := decodeJSON(t, do(t, newRouter(ms), http.MethodGet, tc.path, nil))
		var next string
		links, _ := body["link"].([]any)
		for _, l := range links {
			lm, _ := l.(map[string]any)
			if lm["relation"] == "next" {
				next, _ = lm["url"].(string)
			}
		}
		if !strings.Contains(next, "_count=2&_page=2") {
			t.Errorf("%s: next link = %q, want _count=2&_page=2", tc.path, next)
		}
	}
}

// ─── History ──────────────────────────────────────────────────────────────────

func TestHistory_ReturnsBundle(t *testing.T) {
	ms := &mockStore{}
	var got store.HistoryParams
	ms.getTypeHistoryFn = func(_ context.Context, p store.HistoryParams) (store.HistoryResult, error) {
		got = p
		return store.HistoryResult{
			Total: 1,
			Entries: []store.HistoryEntry{
				{VersionID: 1, Operation: "POST", Resource: map[string]any{"resourceType": "Patient", "id": "p1"}},
			},
		}, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1/_history", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	if body["type"] != "history" {
		t.Errorf("want type=history, got %v", body["type"])
	}
	if got.ResourceType != "Patient" || got.ResourceID != "p1" {
		t.Errorf("history params = %+v, want Patient/p1", got)
	}
	if body["total"] != float64(1) {
		t.Errorf("total = %v, want 1", body["total"])
	}
	entries, _ := body["entry"].([]any)
	if len(entries) != 1 {
		t.Errorf("entries = %d, want 1", len(entries))
	}
	rels := historyLinks(t, body)
	if !strings.Contains(rels["self"], "/Patient/p1/_history?") {
		t.Errorf("self = %q, want instance history URL", rels["self"])
	}
}

// TestInstanceHistory_SinceCountPage verifies instance history forwards
// _since, _count, and _page and pages the Bundle the same way type history does.
func TestInstanceHistory_SinceCountPage(t *testing.T) {
	ms := &mockStore{}
	var got store.HistoryParams
	ms.getTypeHistoryFn = func(_ context.Context, p store.HistoryParams) (store.HistoryResult, error) {
		got = p
		return store.HistoryResult{
			Total: 5,
			Entries: []store.HistoryEntry{
				{VersionID: 4, Operation: "PUT", Resource: map[string]any{"resourceType": "Patient", "id": "p1"}},
			},
		}, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1/_history?_since=2020-01-02T03:04:05Z&_count=1&_page=2", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if got.ResourceType != "Patient" || got.ResourceID != "p1" {
		t.Fatalf("params = %+v, want Patient/p1", got)
	}
	if got.Page != 2 || got.PageSize != 1 {
		t.Fatalf("page/size = %d/%d, want 2/1", got.Page, got.PageSize)
	}
	wantSince := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if !got.Since.Equal(wantSince) {
		t.Fatalf("since = %v, want %v", got.Since, wantSince)
	}

	body := decodeJSON(t, w)
	if body["type"] != "history" || body["total"] != float64(5) {
		t.Fatalf("bundle type/total = %v/%v, want history/5", body["type"], body["total"])
	}
	entries, _ := body["entry"].([]any)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want the single page", len(entries))
	}
	rels := historyLinks(t, body)
	for _, rel := range []string{"self", "first", "last", "next", "previous"} {
		if !strings.Contains(rels[rel], "/fhir/r4/Patient/p1/_history?") {
			t.Errorf("%s = %q, want instance history URL", rel, rels[rel])
		}
		if !strings.Contains(rels[rel], "_since=") || !strings.Contains(rels[rel], "_count=1") {
			t.Errorf("%s = %q, want _since and _count preserved", rel, rels[rel])
		}
	}
	if !strings.Contains(rels["self"], "_page=2") {
		t.Errorf("self = %q, want _page=2", rels["self"])
	}
	if !strings.Contains(rels["next"], "_page=3") {
		t.Errorf("next = %q, want _page=3", rels["next"])
	}
	if !strings.Contains(rels["previous"], "_page=1") {
		t.Errorf("previous = %q, want _page=1", rels["previous"])
	}
}

func TestInstanceHistory_IgnoresMalformedSince(t *testing.T) {
	ms := &mockStore{}
	var got store.HistoryParams
	ms.getTypeHistoryFn = func(_ context.Context, p store.HistoryParams) (store.HistoryResult, error) {
		got = p
		return store.HistoryResult{}, nil
	}

	w := do(t, newRouter(ms), http.MethodGet, "/fhir/r4/Patient/p1/_history?_since=yesterday", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	if !got.Since.IsZero() || got.ResourceID != "p1" {
		t.Fatalf("params = %+v, want p1 and a zero since", got)
	}
}

func historyLinks(t *testing.T, bundle map[string]any) map[string]string {
	t.Helper()
	rels := map[string]string{}
	links, _ := bundle["link"].([]any)
	for _, l := range links {
		lm, _ := l.(map[string]any)
		rel, _ := lm["relation"].(string)
		url, _ := lm["url"].(string)
		rels[rel] = url
	}
	return rels
}

// ─── $everything ──────────────────────────────────────────────────────────────

func TestEverything_ReturnsBundle(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		return map[string]any{"resourceType": rt, "id": id, "meta": map[string]any{"versionId": "1"}}, nil
	}
	ms.fetchReferencesFn = func(_ context.Context, rt, id string, reverse bool) ([]map[string]any, error) {
		if !reverse {
			return []map[string]any{
				{"resourceType": "Organization", "id": "org1", "meta": map[string]any{"versionId": "1", "lastUpdated": "2024-01-01T00:00:00Z"}},
			}, nil
		}
		return nil, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1/$everything", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "Bundle" {
		t.Errorf("want Bundle, got %v", body["resourceType"])
	}
	total, _ := body["total"].(float64)
	if total < 2 {
		t.Errorf("expect at least anchor + 1 reference, total=%v", total)
	}
}

func TestEverything_AnchorNotFound(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		return nil, store.NotFoundError{ResourceType: rt, ResourceID: id}
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/missing/$everything", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", w.Code)
	}
}

// ─── Metadata ─────────────────────────────────────────────────────────────────

func TestMetadata_ReturnsCapabilityStatement(t *testing.T) {
	h := newRouter(&mockStore{})
	w := do(t, h, http.MethodGet, "/fhir/r4/metadata", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "CapabilityStatement" {
		t.Errorf("want CapabilityStatement, got %v", body["resourceType"])
	}
	if body["fhirVersion"] != "4.0.1" {
		t.Errorf("want fhirVersion=4.0.1, got %v", body["fhirVersion"])
	}
	software, ok := body["software"].(map[string]any)
	if !ok {
		t.Fatalf("want software object, got %v", body["software"])
	}
	if software["name"] != "WSO2 FHIR Server" {
		t.Errorf("want software.name=WSO2 FHIR Server, got %v", software["name"])
	}
	if software["version"] != version.Current() {
		t.Errorf("want software.version=%s, got %v", version.Current(), software["version"])
	}
}

// ─── Content-Type ─────────────────────────────────────────────────────────────

func TestContentType_IsFHIRJSON(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		return map[string]any{"resourceType": rt, "id": id, "meta": map[string]any{"versionId": "1"}}, nil
	}

	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1", nil)
	ct := w.Header().Get("Content-Type")
	if ct != "application/fhir+json" {
		t.Errorf("want application/fhir+json, got %q", ct)
	}
}

func TestRead_UnknownOperationNotResourceID(t *testing.T) {
	ms := &mockStore{}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		t.Fatalf("store.Read should not be called for operation id %q", id)
		return nil, nil
	}
	h := newRouter(ms)
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/$summary", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "OperationOutcome" {
		t.Fatalf("want OperationOutcome, got %v", body["resourceType"])
	}
	issues, _ := body["issue"].([]any)
	if len(issues) == 0 {
		t.Fatal("expected an issue")
	}
	issue, _ := issues[0].(map[string]any)
	if issue["code"] != "not-supported" {
		t.Errorf("want code not-supported, got %v", issue["code"])
	}
	diag, _ := issue["diagnostics"].(string)
	if !strings.Contains(diag, "$summary") || strings.Contains(diag, "compartment") {
		t.Errorf("diagnostics should name the operation, not compartment: %q", diag)
	}
}

func TestCompartmentSearch_UnknownOperationNotCompartmentType(t *testing.T) {
	h := newRouter(&mockStore{})
	w := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1/$summary", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	issues, _ := body["issue"].([]any)
	issue, _ := issues[0].(map[string]any)
	diag, _ := issue["diagnostics"].(string)
	if issue["code"] != "not-supported" {
		t.Errorf("want code not-supported, got %v", issue["code"])
	}
	if !strings.Contains(diag, "$summary") {
		t.Errorf("diagnostics should mention $summary: %q", diag)
	}
	if strings.Contains(diag, "compartment") {
		t.Errorf("must not look like a compartment error: %q", diag)
	}
}

var searchFailures = []struct {
	err  error
	want int
}{
	{&store.InvalidParamError{Msg: "invalid date value"}, http.StatusBadRequest},
	{&store.UnsupportedParamError{Msg: "not supported"}, http.StatusBadRequest},
	{errors.New("connection refused"), http.StatusInternalServerError},
}

// TestCompartmentSearch_ReportsSearchErrors pins that a failed search is reported
// instead of looking like an empty compartment.
func TestCompartmentSearch_ReportsSearchErrors(t *testing.T) {
	for _, tc := range searchFailures {
		ms := &mockStore{}
		ms.searchFn = func(context.Context, store.SearchParams) (store.SearchResult, error) {
			return store.SearchResult{}, tc.err
		}
		w := do(t, newRouter(ms), http.MethodGet, "/fhir/r4/Patient/p1/Observation?date=garbage", nil)
		if w.Code != tc.want {
			t.Errorf("%v: want %d, got %d body=%s", tc.err, tc.want, w.Code, w.Body.String())
		}
	}
}

// TestConditional_BadCriteriaReturns400 pins that criteria the search rejects are
// the client's error on all three conditional interactions, not a server failure.
func TestConditional_BadCriteriaReturns400(t *testing.T) {
	patient := map[string]any{"resourceType": "Patient"}
	for _, tc := range searchFailures {
		ms := &mockStore{}
		ms.conditionalMatchFn = func(context.Context, string, string) (string, int, error) {
			return "", 0, tc.err
		}
		h := newRouter(ms)
		for name, w := range map[string]*httptest.ResponseRecorder{
			"create": doWithHeaders(t, h, http.MethodPost, "/fhir/r4/Patient", patient, map[string]string{"If-None-Exist": "birthdate=garbage"}),
			"update": do(t, h, http.MethodPut, "/fhir/r4/Patient?birthdate=garbage", patient),
			"delete": do(t, h, http.MethodDelete, "/fhir/r4/Patient?birthdate=garbage", nil),
		} {
			if w.Code != tc.want {
				t.Errorf("%s, %v: want %d, got %d body=%s", name, tc.err, tc.want, w.Code, w.Body.String())
			}
		}
	}
}

func assertUnknownOperationRejected(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "OperationOutcome" {
		t.Fatalf("want OperationOutcome, got %v", body["resourceType"])
	}
	issues, _ := body["issue"].([]any)
	if len(issues) == 0 {
		t.Fatal("expected an issue")
	}
	issue, _ := issues[0].(map[string]any)
	if issue["code"] != "not-supported" {
		t.Errorf("want code not-supported, got %v", issue["code"])
	}
	diag, _ := issue["diagnostics"].(string)
	if !strings.Contains(diag, "$summary") {
		t.Errorf("diagnostics should name the operation: %q", diag)
	}
}

func TestUpdate_UnknownOperationNotResourceID(t *testing.T) {
	ms := &mockStore{}
	ms.updateFn = func(_ context.Context, rt, id string, body map[string]any, ifMatchVersion int) (map[string]any, error) {
		t.Fatalf("store.Update should not be called for operation id %q", id)
		return nil, nil
	}
	h := newRouter(ms)
	w := do(t, h, http.MethodPut, "/fhir/r4/Patient/$summary",
		map[string]any{"resourceType": "Patient", "id": "$summary"})
	assertUnknownOperationRejected(t, w)
}

func TestDelete_UnknownOperationNotResourceID(t *testing.T) {
	ms := &mockStore{}
	ms.deleteFn = func(_ context.Context, rt, id string) error {
		t.Fatalf("store.Delete should not be called for operation id %q", id)
		return nil
	}
	h := newRouter(ms)
	w := do(t, h, http.MethodDelete, "/fhir/r4/Patient/$summary", nil)
	assertUnknownOperationRejected(t, w)
}

func TestPatch_UnknownOperationNotResourceID(t *testing.T) {
	ms := &mockStore{}
	ms.patchFn = func(_ context.Context, rt, id string, patch map[string]any) (map[string]any, error) {
		t.Fatalf("store.Patch should not be called for operation id %q", id)
		return nil, nil
	}
	ms.readFn = func(_ context.Context, rt, id string) (map[string]any, error) {
		t.Fatalf("store.Read should not be called for operation id %q", id)
		return nil, nil
	}
	h := newRouter(ms)
	w := do(t, h, http.MethodPatch, "/fhir/r4/Patient/$summary",
		map[string]any{"active": true})
	assertUnknownOperationRejected(t, w)
}
