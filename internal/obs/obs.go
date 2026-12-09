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

// Package obs wires up Prometheus metrics and OpenTelemetry tracing for the
// FHIR server.
//
// Prometheus (opt-in, METRICS_ENABLED): a /metrics endpoint exposes an
// http_request_duration_seconds histogram with labels {method, route,
// resource_type, status_code}, plus fhir_request_total (a counter replica for
// easy dashboarding). The route label is the router's matched route pattern and
// resource_type is a known FHIR resource type or "other", so the number of
// series is bounded by the routes and types, not by the URLs clients send.
//
// OTEL: trace spans are emitted for every incoming HTTP request. The TracerProvider
// is a no-op by default (zero overhead without an exporter configured). Set
// OTEL_EXPORTER_OTLP_ENDPOINT to point at a collector — the provider switches to
// OTLP gRPC automatically via the OTEL standard SDK auto-configuration.
package obs

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var (
	requestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "Histogram of HTTP request durations, labelled by method, route, resource type, and status.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"method", "route", "resource_type", "status_code"})

	requestTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fhir_request_total",
		Help: "Total number of FHIR HTTP requests.",
	}, []string{"method", "route", "resource_type", "status_code"})
)

// Options configures Middleware.
type Options struct {
	// MetricsEnabled records the per-request Prometheus metrics.
	MetricsEnabled bool
	// IsResourceType reports whether a {resourceType} URL value is a known FHIR
	// resource type. Known types are reported in the resource_type label as
	// is; anything else as "other", so made-up types do not add series. Nil
	// reports every value as "other".
	IsResourceType func(string) bool
}

// MetricsHandler returns the Prometheus /metrics HTTP handler.
func MetricsHandler() http.Handler { return promhttp.Handler() }

// Middleware returns the per-request instrumentation:
//   - an OTel span per request, named "<method> <route>" once routing is done
//   - when opts.MetricsEnabled, the Prometheus duration histogram and request
//     counter
//
// The route is chi's matched route pattern (for example
// "/t/{tenant}/fhir/r4/{resourceType}/{id}"), never the raw URL path: ids,
// tenant names and made-up paths do not create new label values, so the
// series stay bounded however many distinct URLs clients send. A request no
// route matched is labelled "unmatched". The resource_type label carries the
// {resourceType} URL value when it is a known type, "other" when it is not,
// and is empty for routes without one. Install it on the chi router whose
// routes it should report.
func Middleware(opts Options) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		instrumented := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)

			// Routing has run, so the pattern is complete now.
			route := routePattern(r)
			if span := trace.SpanFromContext(r.Context()); span.IsRecording() {
				span.SetName(methodLabel(r.Method) + " " + route)
				span.SetAttributes(attribute.String("http.route", route))
			}
			if opts.MetricsEnabled {
				code := strconv.Itoa(rec.status)
				rt := resourceTypeLabel(r, opts.IsResourceType)
				method := methodLabel(r.Method)
				requestDuration.WithLabelValues(method, route, rt, code).Observe(time.Since(start).Seconds())
				requestTotal.WithLabelValues(method, route, rt, code).Inc()
			}
		})
		// The span starts before routing, so it is named after the method
		// only, then renamed above.
		return otelhttp.NewHandler(instrumented, "fhir-server",
			otelhttp.WithTracerProvider(otel.GetTracerProvider()),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method }),
		)
	}
}

// methodLabel returns the request method, or "OTHER" for a method that is not
// a standard HTTP method.
func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return m
	}
	return "OTHER"
}

// resourceTypeLabel returns the request's {resourceType} URL value if it is a
// known resource type, "other" if it is not, and "" when the route has none.
func resourceTypeLabel(r *http.Request, known func(string) bool) string {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return ""
	}
	rt := rctx.URLParam("resourceType")
	switch {
	case rt == "":
		return ""
	case known != nil && known(rt):
		return rt
	default:
		return "other"
	}
}

// routePattern returns the chi route pattern the request matched, or
// "unmatched".
func routePattern(r *http.Request) string {
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		if p := rctx.RoutePattern(); p != "" {
			return p
		}
	}
	return "unmatched"
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer (to flush or
// change deadlines).
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
