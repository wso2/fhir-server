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

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/basedef"
	"github.com/wso2/fhir-server/internal/obs"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/version"
)

const readinessPingTimeout = 2 * time.Second

// Options tunes the behavior of the router/handler. The zero value is the
// production default: profile validation off, base FHIR R4 validation on.
type Options struct {
	// ValidateOnWrite enforces profile (meta.profile) validation on
	// create/update. Controlled by FHIR_VALIDATION_PROFILE; default off.
	ValidateOnWrite bool
	// DisableBaseValidation turns OFF validation against the base FHIR R4
	// StructureDefinitions on write. Base validation is on by default, so the
	// zero value keeps it enabled; set via FHIR_VALIDATION_BASE=false.
	DisableBaseValidation bool
	// ReferentialIntegrityEnforced reflects the store's referential-integrity
	// setting so the CapabilityStatement can advertise referencePolicy
	// "enforced". Purely informational: enforcement itself lives in the store.
	ReferentialIntegrityEnforced bool
	// MaxRequestBodyBytes caps how much of any request body is read before a 413.
	// Zero selects the built-in default (defaultMaxRequestBodyBytes).
	MaxRequestBodyBytes int64
	// ReindexEnabled exposes the $reindex routes and advertises the operation.
	// Controlled by REINDEX_ENABLED; default off. Reindexing should be an
	// administrator-only operation, so enable it deliberately.
	ReindexEnabled bool
	// MetricsEnabled serves GET /metrics and records per-request Prometheus
	// metrics. Controlled by METRICS_ENABLED; default off.
	MetricsEnabled bool
	// ExportEnabled exposes the Bulk Data $export routes and advertises the
	// operation. Controlled by EXPORT_ENABLED; default off. An export returns
	// every resource of a tenant, so enable it only behind access control.
	ExportEnabled bool
	// ExportClientIDHeader names the gateway-set header that identifies the
	// client; when set, export requests must carry it and jobs are visible only
	// to the client that started them. Empty scopes jobs by tenant only.
	ExportClientIDHeader string
	// SubscriptionHealth reports subscription worker and listener health for
	// GET /health/subscriptions; nil when subscriptions are disabled.
	SubscriptionHealth func() SubscriptionHealth
}

// SubscriptionListenerHealth reports the Postgres NOTIFY listener state.
type SubscriptionListenerHealth struct {
	Healthy           bool  `json:"healthy"`
	Listening         bool  `json:"listening"`
	DisconnectedForMs int64 `json:"disconnectedForMs,omitempty"`
}

// SubscriptionHealth describes subscription pipeline health for
// GET /health/subscriptions.
type SubscriptionHealth struct {
	Healthy  bool                       `json:"-"`
	Loops    map[string]bool            `json:"loops"`
	Listener SubscriptionListenerHealth `json:"listener"`
}

