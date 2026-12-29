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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/wso2/fhir-server/internal/basedef"
	"github.com/wso2/fhir-server/internal/compartment"
	"github.com/wso2/fhir-server/internal/fhirttl"
	"github.com/wso2/fhir-server/internal/fhirxml"
	"github.com/wso2/fhir-server/internal/ig"
	"github.com/wso2/fhir-server/internal/patch"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/validate"
)

// pageQuery returns an encoded query string that preserves all of `params`
// (search filters, _since, _include, …) but overrides _page and _count with
// the supplied values. Keys are sorted so generated links are stable.
func pageQuery(params map[string][]string, page, pageSize int) string {
	vals := url.Values{}
	for k, vs := range params {
		if k == "_page" || k == "_count" {
			continue
		}
		for _, v := range vs {
			vals.Add(k, v)
		}
	}
	vals.Set("_page", strconv.Itoa(page))
	vals.Set("_count", strconv.Itoa(pageSize))
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(url.Values, len(keys))
	for _, k := range keys {
		out[k] = vals[k]
	}
	return out.Encode()
}

// ─── FHIR content type ────────────────────────────────────────────────────────

const fhirJSON = "application/fhir+json"

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", fhirJSON)
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func operationOutcome(w http.ResponseWriter, status int, severity, code, diagnostics string) {
	writeJSON(w, status, map[string]any{
		"resourceType": "OperationOutcome",
		"issue": []any{map[string]any{
			"severity":    severity,
			"code":        code,
			"diagnostics": diagnostics,
		}},
	})
}

// internalError logs err with the request ID and writes a 500 whose
// diagnostics carry only that ID.
func internalError(w http.ResponseWriter, r *http.Request, err error) {
	reqID := middleware.GetReqID(r.Context())
	slog.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "request_id", reqID, "err", err)
	msg := "internal server error; see server logs"
	if reqID != "" {
		msg += " (request id " + reqID + ")"
	}
	operationOutcome(w, http.StatusInternalServerError, "error", "exception", msg)
}

// defaultMaxRequestBodyBytes is the fallback request-body cap when none is
// configured (see config.MaxRequestBodyBytes / Options.MaxRequestBodyBytes).
const defaultMaxRequestBodyBytes = 200 << 20 // 200 MiB

// errTrailingJSON is returned when a request body carries content after its
// single JSON value (trailing garbage, or a second smuggled value).
var errTrailingJSON = errors.New("request body must contain a single JSON value")

// decodeJSONBody decodes exactly one JSON value from r into v and rejects any
// trailing content. r must already be size-capped by the caller; a
// MaxBytesReader overflow is surfaced unchanged so writeBodyError maps it to 413.
func decodeJSONBody(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errTrailingJSON
	}
	return nil
}

func (h *fhirHandler) readBody(r *http.Request) (map[string]any, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, h.maxBodyBytes)
	var body map[string]any
	if err := decodeJSONBody(r.Body, &body); err != nil {
		return nil, err
	}
	return body, nil
}

// formatFromParam returns the representation a recognised _format query param
// names. An explicit _format outranks the Accept header, so callers that would
// answer with something other than the FHIR representation ask this first.
func formatFromParam(r *http.Request) (string, bool) {
	f := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("_format")))
	switch {
	case f == "xml" || strings.Contains(f, "+xml") || f == "application/xml":
		return "xml", true
	case f == "ttl" || f == "turtle" || strings.Contains(f, "turtle"):
		return "turtle", true
	case f == "json" || strings.Contains(f, "json"):
		return "json", true
	}
	return "", false
}

// negotiatedFormat returns "xml", "turtle", or "json" based on the request's
// _format query param (highest priority) or Accept header.
func negotiatedFormat(r *http.Request) string {
	if f, ok := formatFromParam(r); ok {
		return f
	}
	// Highest q per format; on a tie XML beats Turtle beats JSON, as before q-values were read.
	q := map[string]float64{}
	for _, part := range splitUnquoted(strings.ToLower(strings.Join(r.Header.Values("Accept"), ",")), ',') {
		mt, params, _ := strings.Cut(part, ";")
		mt = strings.TrimSpace(mt)
		var f string
		switch {
		case strings.Contains(mt, "application/fhir+xml") || strings.Contains(mt, "application/xml"):
			f = "xml"
		case strings.Contains(mt, "turtle") || strings.Contains(mt, "application/fhir+ttl"):
			f = "turtle"
		case strings.Contains(mt, "json"):
			f = "json"
		case mt == "*/*" || mt == "application/*":
			f = mt
		default:
			continue
		}
		if w := acceptWeight(params); w >= q[f] {
			q[f] = w
		}
	}
	// The most specific entry covering JSON sets its weight, even when that weight is 0.
	for _, k := range []string{"json", "application/*", "*/*"} {
		if w, ok := q[k]; ok {
			q["json"] = w
			break
		}
	}
	best, bestQ := "json", 0.0
	for _, f := range []string{"xml", "turtle", "json"} {
		if q[f] > bestQ {
			best, bestQ = f, q[f]
		}
	}
	return best
}

var qValue = regexp.MustCompile(`^(0(\.[0-9]{0,3})?|1(\.0{0,3})?)$`)

// acceptWeight returns the q parameter of one Accept entry, 1 when it is absent or malformed.
func acceptWeight(params string) float64 {
	for _, p := range splitUnquoted(params, ';') {
		if v, ok := strings.CutPrefix(strings.TrimSpace(p), "q="); ok {
			if qValue.MatchString(v) {
				w, _ := strconv.ParseFloat(v, 64)
				return w
			}
		}
	}
	return 1
}

// splitUnquoted splits s at sep, except inside quoted strings.
func splitUnquoted(s string, sep byte) []string {
	var parts []string
	start, quoted := 0, false
	for i := 0; i < len(s); i++ {
		switch {
		case quoted && s[i] == '\\':
			i++
		case s[i] == '"':
			quoted = !quoted
		case !quoted && s[i] == sep:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

// writeFHIR writes a FHIR resource as JSON, XML, or Turtle depending on the
// request's Accept header / _format query param.
func writeFHIR(w http.ResponseWriter, r *http.Request, status int, body map[string]any) {
	switch negotiatedFormat(r) {
	case "xml":
		out, err := fhirxml.ToXML(body)
		if err != nil {
			writeSerErr(w, r, "XML", err)
			return
		}
		w.Header().Set("Content-Type", "application/fhir+xml")
		w.WriteHeader(status)
		w.Write(out) //nolint:errcheck
	case "turtle":
		out, err := fhirttl.ToTurtle(body)
		if err != nil {
			writeSerErr(w, r, "Turtle", err)
			return
		}
		w.Header().Set("Content-Type", "application/fhir+turtle")
		w.WriteHeader(status)
		w.Write(out) //nolint:errcheck
	default:
		writeJSON(w, status, body)
	}
}

func writeSerErr(w http.ResponseWriter, r *http.Request, format string, err error) {
	internalError(w, r, fmt.Errorf("%s serialisation: %w", format, err))
}

// contentBase is the request's media type without its parameters, in lower
// case. RFC 2045 §5.1 makes media type and subtype names case-insensitive, so
// Application/FHIR+JSON names the same type as application/fhir+json, and a
// client or proxy that changes the case must not be refused or read as another
// type (#92).
func contentBase(r *http.Request) string {
	return baseMediaType(r.Header.Get("Content-Type"))
}

// baseMediaType is a media type without its parameters, in lower case.
func baseMediaType(v string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(v, ";", 2)[0]))
}

// contentTypeHeader is the request's Content-Type with the media type folded to
// lower case and its parameters kept as sent. A charset or multipart boundary
// is part of what the stored bytes mean, so it is preserved on the resource;
// dispatch and matching compare the base type only.
func contentTypeHeader(r *http.Request) string {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return ""
	}
	parts := strings.SplitN(ct, ";", 2)
	base := strings.ToLower(strings.TrimSpace(parts[0]))
	if len(parts) == 1 {
		return base
	}
	return base + ";" + parts[1]
}

// requireFHIRContent returns false (and writes 415) only when Content-Type is
// explicitly set to an unsupported type. Both JSON and XML are accepted;
// missing Content-Type is allowed (defaults to JSON).
func requireFHIRContent(w http.ResponseWriter, r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return true
	}
	switch contentBase(r) {
	case "application/fhir+json", "application/json",
		"application/fhir+xml", "application/xml",
		"application/fhir+turtle", "text/turtle":
		return true
	}
	operationOutcome(w, http.StatusUnsupportedMediaType, "error", "not-supported",
		"Content-Type must be application/fhir+json, application/fhir+xml, or application/fhir+turtle")
	return false
}

// isFHIRMediaType reports whether a Content-Type carries a FHIR resource. An
// absent Content-Type counts as FHIR JSON, which is the server's default.
func isFHIRMediaType(ct string) bool {
	switch ct {
	case "", "application/fhir+json", "application/json",
		"application/fhir+xml", "application/xml",
		"application/fhir+turtle", "text/turtle":
		return true
	}
	return false
}

// readNativeBinaryBody turns a non-FHIR request body into the Binary resource
// that holds it: the bytes become `data` and their media type `contentType`.
func (h *fhirHandler) readNativeBinaryBody(r *http.Request) (map[string]any, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, h.maxBodyBytes)
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"resourceType": "Binary",
		"contentType":  contentTypeHeader(r),
		"data":         base64.StdEncoding.EncodeToString(b),
	}, nil
}

