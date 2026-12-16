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
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A non-FHIR Content-Type on POST /Binary carries the bytes themselves, which
// become the Binary content (#116).
func TestCreate_NativeBinaryBody(t *testing.T) {
	var stored map[string]any
	ms := &mockStore{createFn: func(_ context.Context, rt string, body map[string]any) (map[string]any, error) {
		if rt != "Binary" {
			t.Errorf("resource type = %q, want Binary", rt)
		}
		stored = body
		out := map[string]any{"id": "b1"}
		for k, v := range body {
			out[k] = v
		}
		return out, nil
	}}

	req := httptest.NewRequest(http.MethodPost, "/fhir/r4/Binary", strings.NewReader("hello-raw"))
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if got := stored["contentType"]; got != "text/plain" {
		t.Errorf("contentType = %v, want text/plain", got)
	}
	if got := stored["data"]; got != base64.StdEncoding.EncodeToString([]byte("hello-raw")) {
		t.Errorf("data = %v, want the base64 of the request body", got)
	}
}

// A FHIR JSON body on POST /Binary still goes through the FHIR path.
func TestCreate_BinaryFHIRBodyUnchanged(t *testing.T) {
	var stored map[string]any
	ms := &mockStore{createFn: func(_ context.Context, _ string, body map[string]any) (map[string]any, error) {
		stored = body
		out := map[string]any{"id": "b2"}
		for k, v := range body {
			out[k] = v
		}
		return out, nil
	}}

	body := `{"resourceType":"Binary","contentType":"text/plain","data":"aGVsbG8="}`
	req := httptest.NewRequest(http.MethodPost, "/fhir/r4/Binary", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/fhir+json")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if got := stored["data"]; got != "aGVsbG8=" {
		t.Errorf("data = %v, want the body's data unchanged", got)
	}
}

// A read whose Accept names the Binary's stored content type returns the decoded
// bytes with that content type (#116).
func TestRead_BinaryNativeAccept(t *testing.T) {
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "text/plain",
			"data":         base64.StdEncoding.EncodeToString([]byte("hello")),
		}, nil
	}}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	req.Header.Set("Accept", "text/plain")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	if got := w.Body.String(); got != "hello" {
		t.Errorf("body = %q, want the decoded content", got)
	}
}

// Without a matching Accept the FHIR representation is still returned, so
// existing clients keep working.
func TestRead_BinaryFHIRAcceptUnchanged(t *testing.T) {
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "text/plain",
			"data":         base64.StdEncoding.EncodeToString([]byte("hello")),
		}, nil
	}}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	req.Header.Set("Accept", "application/fhir+json")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "Binary" {
		t.Errorf("want the FHIR Binary, got %v", body["resourceType"])
	}
}

// A native read is still a read: it carries the same validators as the FHIR
// representation and honours a conditional request, so a cached copy is not
// re-sent just because the client asked for the stored type.
func TestRead_BinaryNativeConditional(t *testing.T) {
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "text/plain",
			"data":         base64.StdEncoding.EncodeToString([]byte("hello")),
			"meta":         map[string]any{"versionId": "3"},
		}, nil
	}}

	first := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	first.Header.Set("Accept", "text/plain")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, first)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("a native read must carry an ETag")
	}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	req.Header.Set("Accept", "text/plain")
	req.Header.Set("If-None-Match", etag)
	w2 := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w2, req)

	if w2.Code != http.StatusNotModified {
		t.Fatalf("want 304 for a matching If-None-Match, got %d: %s", w2.Code, w2.Body.String())
	}
	if w2.Body.Len() != 0 {
		t.Errorf("304 must carry no body, got %q", w2.Body.String())
	}
	if got := w2.Header().Get("ETag"); got != etag {
		t.Errorf("ETag on 304 = %q, want %q", got, etag)
	}
}