// NewRouter constructs the chi router. An optional Options controls validation
// behavior; when omitted, profile validation is off and base FHIR R4 validation
// is on.
func NewRouter(s StoreAPI, pool *pgxpool.Pool, registry *searchparam.Registry, baseURL string, igReady *atomic.Int32, opts ...Options) http.Handler {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	r.Use(noSniff)
	r.Use(obs.Middleware(obs.Options{MetricsEnabled: opt.MetricsEnabled, IsResourceType: isR4ResourceType}))

	// Prometheus metrics endpoint, when enabled — outside the FHIR base path so
	// it can be scraped without traversing the FHIR middleware stack.
	if opt.MetricsEnabled {
		r.Get("/metrics", obs.MetricsHandler().ServeHTTP)
	}
	maxBodyBytes := opt.MaxRequestBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = defaultMaxRequestBodyBytes
	}
	h := &fhirHandler{
		store:           s,
		pool:            pool,
		registry:        registry,
		baseURL:         baseURL,
		igReady:         igReady,
		validateOnWrite: opt.ValidateOnWrite,
		baseValidation:  !opt.DisableBaseValidation,
		refIntegrity:    opt.ReferentialIntegrityEnforced,
		baseDefs:        basedef.NewCache(pool),
		maxBodyBytes:    maxBodyBytes,
		serverVersion:   version.Current(),
		reindexEnabled:  opt.ReindexEnabled,
		exportEnabled:   opt.ExportEnabled,
		exportClientHdr: opt.ExportClientIDHeader,
	}

	// Health probes
	var probeDB dbPinger
	if pool != nil {
		probeDB = pool
	}
	r.Get("/health/live", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	r.Get("/health/ready", func(w http.ResponseWriter, req *http.Request) {
		if igReady == nil || igReady.Load() != 1 || !dbReachable(req.Context(), probeDB, readinessPingTimeout) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	r.Get("/health/subscriptions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if opt.SubscriptionHealth == nil {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(struct {
				Status string `json:"status"`
			}{Status: "disabled"})
			return
		}
		health := opt.SubscriptionHealth()
		loops := health.Loops
		if loops == nil {
			loops = map[string]bool{}
		}
		status := "ok"
		code := http.StatusOK
		if !health.Healthy {
			status = "unhealthy"
			code = http.StatusServiceUnavailable
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(struct {
			Status   string                     `json:"status"`
			Loops    map[string]bool            `json:"loops"`
			Listener SubscriptionListenerHealth `json:"listener"`
		}{
			Status:   status,
			Loops:    loops,
			Listener: health.Listener,
		})
	})

	// mountFHIR registers the full FHIR REST surface. It is mounted twice (see
	// below): once at the bare base path and once under a /t/{tenant} prefix, so
	// the routing tree is defined in exactly one place.
	mountFHIR := func(r chi.Router) {
		// System-level transaction / batch Bundle, posted to the FHIR base.
		// Registered without a trailing slash here and with one below so both
		// /fhir/r4 and /fhir/r4/ are accepted.
		r.Post("/fhir/r4", h.bundle)

		r.Route("/fhir/r4", func(r chi.Router) {
			// Capability statement
			r.Get("/metadata", h.metadata)

			// System-level history
			r.Get("/_history", h.systemHistory)

			// System-level operations
			r.Post("/$validate", h.validateSystem) // POST [base]/$validate
			r.Post("/$convert", h.convert)         // POST [base]/$convert
			r.Get("/$meta", h.metaSystem)          // GET  [base]/$meta
			if h.reindexEnabled {
				r.Post("/$reindex", h.startReindex)
				r.Get("/_operations/reindex/{jobId}", h.reindexStatus)
			} else {
				r.Post("/$reindex", h.reindexDisabled)
				r.Get("/_operations/reindex/{jobId}", h.reindexDisabled)
			}
			// Bulk Data $export: system, Patient, Group, and Patient-instance
			// kick-off, then status/manifest, cancel, and file download.
			exportKickoff, exportStatus, exportCancel, exportFile := h.exportKickoff, h.exportStatus, h.exportCancel, h.exportFile
			exportTypeKickoff, exportInstanceKickoff := h.exportTypeKickoff, h.exportInstanceKickoff
			if !h.exportEnabled {
				exportKickoff, exportStatus, exportCancel, exportFile = h.exportDisabled, h.exportDisabled, h.exportDisabled, h.exportDisabled
				exportTypeKickoff, exportInstanceKickoff = h.exportDisabled, h.exportDisabled
			}
			r.Get("/$export", exportKickoff)
			r.Post("/$export", exportKickoff)
			r.Get("/_operations/export/{jobId}", exportStatus)
			r.Delete("/_operations/export/{jobId}", exportCancel)
			r.Get("/_operations/export/{jobId}/files/{fileId}", exportFile)

			// System-level transaction / batch Bundle (trailing-slash form)
			r.Post("/", h.bundle)

			// Per-resource-type routes
			r.Route("/{resourceType}", func(r chi.Router) {
				r.Get("/", h.search)
				r.Post("/", h.create)
				r.Put("/", h.conditionalUpdate)    // PUT /{type}?<search>
				r.Delete("/", h.conditionalDelete) // DELETE /{type}?<search>
				r.Post("/_search", h.searchPost)
				r.Post("/$validate", h.validate)        // type-level $validate
				r.Get("/$meta", h.metaType)             // GET /{type}/$meta
				r.Get("/$everything", h.everythingType) // type-level $everything
				r.Get("/$lastn", h.lastN)               // GET /Observation/$lastn
				r.Get("/$export", exportTypeKickoff)    // [base]/Patient/$export
				r.Post("/$export", exportTypeKickoff)
				r.Get("/_history", h.typeHistory)

				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.read)
					r.Put("/", h.update)
					r.Patch("/", h.patch)
					r.Delete("/", h.delete)
					r.Get("/_history", h.history)
					r.Get("/_history/{vid}", h.vread)
					r.Get("/$everything", h.everything)
					r.Post("/$validate", h.validateInstance) // instance-level $validate
					r.Get("/$meta", h.metaInstance)          // GET /{type}/{id}/$meta
					r.Post("/$meta-add", h.metaAdd)          // POST /{type}/{id}/$meta-add
					r.Post("/$meta-delete", h.metaDelete)    // POST /{type}/{id}/$meta-delete
					r.Get("/$document", h.document)          // GET /Composition/{id}/$document
					r.Get("/$export", exportInstanceKickoff) // [base]/Group/{id}/$export, [base]/Patient/{id}/$export
					r.Post("/$export", exportInstanceKickoff)

					// Compartment search: /Patient/{id}/Observation etc.
					// Determined at runtime by checking if the URL's resourceType
					// is a known compartment type.
					r.Get("/{targetResourceType}", h.compartmentSearch)
				})
			})
		})
	}

	// Logical multi-tenancy (Option 2): the same FHIR surface is served at the
	// bare base path (→ the "default" tenant, so single-tenant deployments are
	// unaffected) and under an explicit /t/{tenant} prefix. resolveTenant places
	// the active tenant in the request context; the store turns it into the
	// Postgres app.current_tenant setting that Row-Level Security enforces.
	r.Group(func(r chi.Router) {
		r.Use(h.resolveTenant)
		mountFHIR(r)
	})
	r.Route("/t/{tenant}", func(r chi.Router) {
		r.Use(h.resolveTenant)
		mountFHIR(r)
	})

	return r
}