// writeNativeBinary writes a Binary's decoded content when the client's Accept
// names the stored content type, per "Serving Binary Resources" in R4. It
// reports whether it wrote the response; when it did not, the caller falls
// back to the FHIR representation (#116).
func writeNativeBinary(w http.ResponseWriter, r *http.Request, resource map[string]any) bool {
	ct, _ := resource["contentType"].(string)
	// A Binary holding FHIR content is served as the Binary resource when the
	// client asks for a FHIR type: only a non-FHIR Accept selects the stored
	// bytes (R4, Serving Binary Resources using the RESTful API).
	if ct == "" || isFHIRMediaType(baseMediaType(ct)) {
		return false
	}
	// An explicit _format names the representation the client wants, and it
	// outranks Accept, so it must be honoured before this interception.
	if _, ok := formatFromParam(r); ok {
		return false
	}
	if !acceptsMediaType(r, ct) {
		return false
	}
	encoded, _ := resource["data"].(string)
	if encoded == "" {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	// A native read is still a read: it carries the same validators as the FHIR
	// representation and honours a conditional request, so a cached copy is not
	// re-sent just because the client asked for the stored type.
	setVersionHeaders(w, resource)
	if representationNotModified(r, resource) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
	return true
}

// acceptsMediaType reports whether the request's Accept fields list the media
// type of ct with a quality above zero. Every Accept field is read, since a
// request may carry several, and the comparison ignores case and parameters on
// both sides. A q=0 entry excludes the type rather than selecting it.
func acceptsMediaType(r *http.Request, ct string) bool {
	target := baseMediaType(ct)
	for _, field := range r.Header.Values("Accept") {
		for _, entry := range strings.Split(field, ",") {
			parts := strings.Split(entry, ";")
			if baseMediaType(parts[0]) != target {
				continue
			}
			if entryQuality(parts[1:]) == 0 {
				continue
			}
			return true
		}
	}
	return false
}

// entryQuality returns the q-value of an Accept entry's parameters, defaulting
// to 1 when it carries none or the value cannot be read.
func entryQuality(params []string) float64 {
	for _, p := range params {
		kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
		if len(kv) != 2 || !strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64)
		if err != nil {
			return 1
		}
		return q
	}
	return 1
}

// readFHIRBody parses a request body that may be JSON, XML, or Turtle.
func (h *fhirHandler) readFHIRBody(r *http.Request) (map[string]any, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, h.maxBodyBytes)
	switch contentBase(r) {
	case "application/fhir+xml", "application/xml":
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		return fhirxml.FromXML(b)
	case "application/fhir+turtle", "text/turtle":
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		return fhirttl.FromTurtle(b)
	}
	var body map[string]any
	if err := decodeJSONBody(r.Body, &body); err != nil {
		return nil, err
	}
	return body, nil
}

// writeBodyError maps a request-body read/parse failure to a response: a body
// that overran the MaxBytesReader limit becomes 413 Payload Too Large, any
// other malformed body stays 400. badRequestMsg prefixes the 400 diagnostics.
func writeBodyError(w http.ResponseWriter, badRequestMsg string, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		operationOutcome(w, http.StatusRequestEntityTooLarge, "error", "too-costly",
			fmt.Sprintf("request body exceeds the %d-byte limit", maxErr.Limit))
		return
	}
	operationOutcome(w, http.StatusBadRequest, "error", "invalid", badRequestMsg+err.Error())
}

// isStructuredContentType reports whether the request body is XML or Turtle
// (as opposed to JSON, which already carries typed primitives).
func isStructuredContentType(r *http.Request) bool {
	switch contentBase(r) {
	case "application/fhir+xml", "application/xml", "application/fhir+turtle", "text/turtle":
		return true
	}
	return false
}

// coerceStructured normalizes primitive value types for a body parsed from XML
// or Turtle, using the base StructureDefinition for its resource type.
func (h *fhirHandler) coerceStructured(ctx context.Context, r *http.Request, body map[string]any) {
	if body == nil || !isStructuredContentType(r) || h.baseDefs == nil {
		return
	}
	rt, _ := body["resourceType"].(string)
	if rt == "" {
		return
	}
	prof, err := h.baseDefs.Lookup(ctx, rt)
	if err != nil || prof == nil {
		return
	}
	prof.CoercePrimitives(body, h.typeLookup(ctx))
}

func firstVal(params map[string][]string, key string) string {
	if vs := params[key]; len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// totalMode resolves the search _total mode. When the client does not specify
// _total, the server defaults to "none": it does NOT compute Bundle.total. An
// accurate total is a COUNT(*) over the full match set, which is O(matches) and
// impractical for broad searches, so like most production FHIR servers we make
// it opt-in. Clients that need the count request _total=accurate (or estimate),
// which routes to the counted path in the store.
func totalMode(params map[string][]string) string {
	if v := firstVal(params, "_total"); v != "" {
		return v
	}
	return "none"
}

// parseIfMatchVersion extracts the integer version from an ETag like W/"3".
// Returns (version, true) on success, (0, false) if the header is malformed.
func parseIfMatchVersion(header string) (int, bool) {
	s := strings.TrimSpace(header)
	s = strings.TrimPrefix(s, "W/")
	s = strings.Trim(s, `"`)
	v, err := strconv.Atoi(s)
	return v, err == nil
}

// ─── Read ─────────────────────────────────────────────────────────────────────

// rejectOperationID writes a 400 not-supported OperationOutcome when id is a
// FHIR operation name (starts with "$") rather than a resource id, so unknown
// instance-level operations are not treated as reads or writes of a resource.
func rejectOperationID(w http.ResponseWriter, rt, id string) bool {
	if !strings.HasPrefix(id, "$") {
		return false
	}
	operationOutcome(w, http.StatusBadRequest, "error", "not-supported",
		fmt.Sprintf("Operation %s is not supported on %s", id, rt))
	return true
}

func (h *fhirHandler) read(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")
	if rejectOperationID(w, rt, id) {
		return
	}

	resource, err := h.store.Read(r.Context(), rt, id)
	if err != nil {
		handleError(w, r, err)
		return
	}
	if rt == "Binary" && writeNativeBinary(w, r, resource) {
		return
	}
	writeRead(w, r, resource)
}

// ─── VRead ────────────────────────────────────────────────────────────────────

func (h *fhirHandler) vread(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")
	vid, err := strconv.Atoi(chi.URLParam(r, "vid"))
	if err != nil {
		operationOutcome(w, http.StatusBadRequest, "error", "invalid", "version id must be an integer")
		return
	}

	resource, err := h.store.GetVersion(r.Context(), rt, id, vid)
	if err != nil {
		handleError(w, r, err)
		return
	}
	writeRead(w, r, resource)
}

// ─── Search ───────────────────────────────────────────────────────────────────

func (h *fhirHandler) search(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")

	params := map[string][]string{}
	for k, vs := range r.URL.Query() {
		params[k] = vs
	}

	page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("_count"))

	summary, elements := projectionFromParams(params)
	if firstVal(params, "_count") == "0" {
		summary = "count"
	}
	result, err := h.store.Search(r.Context(), store.SearchParams{
		ResourceType: rt,
		Params:       params,
		Page:         page,
		PageSize:     pageSize,
		Total:        totalMode(params),
		CountOnly:    summary == "count",
	})
	if err != nil {
		if writeSearchParamError(w, err) {
			return
		}
		internalError(w, r, err)
		return
	}

	bundle := h.buildBundle(h.tenantBaseURL(r.Context()), rt, result, params, page, pageSize, summary, elements)
	writeFHIR(w, r, http.StatusOK, bundle)
}

func (h *fhirHandler) searchPost(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")

	if err := r.ParseForm(); err != nil {
		operationOutcome(w, http.StatusBadRequest, "error", "invalid", "invalid form body: "+err.Error())
		return
	}

	params := map[string][]string{}
	for k, vs := range r.PostForm {
		params[k] = vs
	}
	for k, vs := range r.URL.Query() {
		if _, exists := params[k]; !exists {
			params[k] = vs
		}
	}

	page, _ := strconv.Atoi(firstVal(params, "_page"))
	pageSize, _ := strconv.Atoi(firstVal(params, "_count"))

	summary, elements := projectionFromParams(params)
	if firstVal(params, "_count") == "0" {
		summary = "count"
	}
	result, err := h.store.Search(r.Context(), store.SearchParams{
		ResourceType: rt,
		Params:       params,
		Page:         page,
		PageSize:     pageSize,
		Total:        totalMode(params),
		CountOnly:    summary == "count",
	})
	if err != nil {
		if writeSearchParamError(w, err) {
			return
		}
		internalError(w, r, err)
		return
	}

	bundle := h.buildBundle(h.tenantBaseURL(r.Context()), rt, result, params, page, pageSize, summary, elements)
	writeFHIR(w, r, http.StatusOK, bundle)
}