// The parameters of a native Content-Type describe the bytes, so they are kept
// on the resource rather than dropped with the base type.
func TestCreate_NativeBinaryKeepsContentTypeParameters(t *testing.T) {
	var stored map[string]any
	ms := &mockStore{createFn: func(_ context.Context, _ string, body map[string]any) (map[string]any, error) {
		stored = body
		out := map[string]any{"id": "b1"}
		for k, v := range body {
			out[k] = v
		}
		return out, nil
	}}

	req := httptest.NewRequest(http.MethodPost, "/fhir/r4/Binary", strings.NewReader("caf\xe9"))
	req.Header.Set("Content-Type", "text/plain; charset=iso-8859-1")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if got := stored["contentType"]; got != "text/plain; charset=iso-8859-1" {
		t.Errorf("contentType = %v, want the full media type with its charset", got)
	}
}

// A stored type with parameters still matches an Accept that names only the
// base type, and the response carries the full stored type.
func TestRead_BinaryNativeAcceptsBaseTypeOfParameterisedContentType(t *testing.T) {
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "text/plain; charset=iso-8859-1",
			"data":         base64.StdEncoding.EncodeToString([]byte("hello")),
		}, nil
	}}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	req.Header.Set("Accept", "text/plain")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=iso-8859-1" {
		t.Errorf("Content-Type = %q, want the stored media type with its charset", ct)
	}
	if got := w.Body.String(); got != "hello" {
		t.Errorf("body = %q, want the decoded content", got)
	}
}

// A Binary whose own content is FHIR is served as the Binary resource when the
// client asks for a FHIR type, not as the bytes it holds.
func TestRead_BinaryWithFHIRContentTypeStaysFHIR(t *testing.T) {
	inner := []byte(`{"resourceType":"Patient","id":"p1"}`)
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "application/fhir+json",
			"data":         base64.StdEncoding.EncodeToString(inner),
		}, nil
	}}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	req.Header.Set("Accept", "application/fhir+json")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "Binary" {
		t.Errorf("want the Binary resource for a FHIR Accept, got %v", body["resourceType"])
	}
}

// A request may carry Accept in several header fields, and the native type in
// any of them selects the stored bytes.
func TestRead_BinaryNativeAcrossSeparateAcceptFields(t *testing.T) {
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "text/plain",
			"data":         base64.StdEncoding.EncodeToString([]byte("hello")),
		}, nil
	}}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	req.Header.Add("Accept", "application/fhir+json")
	req.Header.Add("Accept", "text/plain")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != "hello" {
		t.Errorf("body = %q, want the decoded content from the second Accept field", got)
	}
}

// q=0 excludes a media type, so a native type sent that way falls back to the
// FHIR representation.
func TestRead_BinaryNativeZeroQualityFallsBackToFHIR(t *testing.T) {
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "text/plain",
			"data":         base64.StdEncoding.EncodeToString([]byte("hello")),
		}, nil
	}}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1", nil)
	req.Header.Set("Accept", "application/fhir+json, text/plain;q=0")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "Binary" {
		t.Errorf("want the Binary resource when the native type is excluded by q=0, got %v", body["resourceType"])
	}
}

// An explicit _format names the representation the client wants and outranks
// Accept, so it is honoured instead of the native content.
func TestRead_BinaryFormatOverrideWinsOverNativeAccept(t *testing.T) {
	ms := &mockStore{readFn: func(_ context.Context, _, _ string) (map[string]any, error) {
		return map[string]any{
			"resourceType": "Binary",
			"id":           "b1",
			"contentType":  "text/plain",
			"data":         base64.StdEncoding.EncodeToString([]byte("hello")),
		}, nil
	}}

	req := httptest.NewRequest(http.MethodGet, "/fhir/r4/Binary/b1?_format=json", nil)
	req.Header.Set("Accept", "text/plain")
	w := httptest.NewRecorder()
	newRouter(ms).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if body["resourceType"] != "Binary" {
		t.Errorf("want the Binary resource for _format=json, got %v", body["resourceType"])
	}
}