// tenantBaseURL returns the FHIR service base URL for the request's tenant.
// For the default tenant it is the configured base URL unchanged; for an
// explicit tenant it inserts the /t/{tenant} prefix ahead of the /fhir/r4
// path segment so that generated absolute URLs (Location headers, Bundle
// fullUrl and pagination links) address the same tenant the client used.
func (h *fhirHandler) tenantBaseURL(ctx context.Context) string {
	t := tenant.From(ctx)
	if t == tenant.Default {
		return h.baseURL
	}
	if i := strings.LastIndex(h.baseURL, "/fhir/r4"); i >= 0 {
		return h.baseURL[:i] + "/t/" + t + h.baseURL[i:]
	}
	return strings.TrimRight(h.baseURL, "/") + "/t/" + t
}

// resolveTenant derives the active tenant from the {tenant} URL segment (empty
// on the bare base path → the default tenant) and stores it in the request
// context. Malformed tenant identifiers are rejected with 404 so they can never
// reach a query.
func (h *fhirHandler) resolveTenant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "tenant")
		if id == "" {
			id = tenant.Default
		} else if !tenant.Valid(id) {
			operationOutcome(w, http.StatusNotFound, "error", "not-found", "unknown tenant")
			return
		}
		ctx := tenant.WithTenant(r.Context(), id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type fhirHandler struct {
	store           StoreAPI
	pool            *pgxpool.Pool
	registry        *searchparam.Registry
	baseURL         string
	igReady         *atomic.Int32
	validateOnWrite bool           // enforce profile validation on create/update when true
	baseValidation  bool           // validate writes against base FHIR R4 SDs when true
	refIntegrity    bool           // referential integrity enforced by the store (CapabilityStatement advertisement)
	baseDefs        *basedef.Cache // memoized base StructureDefinition lookup by resource type
	maxBodyBytes    int64          // request body cap in bytes (413 on overflow)
	serverVersion   string         // server release version for CapabilityStatement.software
	reindexEnabled  bool           // expose $reindex routes and advertise the operation when true
	exportEnabled   bool           // expose $export routes and advertise Bulk Data export when true
	exportClientHdr string         // header identifying the client for export job binding ("" = off)
}

type dbPinger interface {
	Ping(ctx context.Context) error
}

var _ dbPinger = (*pgxpool.Pool)(nil)

// dbReachable reports whether the database answers a ping. A nil pinger means
// no database is configured (test routers), so the check is a no-op.
func dbReachable(ctx context.Context, db dbPinger, timeout time.Duration) bool {
	if db == nil {
		return true
	}
	// A client disconnect must not cancel the ping.
	pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return db.Ping(pingCtx) == nil
}

// noSniff tells browsers to use the declared Content-Type as-is.
func noSniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}