func (h *fhirHandler) buildBundle(baseURL, rt string, result store.SearchResult, params map[string][]string, page, pageSize int, summary string, elements []string) map[string]any {
	if summary == "count" {
		self := fmt.Sprintf("%s/%s?%s", baseURL, rt, pageQuery(params, 1, pageSize))
		return map[string]any{
			"resourceType": "Bundle",
			"type":         "searchset",
			"total":        result.Total,
			"link":         []any{map[string]any{"relation": "self", "url": self}},
		}
	}
	// Links must use the size the store ran with, not the requested _count.
	if result.PageSize > 0 {
		pageSize = result.PageSize
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if page <= 0 {
		page = 1
	}

	entries := make([]any, 0, len(result.Entries)+len(result.Included))
	for _, res := range result.Entries {
		id, _ := res["id"].(string)
		entries = append(entries, map[string]any{
			"fullUrl":  fmt.Sprintf("%s/%s/%s", baseURL, rt, id),
			"resource": applyProjection(res, summary, elements),
			"search":   map[string]any{"mode": "match"},
		})
	}
	for _, res := range result.Included {
		inclRT, _ := res["resourceType"].(string)
		id, _ := res["id"].(string)
		entries = append(entries, map[string]any{
			"fullUrl":  fmt.Sprintf("%s/%s/%s", baseURL, inclRT, id),
			"resource": applyProjection(res, summary, elements),
			"search":   map[string]any{"mode": "include"},
		})
	}

	base := fmt.Sprintf("%s/%s", baseURL, rt)
	links := []any{
		map[string]any{"relation": "self", "url": base + "?" + pageQuery(params, page, pageSize)},
		map[string]any{"relation": "first", "url": base + "?" + pageQuery(params, 1, pageSize)},
	}
	// result.Total < 0 means the count was skipped (the default _total=none):
	// without a count we can't compute the last page or a count-based next link,
	// so we fall back to a full-page heuristic for "next" and omit "last".
	if result.Total >= 0 {
		lastPage := result.Total / pageSize
		if result.Total%pageSize != 0 {
			lastPage++
		}
		if lastPage < 1 {
			lastPage = 1
		}
		links = append(links, map[string]any{"relation": "last", "url": base + "?" + pageQuery(params, lastPage, pageSize)})
		if page*pageSize < result.Total {
			links = append(links, map[string]any{
				"relation": "next",
				"url":      base + "?" + pageQuery(params, page+1, pageSize),
			})
		}
	} else if len(result.Entries) == pageSize {
		// A full page of matches without a total: there may be more results, so
		// offer "next". A subsequent short/empty page ends the chain (no "next").
		links = append(links, map[string]any{
			"relation": "next",
			"url":      base + "?" + pageQuery(params, page+1, pageSize),
		})
	}
	if page > 1 {
		links = append(links, map[string]any{
			"relation": "previous",
			"url":      base + "?" + pageQuery(params, page-1, pageSize),
		})
	}

	bundle := map[string]any{
		"resourceType": "Bundle",
		"type":         "searchset",
		"link":         links,
		"entry":        entries,
	}
	if result.Total >= 0 {
		bundle["total"] = result.Total
	}
	return bundle
}

// projectionFromParams extracts the _summary mode and the _elements list from
// the request's query params.
func projectionFromParams(params map[string][]string) (summary string, elements []string) {
	// R4 codes are lower case, but clients send _summary=Data / TRUE / Count.
	// Fold the case here so every caller matches on the canonical value, the
	// same way _format is folded in negotiatedFormat.
	summary = strings.ToLower(firstVal(params, "_summary"))
	if e := firstVal(params, "_elements"); e != "" {
		for _, p := range strings.Split(e, ",") {
			if p = strings.TrimSpace(p); p != "" {
				elements = append(elements, p)
			}
		}
	}
	return
}

// alwaysKept are the elements every projected resource must retain regardless
// of _summary / _elements, per the FHIR spec.
var alwaysKept = map[string]bool{"resourceType": true, "id": true, "meta": true}

// applyProjection returns a view of resource reduced according to _summary and
// _elements. _elements takes precedence. Any reduced resource is tagged with
// the SUBSETTED meta tag so clients know not to persist it as authoritative.
//
// _summary=true is approximated by dropping the narrative (text) and contained
// resources: precise per-element summary filtering needs StructureDefinition
// isSummary flags, which are not yet loaded (tracked for the validation phase).
func applyProjection(resource map[string]any, summary string, elements []string) map[string]any {
	switch {
	case len(elements) > 0:
		out := make(map[string]any, len(elements)+len(alwaysKept))
		for k := range alwaysKept {
			if v, ok := resource[k]; ok {
				out[k] = v
			}
		}
		for _, e := range elements {
			if v, ok := resource[e]; ok {
				out[e] = v
			}
		}
		return tagSubsetted(out)
	case summary == "text":
		out := make(map[string]any, 4)
		for k := range alwaysKept {
			if v, ok := resource[k]; ok {
				out[k] = v
			}
		}
		if v, ok := resource["text"]; ok {
			out["text"] = v
		}
		return tagSubsetted(out)
	case summary == "data":
		out := shallowCopy(resource)
		delete(out, "text")
		return tagSubsetted(out)
	case summary == "true":
		rt, _ := resource["resourceType"].(string)
		if paths, ok := r4SummaryElements[rt]; ok && len(paths) > 0 {
			// Extract unique top-level field names from the summary paths.
			// Nested summary (e.g. "link.other") implies keeping the parent
			// element "link" — the caller receives the full parent object.
			topLevel := make(map[string]bool, len(paths))
			for _, p := range paths {
				key := p
				if i := strings.IndexByte(p, '.'); i >= 0 {
					key = p[:i]
				}
				if i := strings.IndexByte(key, '['); i >= 0 {
					key = key[:i] // strip [x] polymorphic suffix
				}
				topLevel[key] = true
			}
			summaryKeys := make([]string, 0, len(topLevel))
			for k := range topLevel {
				summaryKeys = append(summaryKeys, k)
			}
			return applyProjection(resource, "", summaryKeys)
		}
		// Fallback for unknown types: drop narrative and contained only.
		out := shallowCopy(resource)
		delete(out, "text")
		delete(out, "contained")
		return tagSubsetted(out)
	default: // "", "false", "count" (count never reaches here — no entries)
		return resource
	}
}

func shallowCopy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// tagSubsetted adds the SUBSETTED tag to meta.tag (creating meta/tag as needed),
// idempotently.
func tagSubsetted(resource map[string]any) map[string]any {
	const system = "http://terminology.hl7.org/CodeSystem/v3-ObservationValue"
	meta, _ := resource["meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	} else {
		meta = shallowCopy(meta)
	}
	tags, _ := meta["tag"].([]any)
	for _, t := range tags {
		if tm, ok := t.(map[string]any); ok && tm["system"] == system && tm["code"] == "SUBSETTED" {
			resource["meta"] = meta
			return resource
		}
	}
	meta["tag"] = append(tags, map[string]any{"system": system, "code": "SUBSETTED"})
	resource["meta"] = meta
	return resource
}

// ─── $everything ──────────────────────────────────────────────────────────────

func (h *fhirHandler) everything(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")
	since := r.URL.Query().Get("_since")
	typeFilter := r.URL.Query()["_type"]

	var sinceTime time.Time
	sinceValid := false
	if since != "" {
		t, err := time.Parse(time.RFC3339, since)
		if err != nil {
			operationOutcome(w, http.StatusBadRequest, "error", "invalid", "_since must be RFC3339")
			return
		}
		sinceTime = t
		sinceValid = true
	}

	// Read the anchor resource
	anchor, err := h.store.Read(r.Context(), rt, id)
	if err != nil {
		handleError(w, r, err)
		return
	}

	entries := []any{map[string]any{
		"fullUrl":  fmt.Sprintf("%s/%s/%s", h.tenantBaseURL(r.Context()), rt, id),
		"resource": anchor,
		"search":   map[string]any{"mode": "match"},
	}}

	// Forward references (resources this resource points to)
	forward, err := h.store.FetchReferences(r.Context(), rt, id, false)
	if err != nil {
		internalError(w, r, err)
		return
	}

	// Reverse references (resources that point to this resource)
	reverse, err := h.store.FetchReferences(r.Context(), rt, id, true)
	if err != nil {
		internalError(w, r, err)
		return
	}

	seen := map[string]bool{rt + "/" + id: true}
	for _, res := range append(forward, reverse...) {
		inclRT, _ := res["resourceType"].(string)
		inclID, _ := res["id"].(string)
		key := inclRT + "/" + inclID

		if seen[key] {
			continue
		}
		if sinceValid {
			if lu := lastUpdatedStr(res); lu != "" {
				if luTime, err := time.Parse(time.RFC3339, lu); err == nil && !luTime.After(sinceTime) {
					continue
				}
			}
		}
		if len(typeFilter) > 0 && !containsStr(typeFilter, inclRT) {
			continue
		}

		seen[key] = true
		entries = append(entries, map[string]any{
			"fullUrl":  fmt.Sprintf("%s/%s/%s", h.tenantBaseURL(r.Context()), inclRT, inclID),
			"resource": res,
			"search":   map[string]any{"mode": "include"},
		})
	}

	writeFHIR(w, r, http.StatusOK, map[string]any{
		"resourceType": "Bundle",
		"type":         "searchset",
		"total":        len(entries),
		"entry":        entries,
	})
}

// ─── Create ───────────────────────────────────────────────────────────────────

func (h *fhirHandler) create(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")

	var body map[string]any
	var err error
	if rt == "Binary" && !isFHIRMediaType(contentBase(r)) {
		// Native Binary: a non-FHIR Content-Type carries the bytes themselves,
		// which become the Binary content (#116).
		body, err = h.readNativeBinaryBody(r)
		if err != nil {
			writeBodyError(w, "invalid binary body: ", err)
			return
		}
	} else {
		if !requireFHIRContent(w, r) {
			return
		}
		body, err = h.readFHIRBody(r)
		if err != nil {
			writeBodyError(w, "invalid JSON: ", err)
			return
		}
	}

	if bodyRT, ok := body["resourceType"].(string); ok && bodyRT != "" && bodyRT != rt {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "invalid",
			fmt.Sprintf("body resourceType %q does not match URL resource type %q", bodyRT, rt))
		return
	}

	h.coerceStructured(r.Context(), r, body)

	if msg := validateRequiredFields(rt, body); msg != "" {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "required", msg)
		return
	}

	// Conditional create (If-None-Exist): create only if no existing resource
	// matches the query. One match → return it (200, no create); many → 412.
	// A present but blank header gets a 400, not a plain create.
	if ifne := r.Header.Values("If-None-Exist"); len(ifne) > 0 {
		query, err := store.IfNoneExistQuery(ifne[0])
		if err != nil {
			operationOutcome(w, http.StatusBadRequest, "error", "invalid", err.Error())
			return
		}
		existingID, count, err := h.store.ConditionalMatch(r.Context(), rt, query)
		if err != nil {
			if writeSearchParamError(w, err) {
				return
			}
			slog.Error("conditional create match failed", "resourceType", rt, "err", err)
			operationOutcome(w, http.StatusInternalServerError, "error", "exception", "conditional match failed")
			return
		}
		switch {
		case count > 1:
			operationOutcome(w, http.StatusPreconditionFailed, "error", "conflict",
				fmt.Sprintf("If-None-Exist matched %d resources", count))
			return
		case count == 1:
			existing, err := h.store.Read(r.Context(), rt, existingID)
			if err != nil {
				handleError(w, r, err)
				return
			}
			slog.Debug("conditional create matched existing resource", "resourceType", rt, "id", existingID)
			w.Header().Set("Location", fmt.Sprintf("%s/%s/%s", h.tenantBaseURL(r.Context()), rt, existingID))
			setVersionHeaders(w, existing)
			writeWriteResult(w, r, http.StatusOK, existing)
			return
		}
		// count == 0 → fall through to a normal create.
	}

	if stop := h.enforceWrite(w, r, body); stop {
		return
	}

	resource, err := h.store.Create(r.Context(), rt, body)
	if err != nil {
		slog.Error("create failed", "resourceType", rt, "err", err)
		internalError(w, r, err)
		return
	}

	if rt == "SearchParameter" {
		if err := h.store.SyncSearchParameter(r.Context(), resource); err != nil {
			// Non-fatal — log and continue
			_ = err
		}
	}

	h.setWriteHeaders(w, r, rt, resource)
	writeWriteResult(w, r, http.StatusCreated, resource)
}

