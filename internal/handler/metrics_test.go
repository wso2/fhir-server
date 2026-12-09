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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/handler"
)

func TestMetrics_EndpointOffByDefault(t *testing.T) {
	h := newRouter(&mockStore{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /metrics with metrics off: status %d, want 404", rec.Code)
	}
}

func TestMetrics_EndpointWhenEnabled(t *testing.T) {
	ms := &mockStore{deleteFn: func(context.Context, string, string) error { return nil }}
	h := newRouter(ms, handler.Options{MetricsEnabled: true})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/t/acme-hospital/fhir/r4/metadata", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/fhir/r4/Observation/obs-1", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/fhir/r4/NotAType/x", nil))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics with metrics on: status %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `route="/t/{tenant}/fhir/r4/metadata"`) {
		t.Errorf("/metrics has no series for the tenant metadata route:\n%s", grepLines(body, "fhir_request_total"))
	}
	if !strings.Contains(body, `resource_type="Observation"`) || !strings.Contains(body, `resource_type="other"`) {
		t.Errorf("/metrics lacks the resource_type values Observation and other:\n%s", grepLines(body, "fhir_request_total"))
	}
	if strings.Contains(body, "acme-hospital") || strings.Contains(body, "NotAType") {
		t.Errorf("/metrics exposes request data:\n%s", grepLines(body, "fhir_request_total"))
	}
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
