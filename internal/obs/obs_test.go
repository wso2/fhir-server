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

package obs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
)

// testRouter mirrors the server's layout: routes under /fhir/r4 and the same
// routes under a /t/{tenant} prefix.
func testRouter(metricsEnabled bool) http.Handler {
	r := chi.NewRouter()
	r.Use(Middleware(Options{
		MetricsEnabled: metricsEnabled,
		IsResourceType: func(s string) bool { return s == "Patient" || s == "Observation" },
	}))
	fhir := func(r chi.Router) {
		r.Route("/fhir/r4", func(r chi.Router) {
			r.Get("/{resourceType}/{id}", func(w http.ResponseWriter, _ *http.Request) {})
			r.Get("/{resourceType}/{id}/missing", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			})
			r.Get("/metadata", func(w http.ResponseWriter, _ *http.Request) {})
		})
	}
	fhir(r)
	r.Route("/t/{tenant}", fhir)
	return r
}

func get(t *testing.T, h http.Handler, path string) {
	t.Helper()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
}

// count returns fhir_request_total for one label set (0 when absent).
func count(t *testing.T, method, route, resourceType, code string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "fhir_request_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["method"] == method && labels["route"] == route && labels["resource_type"] == resourceType && labels["status_code"] == code {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// labelValues returns every route and resource_type label value recorded by
// fhir_request_total.
func labelValues(t *testing.T) []string {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var routes []string
	for _, f := range families {
		if f.GetName() != "fhir_request_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "route" || l.GetName() == "resource_type" {
					routes = append(routes, l.GetValue())
				}
			}
		}
	}
	return routes
}

func TestMiddleware_LabelsByRoutePattern(t *testing.T) {
	h := testRouter(true)
	byID := func() float64 { return count(t, "GET", "/fhir/r4/{resourceType}/{id}", "Patient", "200") }
	byTenant := func() float64 { return count(t, "GET", "/t/{tenant}/fhir/r4/{resourceType}/{id}", "Patient", "200") }
	byTenantObs := func() float64 {
		return count(t, "GET", "/t/{tenant}/fhir/r4/{resourceType}/{id}", "Observation", "200")
	}
	madeUp := func() float64 { return count(t, "GET", "/fhir/r4/{resourceType}/{id}", "other", "200") }
	missing := func() float64 {
		return count(t, "GET", "/t/{tenant}/fhir/r4/{resourceType}/{id}/missing", "Patient", "404")
	}
	noType := func() float64 { return count(t, "GET", "/fhir/r4/metadata", "", "200") }
	unmatched := func() float64 { return count(t, "GET", "unmatched", "", "404") }
	before := []float64{byID(), byTenant(), byTenantObs(), madeUp(), missing(), noType(), unmatched()}

	get(t, h, "/fhir/r4/Patient/mrn-0001")
	get(t, h, "/fhir/r4/Patient/mrn-0002")
	get(t, h, "/t/acme-hospital/fhir/r4/Patient/mrn-0001")
	get(t, h, "/t/clinic-east/fhir/r4/Observation/obs-1")
	get(t, h, "/t/acme-hospital/fhir/r4/Patient/mrn-0001/missing")
	get(t, h, "/fhir/r4/MadeUpType1/x")
	get(t, h, "/fhir/r4/MadeUpType2/y")
	get(t, h, "/fhir/r4/metadata")
	get(t, h, "/nope-1")
	get(t, h, "/nope-2")

	for i, c := range []struct {
		name string
		got  float64
		want float64
	}{
		{"by id", byID(), 2},
		{"by tenant, Patient", byTenant(), 1},
		{"by tenant, Observation", byTenantObs(), 1},
		{"unknown resource types", madeUp(), 2},
		{"404 from a matched route", missing(), 1},
		{"route without a resource type", noType(), 1},
		{"unmatched", unmatched(), 2},
	} {
		if d := c.got - before[i]; d != c.want {
			t.Errorf("%s: counted %v requests, want %v", c.name, d, c.want)
		}
	}
	for _, route := range labelValues(t) {
		for _, leak := range []string{"mrn-", "obs-1", "acme-hospital", "clinic-east", "nope-", "MadeUp"} {
			if strings.Contains(route, leak) {
				t.Errorf("route label %q contains request data %q", route, leak)
			}
		}
	}
}

func TestMiddleware_MetricsDisabledRecordsNothing(t *testing.T) {
	h := testRouter(false)
	series := len(labelValues(t))
	before := count(t, "GET", "/fhir/r4/{resourceType}/{id}", "Patient", "200")
	get(t, h, "/fhir/r4/Patient/p1")
	get(t, h, "/disabled-path")
	if got := count(t, "GET", "/fhir/r4/{resourceType}/{id}", "Patient", "200"); got != before {
		t.Errorf("metrics disabled, but the request was counted (%v -> %v)", before, got)
	}
	if got := len(labelValues(t)); got != series {
		t.Errorf("metrics disabled, but series went from %d to %d", series, got)
	}
}

// Handlers reach the connection through http.ResponseController (the export
// file download clears its write deadline); the middleware's writers must not
// hide it.
func TestMiddleware_KeepsResponseController(t *testing.T) {
	r := chi.NewRouter()
	r.Use(Middleware(Options{MetricsEnabled: true}))
	r.Get("/x", func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
			_, _ = io.WriteString(w, err.Error())
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "ok" {
		t.Errorf("SetWriteDeadline through the middleware: %s", b)
	}
}

func TestMiddleware_NonStandardMethodsShareOneLabel(t *testing.T) {
	h := testRouter(true)
	methods := func() map[string]float64 {
		t.Helper()
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]float64{}
		for _, f := range families {
			if f.GetName() != "fhir_request_total" {
				continue
			}
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "method" {
						got[l.GetValue()] += m.GetCounter().GetValue()
					}
				}
			}
		}
		return got
	}
	before := methods()["OTHER"]

	for _, m := range []string{"FOO1", "FOO2"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(m, "/fhir/r4/Patient/mrn-0001", nil))
	}

	after := methods()
	if got := after["OTHER"] - before; got != 2 {
		t.Errorf("OTHER count grew by %v, want 2", got)
	}
	for _, m := range []string{"FOO1", "FOO2"} {
		if _, ok := after[m]; ok {
			t.Errorf("method %q recorded as its own label value", m)
		}
	}
}