// ─── Update ───────────────────────────────────────────────────────────────────

func (h *fhirHandler) update(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")
	if rejectOperationID(w, rt, id) {
		return
	}

	if !requireFHIRContent(w, r) {
		return
	}

	body, err := h.readFHIRBody(r)
	if err != nil {
		writeBodyError(w, "invalid JSON: ", err)
		return
	}

	if bodyRT, ok := body["resourceType"].(string); ok && bodyRT != "" && bodyRT != rt {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "invalid",
			fmt.Sprintf("body resourceType %q does not match URL resource type %q", bodyRT, rt))
		return
	}

	if bodyID, ok := body["id"].(string); ok && bodyID != "" && bodyID != id {
		operationOutcome(w, http.StatusBadRequest, "error", "invalid",
			fmt.Sprintf("body id %q does not match URL id %q", bodyID, id))
		return
	}

	h.coerceStructured(r.Context(), r, body)

	if msg := validateRequiredFields(rt, body); msg != "" {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "required", msg)
		return
	}

	ifMatchVersion := -1 // -1 means no If-Match header
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" {
		v, ok := parseIfMatchVersion(ifMatch)
		if !ok {
			operationOutcome(w, http.StatusPreconditionFailed, "error", "conflict",
				"If-Match header contains an invalid version string")
			return
		}
		ifMatchVersion = v
	}

	if stop := h.enforceWrite(w, r, body); stop {
		return
	}

	resource, created, err := h.store.UpdateOrCreate(r.Context(), rt, id, body, ifMatchVersion)
	if err != nil {
		handleError(w, r, err)
		return
	}

	if rt == "SearchParameter" {
		_ = h.store.SyncSearchParameter(r.Context(), resource)
	}

	h.setWriteHeaders(w, r, rt, resource)
	if created {
		writeWriteResult(w, r, http.StatusCreated, resource)
		return
	}
	writeWriteResult(w, r, http.StatusOK, resource)
}

// ─── Patch ────────────────────────────────────────────────────────────────────

// patch dispatches to the correct PATCH implementation based on Content-Type:
//   - application/merge-patch+json (default/unset) → JSON Merge Patch (RFC 7396)
//   - application/json-patch+json                  → JSON Patch (RFC 6902)
//   - application/fhir+json (resourceType=Parameters) → FHIR Patch
func (h *fhirHandler) patch(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")
	if rejectOperationID(w, rt, id) {
		return
	}

	switch contentBase(r) {
	case "application/json-patch+json":
		h.jsonPatch(w, r, rt, id)
	case "application/xml-patch+xml":
		h.xmlPatch(w, r, rt, id)
	case "application/fhir+json", "application/fhir+xml":
		h.fhirPatch(w, r, rt, id)
	default: // application/merge-patch+json or empty
		body, err := h.readFHIRBody(r)
		if err != nil {
			writeBodyError(w, "invalid JSON: ", err)
			return
		}
		resource, err := h.store.Patch(r.Context(), rt, id, body)
		if err != nil {
			handleError(w, r, err)
			return
		}
		h.setWriteHeaders(w, r, rt, resource)
		writeWriteResult(w, r, http.StatusOK, resource)
	}
}

func (h *fhirHandler) jsonPatch(w http.ResponseWriter, r *http.Request, rt, id string) {
	r.Body = http.MaxBytesReader(nil, r.Body, h.maxBodyBytes)
	var ops []map[string]any
	if err := decodeJSONBody(r.Body, &ops); err != nil {
		writeBodyError(w, "invalid JSON Patch: ", err)
		return
	}
	resource, err := h.store.Read(r.Context(), rt, id)
	if err != nil {
		handleError(w, r, err)
		return
	}
	patched, err := patch.ApplyJSONPatch(resource, ops)
	if err != nil {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "invalid", "JSON Patch failed: "+err.Error())
		return
	}
	patched["id"] = id
	patched["resourceType"] = rt
	updated, err := h.store.Update(r.Context(), rt, id, patched, -1)
	if err != nil {
		handleError(w, r, err)
		return
	}
	h.setWriteHeaders(w, r, rt, updated)
	writeWriteResult(w, r, http.StatusOK, updated)
}

func (h *fhirHandler) fhirPatch(w http.ResponseWriter, r *http.Request, rt, id string) {
	// FHIR Patch body is a Parameters resource, in JSON or XML.
	params, err := h.readFHIRBody(r)
	if err != nil {
		writeBodyError(w, "invalid Parameters body: ", err)
		return
	}
	resource, err := h.store.Read(r.Context(), rt, id)
	if err != nil {
		handleError(w, r, err)
		return
	}
	patched, err := patch.ApplyFHIRPatch(resource, params)
	if err != nil {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "invalid", "FHIR Patch failed: "+err.Error())
		return
	}
	patched["id"] = id
	patched["resourceType"] = rt
	updated, err := h.store.Update(r.Context(), rt, id, patched, -1)
	if err != nil {
		handleError(w, r, err)
		return
	}
	h.setWriteHeaders(w, r, rt, updated)
	writeWriteResult(w, r, http.StatusOK, updated)
}

func (h *fhirHandler) xmlPatch(w http.ResponseWriter, r *http.Request, rt, id string) {
	r.Body = http.MaxBytesReader(nil, r.Body, h.maxBodyBytes)
	xmlBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeBodyError(w, "cannot read body: ", err)
		return
	}
	resource, err := h.store.Read(r.Context(), rt, id)
	if err != nil {
		handleError(w, r, err)
		return
	}
	patched, err := patch.ApplyXMLPatch(resource, xmlBytes)
	if err != nil {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "invalid", "XML Patch failed: "+err.Error())
		return
	}
	patched["id"] = id
	patched["resourceType"] = rt
	updated, err := h.store.Update(r.Context(), rt, id, patched, -1)
	if err != nil {
		handleError(w, r, err)
		return
	}
	h.setWriteHeaders(w, r, rt, updated)
	writeWriteResult(w, r, http.StatusOK, updated)
}

// ─── Delete ───────────────────────────────────────────────────────────────────

func (h *fhirHandler) delete(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")
	if rejectOperationID(w, rt, id) {
		return
	}

	if rt == "SearchParameter" {
		_ = h.store.DeleteSearchParameter(r.Context(), id)
	}

	if err := h.store.Delete(r.Context(), rt, id); err != nil {
		handleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ─── Conditional update / delete (collection level) ────────────────────────────

// conditionalUpdate handles PUT /{resourceType}?<search> — update the single
// matching resource, create when none match, and 412 when more than one match.
func (h *fhirHandler) conditionalUpdate(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	query := strings.TrimSpace(r.URL.RawQuery)
	if query == "" {
		operationOutcome(w, http.StatusBadRequest, "error", "invalid", "conditional update requires search criteria")
		return
	}
	if !requireFHIRContent(w, r) {
		return
	}
	body, err := h.readFHIRBody(r)
	if err != nil {
		writeBodyError(w, "invalid JSON: ", err)
		return
	}
	if bodyRT, ok := body["resourceType"].(string); ok && bodyRT != "" && bodyRT != rt {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "invalid",
			fmt.Sprintf("body resourceType %q does not match URL resource type %q", bodyRT, rt))
		return
	}
	h.coerceStructured(r.Context(), r, body)
	if msg := validateRequiredFields(rt, body); msg != "" {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "required", msg)
		return
	}

	existingID, count, err := h.store.ConditionalMatch(r.Context(), rt, query)
	if err != nil {
		if writeSearchParamError(w, err) {
			return
		}
		slog.Error("conditional update match failed", "resourceType", rt, "err", err)
		operationOutcome(w, http.StatusInternalServerError, "error", "exception", "conditional match failed")
		return
	}
	if count > 1 {
		slog.Warn("conditional update matched multiple resources", "resourceType", rt, "count", count)
		operationOutcome(w, http.StatusPreconditionFailed, "error", "conflict",
			fmt.Sprintf("conditional update matched %d resources", count))
		return
	}

	if count == 1 {
		resource, err := h.store.Update(r.Context(), rt, existingID, body, -1)
		if err != nil {
			handleError(w, r, err)
			return
		}
		if rt == "SearchParameter" {
			_ = h.store.SyncSearchParameter(r.Context(), resource)
		}
		h.setWriteHeaders(w, r, rt, resource)
		writeWriteResult(w, r, http.StatusOK, resource)
		return
	}

	// No match → create a new resource.
	resource, err := h.store.Create(r.Context(), rt, body)
	if err != nil {
		slog.Error("conditional update create failed", "resourceType", rt, "err", err)
		internalError(w, r, err)
		return
	}
	if rt == "SearchParameter" {
		_ = h.store.SyncSearchParameter(r.Context(), resource)
	}
	h.setWriteHeaders(w, r, rt, resource)
	writeWriteResult(w, r, http.StatusCreated, resource)
}

// conditionalDelete handles DELETE /{resourceType}?<search> — delete the single
// matching resource. Refuses without criteria (no mass delete) and 412s on more
// than one match (multiple conditional delete is not supported).
func (h *fhirHandler) conditionalDelete(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	query := strings.TrimSpace(r.URL.RawQuery)
	if query == "" {
		operationOutcome(w, http.StatusBadRequest, "error", "invalid",
			"conditional delete requires search criteria")
		return
	}

	existingID, count, err := h.store.ConditionalMatch(r.Context(), rt, query)
	if err != nil {
		if writeSearchParamError(w, err) {
			return
		}
		slog.Error("conditional delete match failed", "resourceType", rt, "err", err)
		operationOutcome(w, http.StatusInternalServerError, "error", "exception", "conditional match failed")
		return
	}
	if count > 1 {
		operationOutcome(w, http.StatusPreconditionFailed, "error", "conflict",
			fmt.Sprintf("conditional delete matched %d resources; multiple delete is not supported", count))
		return
	}
	if count == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if rt == "SearchParameter" {
		_ = h.store.DeleteSearchParameter(r.Context(), existingID)
	}
	if err := h.store.Delete(r.Context(), rt, existingID); err != nil {
		handleError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ─── History ──────────────────────────────────────────────────────────────────

func (h *fhirHandler) history(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")

	entries, err := h.store.GetHistory(r.Context(), rt, id)
	if err != nil {
		internalError(w, r, err)
		return
	}

	bundleEntries := make([]any, 0, len(entries))
	for _, e := range entries {
		rid, _ := e.Resource["id"].(string)
		bundleEntries = append(bundleEntries, map[string]any{
			"fullUrl":  fmt.Sprintf("%s/%s/%s/_history/%d", h.tenantBaseURL(r.Context()), rt, rid, e.VersionID),
			"resource": e.Resource,
			"request":  map[string]any{"method": e.Operation, "url": fmt.Sprintf("%s/%s/%s", h.tenantBaseURL(r.Context()), rt, rid)},
		})
	}

	writeFHIR(w, r, http.StatusOK, map[string]any{
		"resourceType": "Bundle",
		"type":         "history",
		"total":        len(bundleEntries),
		"entry":        bundleEntries,
	})
}

// systemHistory serves GET /fhir/r4/_history — cross-type history.
func (h *fhirHandler) systemHistory(w http.ResponseWriter, r *http.Request) {
	h.serveHistory(w, r, "")
}

func (h *fhirHandler) typeHistory(w http.ResponseWriter, r *http.Request) {
	h.serveHistory(w, r, chi.URLParam(r, "resourceType"))
}

func (h *fhirHandler) serveHistory(w http.ResponseWriter, r *http.Request, rt string) {
	q := r.URL.Query()

	page, _ := strconv.Atoi(q.Get("_page"))
	pageSize, _ := strconv.Atoi(q.Get("_count"))

	var since time.Time
	if s := q.Get("_since"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			since = t
		}
	}

	result, err := h.store.GetTypeHistory(r.Context(), store.HistoryParams{
		ResourceType: rt, // empty string → system-level (cross-type) history
		Since:        since,
		Page:         page,
		PageSize:     pageSize,
	})
	if err != nil {
		internalError(w, r, err)
		return
	}

	if pageSize <= 0 {
		pageSize = 20
	}
	if page <= 0 {
		page = 1
	}

	bundleEntries := make([]any, 0, len(result.Entries))
	for _, e := range result.Entries {
		entryRT := rt
		if entryRT == "" {
			entryRT, _ = e.Resource["resourceType"].(string)
		}
		rid, _ := e.Resource["id"].(string)
		bundleEntries = append(bundleEntries, map[string]any{
			"fullUrl":  fmt.Sprintf("%s/%s/%s/_history/%d", h.tenantBaseURL(r.Context()), entryRT, rid, e.VersionID),
			"resource": e.Resource,
			"request":  map[string]any{"method": e.Operation, "url": fmt.Sprintf("%s/%s/%s", h.tenantBaseURL(r.Context()), entryRT, rid)},
		})
	}

	lastPage := result.Total / pageSize
	if result.Total%pageSize != 0 {
		lastPage++
	}
	if lastPage < 1 {
		lastPage = 1
	}

	var base string
	if rt == "" {
		base = h.tenantBaseURL(r.Context()) + "/_history"
	} else {
		base = fmt.Sprintf("%s/%s/_history", h.tenantBaseURL(r.Context()), rt)
	}
	params := map[string][]string(q)
	links := []any{
		map[string]any{"relation": "self", "url": base + "?" + pageQuery(params, page, pageSize)},
		map[string]any{"relation": "first", "url": base + "?" + pageQuery(params, 1, pageSize)},
		map[string]any{"relation": "last", "url": base + "?" + pageQuery(params, lastPage, pageSize)},
	}
	if page*pageSize < result.Total {
		links = append(links, map[string]any{
			"relation": "next",
			"url":      base + "?" + pageQuery(params, page+1, pageSize),
		})
	}
	if page > 1 {
		links = append(links, map[string]any{
			"relation": "previous",
			"url":      base + "?" + pageQuery(params, page-1, pageSize),
		})
	}

	writeFHIR(w, r, http.StatusOK, map[string]any{
		"resourceType": "Bundle",
		"type":         "history",
		"total":        result.Total,
		"link":         links,
		"entry":        bundleEntries,
	})
}

// validate is the type-level $validate (POST /{type}/$validate).
func (h *fhirHandler) validate(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	if !requireFHIRContent(w, r) {
		return
	}
	body, err := h.readFHIRBody(r)
	if err != nil {
		writeBodyError(w, "invalid JSON: ", err)
		return
	}
	h.runValidate(w, r, body, rt, true)
}

// validateSystem is the system-level $validate (POST [base]/$validate). The
// resource type is taken from the body.
func (h *fhirHandler) validateSystem(w http.ResponseWriter, r *http.Request) {
	if !requireFHIRContent(w, r) {
		return
	}
	body, err := h.readFHIRBody(r)
	if err != nil {
		writeBodyError(w, "invalid JSON: ", err)
		return
	}
	h.runValidate(w, r, body, "", true)
}

// validateInstance is the instance-level $validate (POST /{type}/{id}/$validate).
// With no body it validates the stored resource; with a body it validates that
// (the body must match the URL type/id when both are present).
func (h *fhirHandler) validateInstance(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	id := chi.URLParam(r, "id")

	var body map[string]any
	if r.ContentLength != 0 {
		if !requireFHIRContent(w, r) {
			return
		}
		b, err := h.readFHIRBody(r)
		if err != nil {
			writeBodyError(w, "invalid JSON: ", err)
			return
		}
		body = b
	} else {
		stored, err := h.store.Read(r.Context(), rt, id)
		if err != nil {
			handleError(w, r, err)
			return
		}
		// A stored resource is validated as-is — never unwrapped, so a stored
		// Parameters resource is not mistaken for an operation envelope.
		h.runValidate(w, r, stored, rt, false)
		return
	}
	h.runValidate(w, r, body, rt, true)
}

// runValidate validates a resource against the profiles named by ?profile= or
// meta.profile and writes the OperationOutcome (200 informational when valid,
// 422 with issues when not).
//
// When allowWrapper is set and the body is a Parameters resource, it is treated
// as the operation's input envelope per the FHIR operation framework: the
// resource to validate is taken from the parameter named "resource". urlType,
// when non-empty, is the resource type from the URL; after any unwrapping the
// (inner) resource's type must match it.
func (h *fhirHandler) runValidate(w http.ResponseWriter, r *http.Request, body map[string]any, urlType string, allowWrapper bool) {
	if bodyRT, _ := body["resourceType"].(string); allowWrapper && bodyRT == "Parameters" {
		inner, mode := unwrapValidateParams(body)
		if inner == nil {
			if mode == "delete" {
				// Deletes carry no resource; there is nothing to check.
				writeFHIR(w, r, http.StatusOK, map[string]any{
					"resourceType": "OperationOutcome",
					"issue": []any{map[string]any{
						"severity":    "information",
						"code":        "informational",
						"diagnostics": "Resource is valid",
					}},
				})
				return
			}
			operationOutcome(w, http.StatusBadRequest, "error", "required",
				"$validate requires a resource parameter (Parameters.parameter where name = \"resource\")")
			return
		}
		body = inner
	}
	if bodyRT, ok := body["resourceType"].(string); ok && bodyRT != "" && urlType != "" && bodyRT != urlType {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "invalid",
			fmt.Sprintf("body resourceType %q does not match URL resource type %q", bodyRT, urlType))
		return
	}

	// Match the write paths: coerce XML/Turtle primitives to their declared types
	// before validating, so a structured resource is not falsely rejected for a
	// boolean/integer arriving as a string.
	h.coerceStructured(r.Context(), r, body)

	var profileURLs []string
	if p := r.URL.Query().Get("profile"); p != "" {
		profileURLs = []string{p}
	} else if meta, ok := body["meta"].(map[string]any); ok {
		if profs, ok := meta["profile"].([]any); ok {
			for _, pr := range profs {
				if s, ok := pr.(string); ok && s != "" {
					profileURLs = append(profileURLs, s)
				}
			}
		}
	}

	issues := h.validateAgainstProfiles(r, body, profileURLs)
	// Include base FHIR R4 validation (when enabled) so $validate reports
	// structural problems even when the caller names no profile. Guarded by the
	// same flag as writes so DisableBaseValidation turns the feature off fully.
	if h.baseValidation {
		issues = append(issues, h.baseValidationIssues(r.Context(), body)...)
	}

	if len(issues) == 0 {
		writeFHIR(w, r, http.StatusOK, map[string]any{
			"resourceType": "OperationOutcome",
			"issue": []any{map[string]any{
				"severity":    "information",
				"code":        "informational",
				"diagnostics": "Resource is valid",
			}},
		})
		return
	}

	hasError := false
	fhirIssues := make([]any, 0, len(issues))
	for _, iss := range issues {
		if iss.Severity == "error" {
			hasError = true
		}
		fhirIssues = append(fhirIssues, map[string]any{
			"severity":    iss.Severity,
			"code":        iss.Code,
			"diagnostics": iss.Diagnostics,
			"expression":  []string{iss.Expression},
		})
	}
	// Warnings alone (e.g. base FHIRPath invariants the engine can't fully
	// evaluate) are reported but do not make the resource invalid.
	status := http.StatusOK
	if hasError {
		status = http.StatusUnprocessableEntity
	}
	writeFHIR(w, r, status, map[string]any{
		"resourceType": "OperationOutcome",
		"issue":        fhirIssues,
	})
}

// convert is the system-level $convert operation: it parses the posted resource
// (in any supported wire format) and re-serialises it in the requested format.
func (h *fhirHandler) convert(w http.ResponseWriter, r *http.Request) {
	if !requireFHIRContent(w, r) {
		return
	}
	body, err := h.readFHIRBody(r)
	if err != nil {
		writeBodyError(w, "invalid input: ", err)
		return
	}
	h.coerceStructured(r.Context(), r, body)
	writeFHIR(w, r, http.StatusOK, body)
}

// unwrapValidateParams extracts the resource to validate and the mode code from
// a $validate Parameters envelope. Returns a nil resource when the envelope
// carries none.
func unwrapValidateParams(params map[string]any) (resource map[string]any, mode string) {
	parameters, _ := params["parameter"].([]any)
	for _, raw := range parameters {
		pm, _ := raw.(map[string]any)
		if pm == nil {
			continue
		}
		switch pm["name"] {
		case "resource":
			if res, ok := pm["resource"].(map[string]any); ok && resource == nil {
				resource = res
			}
		case "mode":
			if s, ok := pm["valueCode"].(string); ok {
				mode = s
			} else if s, ok := pm["valueString"].(string); ok {
				mode = s
			}
		}
	}
	return resource, mode
}

// validateAgainstProfiles looks up each profile URL in ig_profiles and runs
// the StructureDefinition validator. Returns an empty slice when no profiles
// are loaded (soft-fail: unrecognised profiles are skipped with a warning).
func (h *fhirHandler) validateAgainstProfiles(r *http.Request, resource map[string]any, profileURLs []string) []validate.Issue {
	if h.pool == nil || len(profileURLs) == 0 {
		return nil
	}
	ctx := r.Context()
	var all []validate.Issue
	for _, profileURL := range profileURLs {
		sd, err := ig.LookupProfile(ctx, h.pool, profileURL)
		if err != nil {
			slog.Warn("profile lookup failed", "url", profileURL, "err", err)
			continue
		}
		if sd == nil {
			slog.Debug("profile not loaded, skipping validation", "url", profileURL)
			continue
		}
		all = append(all, validate.AgainstProfile(resource, sd)...)
	}
	return all
}

// universalSearchParams are the search params the store implements for every
// resource type (handled directly in store.applyParam rather than via the
// per-resource registry). They are advertised on every resource in the
// CapabilityStatement so capability-driven clients discover them.
var universalSearchParams = []struct {
	name      string
	paramType string
}{
	{"_id", "token"},
	{"_lastUpdated", "date"},
	{"_text", "string"},
	{"_content", "string"},
	{"_tag", "token"},
	{"_profile", "uri"},
	{"_security", "token"},
	{"_source", "uri"},
	{"_language", "token"},
	{"_list", "reference"},
}

// ─── Metadata ─────────────────────────────────────────────────────────────────

func (h *fhirHandler) metadata(w http.ResponseWriter, r *http.Request) {
	var packages []ig.PackageResult
	var profiles map[string][]string
	if h.pool != nil {
		packages, _ = ig.LoadedPackages(r.Context(), h.pool)
		profiles, _ = ig.SupportedProfiles(r.Context(), h.pool)
	}

	// Build implementationGuide list
	igURLs := make([]string, 0, len(packages))
	for _, p := range packages {
		igURLs = append(igURLs, fmt.Sprintf("http://hl7.org/fhir/ig/%s/%s", p.Name, p.Version))
	}

	// Build rest.resource list with supportedProfile entries.
	// The list is derived from the loaded search-param registry so it always
	// reflects the full FHIR R4 base spec plus any IG packages loaded at
	// startup — no per-deployment hardcoding required.
	var fhirResourceTypes []string
	if h.registry != nil {
		fhirResourceTypes = h.registry.ResourceTypes()
	}
	referencePolicy := []string{"literal", "logical"}
	if h.refIntegrity {
		referencePolicy = append(referencePolicy, "enforced")
	}
	resources := make([]any, 0, len(fhirResourceTypes))
	for _, rt := range fhirResourceTypes {
		entry := map[string]any{
			"type": rt,
			"interaction": []any{
				map[string]any{"code": "read"},
				map[string]any{"code": "vread"},
				map[string]any{"code": "update"},
				map[string]any{"code": "patch"},
				map[string]any{"code": "delete"},
				map[string]any{"code": "create"},
				map[string]any{"code": "search-type"},
			},
			"versioning":        "versioned",
			"readHistory":       true,
			"updateCreate":      true,
			"conditionalCreate": true,
			"conditionalUpdate": true,
			"conditionalDelete": "single",
			// full-support: read and vread honour both If-None-Match and
			// If-Modified-Since (FHIR R4 conditionalRead).
			"conditionalRead": "full-support",
			// References may be stored as literal "Type/id" or as logical
			// (identifier-based) references; both are indexed by sp_reference.
			// "enforced" is advertised when the store verifies referential
			// integrity on write and delete (validation.referentialIntegrity*).
			"referencePolicy": referencePolicy,
		}
		if profs, ok := profiles[rt]; ok && len(profs) > 0 {
			entry["supportedProfile"] = profs
		}

		// searchParam: every param the registry knows for this resource type,
		// plus the universal params the search layer implements for all types
		// (_id, _lastUpdated, _text, _content — see store.applyParam). These are
		// not stored per-resource in the registry, so they are appended here.
		// searchInclude: reference params can be used as _include targets.
		// (searchRevInclude is intentionally omitted — it requires per-param
		// target-type knowledge the registry's FHIRPath strings don't carry
		// reliably for un-filtered refs like "Encounter.subject".)
		sps := make([]any, 0, len(universalSearchParams)+8)
		for _, u := range universalSearchParams {
			sps = append(sps, map[string]any{"name": u.name, "type": u.paramType})
		}
		if h.registry != nil {
			defs := h.registry.ForResource(rt)
			var includes []string
			for _, d := range defs {
				// Special-type params (e.g. Location.near) fail closed in search, so don't advertise them.
				if d.ParamType == "special" {
					slog.Debug("omitting unsupported search param from CapabilityStatement", "resourceType", rt, "param", d.ParamName, "paramType", d.ParamType)
					continue
				}
				sps = append(sps, map[string]any{
					"name": d.ParamName,
					"type": d.ParamType,
				})
				if d.ParamType == "reference" {
					includes = append(includes, rt+":"+d.ParamName)
				}
			}
			if len(includes) > 0 {
				entry["searchInclude"] = includes
			}
			if revIncludes := h.registry.RevInclude(rt); len(revIncludes) > 0 {
				entry["searchRevInclude"] = revIncludes
			}
		}
		entry["searchParam"] = sps
		// Bulk Data IG: the patient- and group-level exports are advertised on
		// their resource; the system-level one under rest.operation.
		if h.exportEnabled {
			switch rt {
			case "Patient":
				entry["operation"] = []any{map[string]any{"name": "export", "definition": patientExportDefinitionURL}}
			case "Group":
				entry["operation"] = []any{map[string]any{"name": "export", "definition": groupExportDefinitionURL}}
			}
		}
		resources = append(resources, entry)
	}

	operations := []any{
		map[string]any{"name": "everything", "definition": "http://hl7.org/fhir/OperationDefinition/Patient-everything"},
		map[string]any{"name": "everything", "definition": "http://hl7.org/fhir/OperationDefinition/Encounter-everything"},
		map[string]any{"name": "everything", "definition": "http://hl7.org/fhir/OperationDefinition/Group-everything"},
		map[string]any{"name": "validate", "definition": "http://hl7.org/fhir/OperationDefinition/Resource-validate"},
		map[string]any{"name": "meta", "definition": "http://hl7.org/fhir/OperationDefinition/Resource-meta"},
		map[string]any{"name": "meta-add", "definition": "http://hl7.org/fhir/OperationDefinition/Resource-meta-add"},
		map[string]any{"name": "meta-delete", "definition": "http://hl7.org/fhir/OperationDefinition/Resource-meta-delete"},
		map[string]any{"name": "convert", "definition": "http://hl7.org/fhir/OperationDefinition/Resource-convert"},
		map[string]any{"name": "lastn", "definition": "http://hl7.org/fhir/OperationDefinition/Observation-lastn"},
		map[string]any{"name": "document", "definition": "http://hl7.org/fhir/OperationDefinition/Composition-document"},
	}
	if h.reindexEnabled {
		operations = append([]any{
			map[string]any{"name": "reindex", "definition": "https://wso2.github.io/fhir-server/OperationDefinition/reindex.json"},
		}, operations...)
	}
	if h.exportEnabled {
		operations = append([]any{
			map[string]any{"name": "export", "definition": exportDefinitionURL},
		}, operations...)
	}

	cs := map[string]any{
		"resourceType": "CapabilityStatement",
		"status":       "active",
		"kind":         "instance",
		"fhirVersion":  "4.0.1",
		"format":       []string{"application/fhir+json", "application/fhir+xml", "application/fhir+turtle"},
		"patchFormat": []string{
			"application/json-patch+json",
			"application/merge-patch+json",
			"application/xml-patch+xml",
			"application/fhir+json",
			"application/fhir+xml",
		},
		"implementationGuide": igURLs,
		"software": map[string]any{
			"name":    "WSO2 FHIR Server",
			"version": h.serverVersion,
		},
		"rest": []any{map[string]any{
			"mode":     "server",
			"resource": resources,
			"interaction": []any{
				map[string]any{"code": "transaction"},
				map[string]any{"code": "batch"},
				map[string]any{"code": "history-system"},
			},
			"operation": operations,
		}},
	}
	if h.exportEnabled {
		cs["instantiates"] = []string{bulkDataCapabilityURL}
	}
	writeFHIR(w, r, http.StatusOK, cs)
}

// requiredFieldsByType lists, per resource type, the FHIR R4 fields with 1..1
// cardinality that the handler checks on create/update. The set is intentionally
// small: it covers only resources whose required fields are simple top-level
// elements; unknown types and more complex cardinality rules are left to the
// base StructureDefinition validator.
var requiredFieldsByType = map[string][]string{
	"Observation":        {"code"},
	"Encounter":          {"status", "class"},
	"Condition":          {"subject"},
	"DiagnosticReport":   {"status", "code"},
	"AllergyIntolerance": {"patient"},
}

// validateRequiredFields returns a non-empty error message if a key required
// FHIR R4 field is missing or empty in the resource body.
func validateRequiredFields(rt string, body map[string]any) string {
	fields, ok := requiredFieldsByType[rt]
	if !ok {
		return ""
	}
	for _, f := range fields {
		if v, exists := body[f]; !exists || !isPresent(v) {
			return fmt.Sprintf("missing or empty required field %q for %s", f, rt)
		}
	}
	return ""
}

// isPresent reports whether a decoded JSON value carries actual content.
// A required field whose key is present but whose value is null, an empty
// string, or an empty object/array is treated as absent, matching FHIR
// cardinality semantics for 1..1 elements.
func isPresent(v any) bool {
	if v == nil {
		return false
	}
	switch t := v.(type) {
	case string:
		return t != ""
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	}
	return true
}

// enforceWrite runs validation on a create/update and, when there is a blocking
// (error-severity) problem, writes a 422 OperationOutcome and returns true so
// the caller aborts. Base FHIR R4 validation runs when enabled (the default);
// profile validation against meta.profile runs when validateOnWrite is enabled.
// Warning-only findings never block a write.
func (h *fhirHandler) enforceWrite(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
	issues := h.writeValidationIssues(r, body)
	blocking := false
	for _, iss := range issues {
		if iss.Severity == "error" {
			blocking = true
			break
		}
	}
	if !blocking {
		return false
	}
	writeIssues(w, r, issues)
	return true
}

// writeValidationIssues runs base FHIR R4 and (when enabled) profile validation
// on a create/update body and returns the findings without writing a response.
func (h *fhirHandler) writeValidationIssues(r *http.Request, body map[string]any) []validate.Issue {
	var issues []validate.Issue
	if h.baseValidation {
		issues = append(issues, h.baseValidationIssues(r.Context(), body)...)
	}
	if h.validateOnWrite {
		issues = append(issues, h.profileIssues(r, body)...)
	}
	return issues
}

// profileIssues validates body against the profiles named in meta.profile.
func (h *fhirHandler) profileIssues(r *http.Request, body map[string]any) []validate.Issue {
	var profileURLs []string
	if meta, ok := body["meta"].(map[string]any); ok {
		if profs, ok := meta["profile"].([]any); ok {
			for _, pr := range profs {
				if s, ok := pr.(string); ok && s != "" {
					profileURLs = append(profileURLs, s)
				}
			}
		}
	}
	if len(profileURLs) == 0 {
		return nil
	}
	return h.validateAgainstProfiles(r, body, profileURLs)
}

// baseValidationIssues validates body against the base FHIR R4 StructureDefinition
// for its resource type. Structural problems (cardinality, fixed/pattern) are
// reported as errors; FHIRPath invariant failures are demoted to warnings,
// because the server's FHIRPath engine implements a subset of the spec and a
// resource should not be rejected over an invariant it cannot fully evaluate.
// Returns nil when no base definition is loaded for the type.
func (h *fhirHandler) baseValidationIssues(ctx context.Context, body map[string]any) []validate.Issue {
	if h.baseDefs == nil {
		return nil
	}
	rt, _ := body["resourceType"].(string)
	if rt == "" {
		return nil
	}
	prof, err := h.baseDefs.Lookup(ctx, rt)
	if err != nil {
		slog.Warn("base definition lookup failed", "resourceType", rt, "err", err)
		return nil
	}
	if prof == nil {
		return nil
	}
	issues := prof.Validate(body)
	for i := range issues {
		if issues[i].Code == "invariant" {
			issues[i].Severity = "warning"
		}
	}

	// Instance type/shape checking: JSON kinds, primitive lexical rules, and
	// array-vs-scalar shape against the element types declared in the base
	// definitions.
	issues = append(issues, prof.CheckTypes(body, h.typeLookup(ctx))...)
	return issues
}

// typeLookup resolves datatype interiors from the embedded types bundle and
// nested resources (contained, Bundle.entry.resource, …) through the
// base-definition cache.
func (h *fhirHandler) typeLookup(ctx context.Context) validate.Lookup {
	return func(typeName string) *validate.Profile {
		if dt := basedef.Datatype(typeName); dt != nil {
			return dt
		}
		sub, err := h.baseDefs.Lookup(ctx, typeName)
		if err != nil {
			return nil
		}
		return sub
	}
}

// writeIssues emits a 422 OperationOutcome carrying the given validation issues.
func writeIssues(w http.ResponseWriter, r *http.Request, issues []validate.Issue) {
	fhirIssues := make([]any, 0, len(issues))
	for _, iss := range issues {
		fhirIssues = append(fhirIssues, map[string]any{
			"severity":    iss.Severity,
			"code":        iss.Code,
			"diagnostics": iss.Diagnostics,
			"expression":  []string{iss.Expression},
		})
	}
	writeFHIR(w, r, http.StatusUnprocessableEntity, map[string]any{
		"resourceType": "OperationOutcome",
		"issue":        fhirIssues,
	})
}

// ─── Compartment search ───────────────────────────────────────────────────────

// compartmentSearch handles GET /Patient/{id}/Observation and similar compartment
// search requests. The resourceType URL param is the compartment owner type
// (e.g. "Patient"), id is the owner id, and targetResourceType is what to search.
func (h *fhirHandler) compartmentSearch(w http.ResponseWriter, r *http.Request) {
	ownerType := chi.URLParam(r, "resourceType")
	ownerID := chi.URLParam(r, "id")
	targetRT := chi.URLParam(r, "targetResourceType")
	// Names starting with "$" are FHIR operations, not compartment resource types.
	// Reject them here so unknown ops are not misreported as compartment errors.
	if strings.HasPrefix(targetRT, "$") {
		operationOutcome(w, http.StatusBadRequest, "error", "not-supported",
			fmt.Sprintf("Operation %s is not supported on %s", targetRT, ownerType))
		return
	}

	comp := compartment.Lookup(ownerType)
	if comp == nil {
		operationOutcome(w, http.StatusNotFound, "error", "not-found",
			fmt.Sprintf("compartment type %q is not supported; supported: Patient, Encounter, Practitioner", ownerType))
		return
	}

	params := comp.ParamsFor(targetRT)
	if params == nil {
		operationOutcome(w, http.StatusBadRequest, "error", "not-supported",
			fmt.Sprintf("resource type %q is not in the %s compartment", targetRT, ownerType))
		return
	}
	// Filter out empty param names (self-reference rows like Encounter in its own compartment).
	var validParams []string
	for _, p := range params {
		if p != "" {
			validParams = append(validParams, p)
		}
	}
	if len(validParams) == 0 {
		// Type is in the compartment as self-reference — return the owner itself if types match.
		if ownerType == targetRT {
			resource, err := h.store.Read(r.Context(), ownerType, ownerID)
			if err != nil {
				handleError(w, r, err)
				return
			}
			writeFHIR(w, r, http.StatusOK, map[string]any{
				"resourceType": "Bundle", "type": "searchset", "total": 1,
				"entry": []any{map[string]any{
					"fullUrl":  fmt.Sprintf("%s/%s/%s", h.tenantBaseURL(r.Context()), ownerType, ownerID),
					"resource": resource, "search": map[string]any{"mode": "match"},
				}},
			})
		} else {
			writeFHIR(w, r, http.StatusOK, map[string]any{"resourceType": "Bundle", "type": "searchset", "total": 0, "entry": []any{}})
		}
		return
	}

	// Build search params: OR across all compartment reference params, each pointing
	// at the owner. Use comma-OR: "patient=Patient/123,performer=Patient/123" won't
	// work as comma-OR is per-param. Instead, run the first param and accept that
	// the OR across multiple params requires multiple searches merged client-side, OR
	// run the first param only (common case: most resource types have a single param).
	// For completeness, run one search per param and merge deduplicated.
	ownerRef := ownerType + "/" + ownerID
	// Collect extra user-supplied params from the query string.
	extraParams := map[string][]string{}
	for k, vs := range r.URL.Query() {
		extraParams[k] = vs
	}

	page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("_count"))
	if pageSize <= 0 {
		pageSize = 20
	}
	if page <= 0 {
		page = 1
	}

	// Run separate searches per compartment param, deduplicate by id.
	seen := map[string]bool{}
	var allEntries []map[string]any

	for _, param := range validParams {
		searchP := map[string][]string{param: {ownerRef}}
		for k, vs := range extraParams {
			if k != "_page" && k != "_count" {
				searchP[k] = vs
			}
		}
		result, err := h.store.Search(r.Context(), store.SearchParams{
			ResourceType: targetRT,
			Params:       searchP,
			Page:         1,
			PageSize:     1000, // fetch all for dedup; paginate after
		})
		if err != nil {
			if !writeSearchParamError(w, err) {
				internalError(w, r, err)
			}
			return
		}
		for _, entry := range result.Entries {
			id, _ := entry["id"].(string)
			if id != "" && !seen[id] {
				seen[id] = true
				allEntries = append(allEntries, entry)
			}
		}
	}

	// Apply pagination manually.
	total := len(allEntries)
	start := (page - 1) * pageSize
	end := start + pageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}
	page_entries := allEntries[start:end]

	bundleEntries := make([]any, 0, len(page_entries))
	for _, res := range page_entries {
		id, _ := res["id"].(string)
		bundleEntries = append(bundleEntries, map[string]any{
			"fullUrl":  fmt.Sprintf("%s/%s/%s", h.tenantBaseURL(r.Context()), targetRT, id),
			"resource": res,
			"search":   map[string]any{"mode": "match"},
		})
	}
	writeFHIR(w, r, http.StatusOK, map[string]any{
		"resourceType": "Bundle",
		"type":         "searchset",
		"total":        total,
		"entry":        bundleEntries,
	})
}

// ─── Helpers for $everything ──────────────────────────────────────────────────

func lastUpdatedStr(res map[string]any) string {
	if meta, ok := res["meta"].(map[string]any); ok {
		if lu, ok := meta["lastUpdated"].(string); ok {
			return lu
		}
	}
	return ""
}

func containsStr(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// ─── Error handling ───────────────────────────────────────────────────────────

// writeSearchParamError writes a 400 and returns true when err is a search
// parameter the store rejected. Any other error is left to the caller.
func writeSearchParamError(w http.ResponseWriter, err error) bool {
	var unsup *store.UnsupportedParamError
	if errors.As(err, &unsup) {
		operationOutcome(w, http.StatusBadRequest, "error", "not-supported", unsup.Msg)
		return true
	}
	var invalid *store.InvalidParamError
	if errors.As(err, &invalid) {
		operationOutcome(w, http.StatusBadRequest, "error", "invalid", invalid.Msg)
		return true
	}
	return false
}

func handleError(w http.ResponseWriter, r *http.Request, err error) {
	var notFound store.NotFoundError
	if errors.As(err, &notFound) {
		operationOutcome(w, http.StatusNotFound, "error", "not-found", err.Error())
		return
	}
	var gone store.GoneError
	if errors.As(err, &gone) {
		operationOutcome(w, http.StatusGone, "error", "deleted", err.Error())
		return
	}
	var conflict store.ConflictError
	if errors.As(err, &conflict) {
		operationOutcome(w, http.StatusPreconditionFailed, "error", "conflict", err.Error())
		return
	}
	var writeLimit store.WriteLimitError
	if errors.As(err, &writeLimit) {
		operationOutcome(w, http.StatusRequestEntityTooLarge, "error", "too-costly", err.Error())
		return
	}
	var refIntegrity store.ReferentialIntegrityError
	if errors.As(err, &refIntegrity) {
		operationOutcome(w, http.StatusUnprocessableEntity, "error", "processing", err.Error())
		return
	}
	var referencedBy store.ReferencedByError
	if errors.As(err, &referencedBy) {
		operationOutcome(w, http.StatusConflict, "error", "conflict", err.Error())
		return
	}
	internalError(w, r, err)
}

func versionFromMeta(resource map[string]any) string {
	if meta, ok := resource["meta"].(map[string]any); ok {
		if v, ok := meta["versionId"].(string); ok {
			return v
		}
	}
	return "1"
}

// setVersionHeaders sets ETag and, from meta.lastUpdated, Last-Modified.
func setVersionHeaders(w http.ResponseWriter, resource map[string]any) {
	w.Header().Set("ETag", fmt.Sprintf(`W/"%s"`, versionFromMeta(resource)))
	if modified, ok := resourceModTime(resource); ok {
		w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
	}
}

// writeRead writes a read or vread. When If-None-Match or If-Modified-Since
// selects the representation already cached by the client, the response is
// 304 Not Modified with the same validators a 200 would have carried and no
// body (FHIR R4 http.html#cread, RFC 9110 §13.1.2–13.1.3).
func writeRead(w http.ResponseWriter, r *http.Request, resource map[string]any) {
	setVersionHeaders(w, resource)
	if representationNotModified(r, resource) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeFHIR(w, r, http.StatusOK, resource)
}

// representationNotModified reports whether a conditional GET/HEAD is
// satisfied by resource. If-None-Match, when present, replaces
// If-Modified-Since: a list of entity-tags is compared weakly to the
// representation's version, and a lone "*" matches any current
// representation. If-Modified-Since matches when Last-Modified is at or
// before the given HTTP-date. An invalid date, or a resource with no
// meta.lastUpdated, leaves the condition unevaluated.
func representationNotModified(r *http.Request, resource map[string]any) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if header, ok := ifNoneMatchHeader(r); ok {
		return ifNoneMatchNotModified(header, versionFromMeta(resource))
	}
	return modifiedSinceNotModified(r.Header.Get("If-Modified-Since"), resource)
}

func ifNoneMatchHeader(r *http.Request) (string, bool) {
	vals := r.Header.Values("If-None-Match")
	if len(vals) == 0 {
		return "", false
	}
	joined := strings.TrimSpace(strings.Join(vals, ","))
	if joined == "" {
		return "", false
	}
	return joined, true
}

// ifNoneMatchNotModified reports whether header weakly matches versionID.
// A "*" that is the only tag matches. "*" mixed with other tags is ignored
// so a non-compliant list cannot suppress a newer representation.
func ifNoneMatchNotModified(header, versionID string) bool {
	sawTag := false
	sawStar := false
	for _, part := range splitEntityTags(header) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "*" {
			sawStar = true
			continue
		}
		sawTag = true
		if opaque, ok := entityTagOpaque(part); ok && opaque == versionID {
			return true
		}
	}
	return sawStar && !sawTag
}

// splitEntityTags splits an entity-tag list on commas outside quoted tags.
func splitEntityTags(header string) []string {
	var parts []string
	start, quoted := 0, false
	for i := 0; i < len(header); i++ {
		switch header[i] {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				parts = append(parts, header[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, header[start:])
}

// entityTagOpaque returns the version id inside an entity-tag. The weak
// prefix is exactly "W/" (case-sensitive). Quoted tags (W/"1", "1") and the
// unquoted forms accepted on If-Match (W/1, 1) are recognized.
func entityTagOpaque(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "W/") {
		s = strings.TrimSpace(s[len("W/"):])
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" || strings.ContainsAny(s, "\" \t") {
		return "", false
	}
	return s, true
}

// modifiedSinceNotModified reports whether meta.lastUpdated, at HTTP-date
// resolution, is earlier than or equal to header. Invalid dates and missing
// modification times do not match.
func modifiedSinceNotModified(header string, resource map[string]any) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	since, err := http.ParseTime(header)
	if err != nil {
		return false
	}
	modified, ok := resourceModTime(resource)
	if !ok {
		return false
	}
	return !modified.After(since)
}

// resourceModTime is meta.lastUpdated truncated to one second in UTC, which
// is the resolution of the Last-Modified header. Truncating before compare
// keeps If-Modified-Since aligned with the validator this server sends.
func resourceModTime(resource map[string]any) (time.Time, bool) {
	meta, _ := resource["meta"].(map[string]any)
	lastUpdated, _ := meta["lastUpdated"].(string)
	if lastUpdated == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, lastUpdated)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC().Truncate(time.Second), true
}

// setWriteHeaders sets ETag, Last-Modified and the versioned Location for a
// create, update or patch response.
func (h *fhirHandler) setWriteHeaders(w http.ResponseWriter, r *http.Request, rt string, resource map[string]any) {
	id, _ := resource["id"].(string)
	w.Header().Set("Location", fmt.Sprintf("%s/%s/%s/_history/%s", h.tenantBaseURL(r.Context()), rt, id, versionFromMeta(resource)))
	setVersionHeaders(w, resource)
}

// writeWriteResult writes a create, update or patch response in the form the
// Prefer header asks for (FHIR R4 http.html#ops): the resource by default, no
// body for return=minimal, or an OperationOutcome for return=OperationOutcome.
func writeWriteResult(w http.ResponseWriter, r *http.Request, status int, resource map[string]any) {
	switch preferReturn(r) {
	case "minimal":
		w.WriteHeader(status)
	case "OperationOutcome":
		rt, _ := resource["resourceType"].(string)
		id, _ := resource["id"].(string)
		writeFHIR(w, r, status, map[string]any{
			"resourceType": "OperationOutcome",
			"issue": []any{map[string]any{
				"severity":    "information",
				"code":        "informational",
				"diagnostics": fmt.Sprintf("%s/%s saved as version %s", rt, id, versionFromMeta(resource)),
			}},
		})
	default:
		writeFHIR(w, r, status, resource)
	}
}

// preferReturn returns the value of the Prefer header's "return" preference
// (RFC 7240), or "" when it is not set. Preferences are separated by commas;
// what follows a semicolon is a parameter of the preference before it.
func preferReturn(r *http.Request) string {
	for _, header := range r.Header.Values("Prefer") {
		for _, pref := range strings.Split(header, ",") {
			pref, _, _ = strings.Cut(pref, ";")
			name, value, ok := strings.Cut(strings.TrimSpace(pref), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "return") {
				return strings.Trim(strings.TrimSpace(value), `"`)
			}
		}
	}
	return ""
}
