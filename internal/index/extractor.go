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

// Package index extracts search parameter values from a FHIR resource JSON
// and writes them to the sp_* tables.
package index

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/wso2/fhir-server/internal/fhirpath"
	"github.com/wso2/fhir-server/internal/searchparam"
)

// Extractor extracts and persists search index rows for a resource.
type Extractor struct {
	registry *searchparam.Registry
}

func New(registry *searchparam.Registry) *Extractor {
	return &Extractor{registry: registry}
}

// Index extracts all search parameter values from resource and writes them to
// the sp_* tables within tx. It builds a single-resource RowSet and flushes it
// via the batched COPY path, so the standalone indexer shares one write
// implementation with the CRUD and bundle paths.
func (e *Extractor) Index(ctx context.Context, tx pgx.Tx, resourceType, resourceID string, resource map[string]any, lastUpdated time.Time) error {
	var tenant string
	if err := tx.QueryRow(ctx, `SELECT current_setting('app.current_tenant', true)`).Scan(&tenant); err != nil {
		return fmt.Errorf("resolve tenant for index: %w", err)
	}
	// Standalone single-resource indexing (used by maintenance/reindex paths and
	// tests) is unbounded (maxRows 0) and uses the default per-statement chunk.
	rs := NewRowSet(tenant, 0)
	e.Extract(rs, resourceType, resourceID, resource, lastUpdated)
	return rs.Flush(ctx, tx, defaultMaxRowsPerStmt)
}

// Reference is one reference the indexer records for a resource in sp_reference.
type Reference struct {
	Param      string // search parameter name
	TargetType string // referenced resource type ("" when the reference has none)
	TargetID   string
}

// References returns the references the indexer records for resource under the
// named reference search parameters, exactly as Extract writes them to
// sp_reference. It lets a caller evaluate a version of a resource that is not
// the indexed one (Bulk Data export decides the Patient-compartment membership
// of a version from resource_history with it).
func (e *Extractor) References(resourceType string, resource map[string]any, params []string) []Reference {
	rs := NewRowSet("", 0)
	defs := e.registry.ForResource(resourceType)
	for _, d := range defs {
		if d.ParamType == "reference" && slices.Contains(params, d.ParamName) {
			e.appendParam(rs, defs, resourceType, "", resource, d, time.Time{})
		}
	}
	refs := make([]Reference, 0, len(rs.spReference))
	for _, row := range rs.spReference {
		param, _ := row[3].(string)
		targetType, _ := row[4].(string)
		targetID, _ := row[5].(string)
		refs = append(refs, Reference{Param: param, TargetType: targetType, TargetID: targetID})
	}
	return refs
}

// Extract appends all search parameter rows for the given resource to rs without
// writing them. The caller flushes rs (RowSet.Flush) once per transaction, so
// index writes for every resource in a bundle collapse into a handful of COPY
// statements. Replaces the former per-row INSERT batch.
func (e *Extractor) Extract(rs *RowSet, resourceType, resourceID string, resource map[string]any, lastUpdated time.Time) {
	defs := e.registry.ForResource(resourceType)
	for _, d := range defs {
		// Stop early once the transaction's row cap is reached; the writer turns a
		// set LimitHit into a bounded "payload too large" abort. Checking at the
		// loop boundary keeps the overshoot to at most one param's rows.
		if rs.atLimit() {
			rs.LimitHit = true
			return
		}
		e.appendParam(rs, defs, resourceType, resourceID, resource, d, lastUpdated)
	}
	if rs.atLimit() {
		rs.LimitHit = true
		return
	}
	// Universal meta.* params (_tag/_security/_profile/_source) and the
	// resource-level language. These live on Resource/DomainResource and so
	// aren't in the per-resource registry; index them uniformly for every type.
	appendMeta(rs, resourceType, resourceID, resource, lastUpdated)
}

// appendMeta appends sp_* rows for the universal meta search params:
//
//	_tag, _security  → sp_token  (Codings from meta.tag / meta.security)
//	_profile, _source → sp_uri   (meta.profile URLs, meta.source URI)
//	_language        → sp_token  (top-level language code)
func appendMeta(rs *RowSet, rt, rid string, resource map[string]any, lastUpdated time.Time) {
	if meta, ok := resource["meta"].(map[string]any); ok {
		for _, m := range []struct{ field, param string }{{"tag", "_tag"}, {"security", "_security"}} {
			if arr, ok := meta[m.field].([]any); ok {
				for _, c := range arr {
					appendToken(rs, rt, rid, m.param, c, lastUpdated)
				}
			}
		}
		if arr, ok := meta["profile"].([]any); ok {
			for _, p := range arr {
				appendURIValue(rs, rt, rid, "_profile", asString(p))
			}
		}
		appendURIValue(rs, rt, rid, "_source", asString(meta["source"]))
	}
	if lang := asString(resource["language"]); lang != "" {
		// sp_token (resource_id, resource_type, param_name, system, code, display, last_updated)
		// with param_name '_language', empty system/display, code = lang.
		rs.spToken = append(rs.spToken, []any{rs.tenant, rid, rt, "_language", "", lang, "", lastUpdated})
	}
}

// appendURIValue appends a single sp_uri row, skipping empty values.
func appendURIValue(rs *RowSet, rt, rid, param, value string) {
	if value == "" {
		return
	}
	rs.spURI = append(rs.spURI, []any{rs.tenant, rid, rt, param, value})
}

// Delete removes all sp_* rows for a resource in a single batched round-trip.
func Delete(ctx context.Context, tx pgx.Tx, resourceType, resourceID string) error {
	tables := []string{"sp_string", "sp_token", "sp_date", "sp_number", "sp_quantity", "sp_uri", "sp_reference", "sp_composite_token_quantity"}
	batch := &pgx.Batch{}
	for _, tbl := range tables {
		batch.Queue(
			fmt.Sprintf(`DELETE FROM %s WHERE resource_id = $1 AND resource_type = $2 AND tenant_id = current_setting('app.current_tenant', true)`, tbl),
			resourceID, resourceType,
		)
	}
	br := tx.SendBatch(ctx, batch)
	for _, tbl := range tables {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return fmt.Errorf("delete from %s: %w", tbl, err)
		}
	}
	return br.Close()
}

func (e *Extractor) appendParam(rs *RowSet, defs []searchparam.Definition, resourceType, resourceID string, resource map[string]any, d searchparam.Definition, lastUpdated time.Time) {
	vals, err := fhirpath.EvaluatePolymorphic(d.FHIRPath, resource)
	if err != nil {
		return
	}
	// A token ending in exists() is boolean-valued (the seed's
	// "Patient.deceased.exists" is short for R4's "Patient.deceased.exists()
	// and Patient.deceased != false"), but the evaluator passes exists() input
	// through. Index one true/false row so a deceasedDateTime counts as true
	// and an absent element as false.
	if d.ParamType == "token" && (strings.HasSuffix(d.FHIRPath, ".exists") || strings.HasSuffix(d.FHIRPath, ".exists()")) {
		present := false
		for _, v := range vals {
			if b, ok := v.(bool); !ok || b {
				present = true
				break
			}
		}
		vals = []any{present}
	}
	if len(vals) == 0 {
		return
	}

	switch d.ParamType {
	case "string":
		appendString(rs, resourceType, resourceID, d.ParamName, vals)
	case "token":
		appendTokenValues(rs, resourceType, resourceID, d.ParamName, vals, lastUpdated)
	case "date", "dateTime", "instant", "Period":
		appendDate(rs, resourceType, resourceID, d.ParamName, vals, lastUpdated)
	case "number":
		appendNumber(rs, resourceType, resourceID, d.ParamName, vals, lastUpdated)
	case "quantity":
		appendQuantity(rs, resourceType, resourceID, d.ParamName, vals, lastUpdated)
	case "uri":
		appendURI(rs, resourceType, resourceID, d.ParamName, vals)
	case "reference":
		appendReference(rs, resourceType, resourceID, d.ParamName, vals, lastUpdated)
	case "composite":
		// vals are the composite's element instances: the FHIRPath root expression
		// (e.g. Observation, or Observation.component) evaluated against the
		// resource. appendComposite pairs the two component values WITHIN each
		// element so multi-component resources don't cross-match (FHIR composite
		// semantics). Only token+quantity composites are materialised here; other
		// component-type pairs keep the legacy query-time EXISTS path.
		e.appendComposite(rs, defs, resourceType, resourceID, d, vals, lastUpdated)
	}
}

// ─── sp_string ────────────────────────────────────────────────────────────────

// appendString buffers sp_string rows for a string search param. A plain string
// becomes one row; a complex value (HumanName, Address) becomes one row per
// text part listed in stringParts.
func appendString(rs *RowSet, rt, rid, param string, vals []any) {
	seen := map[string]struct{}{}
	// add buffers one row, skipping empty and already-seen strings. Complex values
	// fan out into many rows, so the row cap is enforced here rather than only
	// between params in Extract.
	add := func(s string) {
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		if rs.atLimit() {
			rs.LimitHit = true
			return
		}
		seen[s] = struct{}{}
		rs.spString = append(rs.spString, []any{rs.tenant, rid, rt, param, s, strings.ToLower(s)})
	}
	for _, v := range vals {
		if rs.LimitHit {
			return
		}
		if m, ok := v.(map[string]any); ok {
			// HumanName / Address: index each text part (family, given, city, ...)
			// as its own row, so a search matches if any one part matches.
			matched := false
			for _, k := range stringParts {
				switch p := m[k].(type) {
				case string:
					matched = true
					add(p)
				case []any:
					matched = true
					for _, e := range p {
						add(asString(e))
					}
				}
			}
			if matched {
				continue
			}
			// Any other object (e.g. an Identifier behind a custom param) has none
			// of those parts; keep indexing its text as before rather than dropping it.
		}
		add(asString(v))
	}
}

// stringParts are the text-bearing fields of HumanName and Address, the complex
// types a string search param (Patient.name, Patient.address) can point at.
var stringParts = []string{
	"family", "given", "prefix", "suffix", "text", // HumanName
	"line", "city", "district", "state", "postalCode", "country", // Address
}

// ─── sp_token ─────────────────────────────────────────────────────────────────

func appendTokenValues(rs *RowSet, rt, rid, param string, vals []any, lastUpdated time.Time) {
	for _, v := range vals {
		switch val := v.(type) {
		case map[string]any: // Coding, CodeableConcept, Identifier, or ContactPoint
			if codings, ok := val["coding"].([]any); ok {
				// CodeableConcept. Index each Coding, then the concept's own text.
				for _, c := range codings {
					appendToken(rs, rt, rid, param, c, lastUpdated)
				}
				appendCodeableConceptText(rs, rt, rid, param, val, codings, lastUpdated)
			} else if textOnlyCodeableConcept(val) {
				// CodeableConcept with text and no coding array.
				appendCodeableConceptText(rs, rt, rid, param, val, nil, lastUpdated)
			} else {
				// Plain Coding, Identifier, or ContactPoint.
				appendToken(rs, rt, rid, param, val, lastUpdated)
			}
		case bool:
			code := "false"
			if val {
				code = "true"
			}
			rs.spToken = append(rs.spToken, []any{rs.tenant, rid, rt, param, "", code, "", lastUpdated})
		case string:
			rs.spToken = append(rs.spToken, []any{rs.tenant, rid, rt, param, "", val, "", lastUpdated})
		}
	}
}

// appendCodeableConceptText stores CodeableConcept.text in sp_token.display so
// token :text can match it. FHIR R4 :text searches Coding.display and
// CodeableConcept.text (case-insensitive substring), not the code. The text is
// never written into system or code, and this path does not emit :of-type rows.
// When a coding on this concept is actually indexed with the same display, that
// row already covers :text and no second row is written. Resources indexed
// before this change have no text row; run $reindex so existing data picks it up.
func appendCodeableConceptText(rs *RowSet, rt, rid, param string, concept map[string]any, codings []any, lastUpdated time.Time) {
	text := strings.TrimSpace(asString(concept["text"]))
	if text == "" || codeableConceptTextCovered(codings, text) {
		return
	}
	rs.spToken = append(rs.spToken, []any{rs.tenant, rid, rt, param, "", "", text, lastUpdated})
}

// codeableConceptTextCovered reports whether some coding that appendToken would
// store already carries this text as its display. A coding with no code is not
// stored, so its display does not count.
func codeableConceptTextCovered(codings []any, text string) bool {
	for _, c := range codings {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		code := asString(m["code"])
		if code == "" {
			code = asString(m["value"])
		}
		if code == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(asString(m["display"])), text) {
			return true
		}
	}
	return false
}

// textOnlyCodeableConcept reports a CodeableConcept that has human text and no
// coding array. Coding, Identifier, and ContactPoint carry system, code,
// display, or value and stay on the appendToken path.
func textOnlyCodeableConcept(val map[string]any) bool {
	if strings.TrimSpace(asString(val["text"])) == "" {
		return false
	}
	return asString(val["code"]) == "" && asString(val["value"]) == "" &&
		asString(val["system"]) == "" && asString(val["display"]) == ""
}

// OfTypeSuffix is appended to a token param name to store the auxiliary index
// row used by the :of-type modifier. The row carries the Identifier.type
// coding (system, code) plus the identifier value in the display column.
const OfTypeSuffix = ":of-type"

func appendToken(rs *RowSet, rt, rid, param string, v any, lastUpdated time.Time) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	sys := asString(m["system"])
	code := asString(m["code"])
	display := asString(m["display"])
	value := asString(m["value"])
	// Identifier and ContactPoint carry their token in "value" rather than
	// "code"; fall back to it so identifier/telecom token searches match.
	if code == "" {
		code = value
	}
	if code == "" {
		return
	}
	rs.spToken = append(rs.spToken, []any{rs.tenant, rid, rt, param, sys, code, display, lastUpdated})

	// :of-type support — only for Identifiers that carry a type.coding and a value.
	// Store an auxiliary row keyed by "<param>:of-type" with the type's
	// system/code and the identifier value in display.
	if value != "" {
		if typ, ok := m["type"].(map[string]any); ok {
			if codings, ok := typ["coding"].([]any); ok {
				for _, c := range codings {
					cm, _ := c.(map[string]any)
					if cm == nil {
						continue
					}
					tSys := asString(cm["system"])
					tCode := asString(cm["code"])
					if tCode == "" {
						continue
					}
					rs.spToken = append(rs.spToken, []any{rs.tenant, rid, rt, param + OfTypeSuffix, tSys, tCode, value, lastUpdated})
				}
			}
		}
	}
}

// ─── sp_date ──────────────────────────────────────────────────────────────────

func appendDate(rs *RowSet, rt, rid, param string, vals []any, lastUpdated time.Time) {
	for _, v := range vals {
		low, high, err := parseDateRange(v)
		if err != nil {
			continue
		}
		// last_updated mirrors resources.last_updated so the id-first date fetch can
		// sort candidates from idx_sp_date_recent without a resources lookup.
		rs.spDate = append(rs.spDate, []any{rs.tenant, rid, rt, param, low, high, lastUpdated})
	}
}

func parseDateRange(v any) (low, high time.Time, err error) {
	switch val := v.(type) {
	case string:
		return expandDateString(val)
	case map[string]any:
		// Period: {start, end}
		startStr := asString(val["start"])
		endStr := asString(val["end"])
		if startStr == "" && endStr == "" {
			return time.Time{}, time.Time{}, fmt.Errorf("empty period")
		}
		if startStr != "" {
			low, _, err = expandDateString(startStr)
			if err != nil {
				return
			}
		} else {
			low = time.Time{}
		}
		if endStr != "" {
			_, high, err = expandDateString(endStr)
			if err != nil {
				return
			}
		} else {
			high = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
		}
		return
	}
	return time.Time{}, time.Time{}, fmt.Errorf("unsupported date type %T", v)
}

var dateLayouts = []string{
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02",
	"2006-01",
	"2006",
}

func expandDateString(s string) (low, high time.Time, err error) {
	s = strings.TrimSpace(s)
	switch len(s) {
	case 4: // YYYY
		y, e := strconv.Atoi(s[0:4])
		if e != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid year %q: %w", s, e)
		}
		low = time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC)
		high = time.Date(y, 12, 31, 23, 59, 59, 0, time.UTC)
	case 7: // YYYY-MM
		if s[4] != '-' {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid year-month %q", s)
		}
		y, e1 := strconv.Atoi(s[0:4])
		mi, e2 := strconv.Atoi(s[5:7])
		if e1 != nil || e2 != nil || mi < 1 || mi > 12 {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid year-month %q", s)
		}
		m := time.Month(mi)
		low = time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
		high = time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Second)
	case 10: // YYYY-MM-DD
		t, e := time.ParseInLocation("2006-01-02", s, time.UTC)
		if e != nil {
			return time.Time{}, time.Time{}, e
		}
		low = t
		high = t.Add(24*time.Hour - time.Second)
	default:
		// Full datetime
		for _, layout := range dateLayouts {
			t, e := time.Parse(layout, s)
			if e == nil {
				return t, t, nil
			}
		}
		return time.Time{}, time.Time{}, fmt.Errorf("cannot parse date %q", s)
	}
	return
}

// ─── sp_number ────────────────────────────────────────────────────────────────

func appendNumber(rs *RowSet, rt, rid, param string, vals []any, lastUpdated time.Time) {
	for _, v := range vals {
		f, ok := toFloat(v)
		if !ok {
			continue
		}
		// ±5 ULP as implicit precision range
		eps := math.Abs(f) * 1e-7
		// last_updated mirrors resources.last_updated so the id-first fetch can
		// sort candidates from idx_sp_num_range without a resources lookup.
		rs.spNumber = append(rs.spNumber, []any{rs.tenant, rid, rt, param, f, f - eps, f + eps, lastUpdated})
	}
}

// ─── sp_quantity ──────────────────────────────────────────────────────────────

func appendQuantity(rs *RowSet, rt, rid, param string, vals []any, lastUpdated time.Time) {
	for _, v := range vals {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		f, ok := toFloat(m["value"])
		if !ok {
			continue
		}
		sys := asString(m["system"])
		code := asString(m["code"])
		low, high := precisionRange(f)
		// last_updated mirrors resources.last_updated so the id-first fetch can
		// sort candidates from idx_sp_qty_raw without a resources lookup.
		rs.spQuantity = append(rs.spQuantity, []any{rs.tenant, rid, rt, param, f, low, high, sys, code, lastUpdated})
	}
}

// precisionRange returns the implicit-precision [low, high] band around f
// (±~5 ULP), FHIR's "approximately equal" tolerance. sp_quantity and
// sp_composite_token_quantity share it so both encode the same range for a
// given quantity value; keep them identical or bounded composite searches
// would disagree with plain quantity searches at the range edges.
func precisionRange(f float64) (low, high float64) {
	eps := math.Abs(f) * 1e-7
	return f - eps, f + eps
}

// ─── sp_composite_token_quantity ────────────────────────────────────────────────

// compositeCoding is one token value (system+code) of a composite's token
// component, paired at write time with the quantity component of the same element.
type compositeCoding struct {
	system string
	code   string
}

// appendComposite materialises token+quantity composite pairs for one composite
// search parameter. elements are the composite's element instances — the root
// FHIRPath (e.g. Observation, or Observation.component) already evaluated against
// the resource. For each element it pairs that element's token codings with that
// element's quantity value(s), never across elements, matching FHIR composite
// semantics (a multi-component Observation must not cross-match component A's code
// with component B's value). Only token+quantity composites are handled; other
// component-type pairs return without writing and keep the legacy query path.
func (e *Extractor) appendComposite(rs *RowSet, defs []searchparam.Definition, rt, rid string, d searchparam.Definition, elements []any, lastUpdated time.Time) {
	if len(d.Components) < 2 {
		return
	}
	type0 := componentType(defs, d.Components[0].Expression)
	type1 := componentType(defs, d.Components[1].Expression)
	var tokenExpr, qtyExpr string
	switch {
	case type0 == "token" && type1 == "quantity":
		tokenExpr, qtyExpr = d.Components[0].Expression, d.Components[1].Expression
	case type0 == "quantity" && type1 == "token":
		tokenExpr, qtyExpr = d.Components[1].Expression, d.Components[0].Expression
	default:
		return
	}

	for _, el := range elements {
		// The token×quantity pairing below is the write path's one combinatorial
		// loop, so it is the most likely place to explode; guard both loop levels
		// against the row cap so a single element cannot balloon the row set.
		if rs.atLimit() {
			rs.LimitHit = true
			return
		}
		em, ok := el.(map[string]any)
		if !ok {
			continue
		}
		tokenVals, err := fhirpath.EvaluatePolymorphic(normalizeAs(tokenExpr), em)
		if err != nil || len(tokenVals) == 0 {
			continue
		}
		qtyVals, err := fhirpath.EvaluatePolymorphic(normalizeAs(qtyExpr), em)
		if err != nil || len(qtyVals) == 0 {
			continue
		}
		codings := extractCompositeCodings(tokenVals)
		if len(codings) == 0 {
			continue
		}
		for _, qv := range qtyVals {
			if rs.atLimit() {
				rs.LimitHit = true
				return
			}
			qm, ok := qv.(map[string]any)
			if !ok {
				continue
			}
			f, ok := toFloat(qm["value"])
			if !ok {
				continue
			}
			low, high := precisionRange(f)
			qSys := asString(qm["system"])
			qCode := asString(qm["code"])
			for _, tc := range codings {
				rs.spComposite = append(rs.spComposite, []any{rs.tenant, rid, rt, d.ParamName, tc.system, tc.code, f, low, high, qSys, qCode, lastUpdated})
			}
		}
	}
}

// componentType resolves a composite component expression (relative FHIRPath such
// as "code" or "value.as(Quantity)") to the FHIR search param type it indexes,
// using the registry. Mirrors the resolution in internal/store (resolveComponentName)
// but returns only the type, which is all the indexer needs to route the pair.
// defs are the resource type's definitions.
func componentType(defs []searchparam.Definition, expr string) string {
	if expr == "" {
		return ""
	}
	// Exact FHIRPath match.
	for _, d := range defs {
		if d.FHIRPath == expr {
			return d.ParamType
		}
	}
	// Type hint from ".as(Type)".
	typeHint := ""
	plain := expr
	if i := strings.Index(plain, ".as("); i >= 0 {
		if end := strings.IndexByte(plain[i:], ')'); end >= 0 {
			typeHint = plain[i+4 : i+end]
		}
		plain = plain[:i]
	}
	switch typeHint {
	case "Quantity", "SampledData":
		return "quantity"
	case "CodeableConcept":
		return "token"
	}
	// Strip a leading resource-type prefix, then match by param name.
	if dot := strings.IndexByte(plain, '.'); dot >= 0 {
		plain = plain[dot+1:]
	}
	for _, d := range defs {
		if d.ParamName == plain {
			return d.ParamType
		}
	}
	return ""
}

// normalizeAs rewrites the FHIRPath ".as(Type)" cast used in composite component
// expressions (e.g. "value.as(Quantity)") into the ".ofType(Type)" form the
// evaluator understands and resolves to the concrete polymorphic field.
func normalizeAs(expr string) string {
	return strings.ReplaceAll(expr, ".as(", ".ofType(")
}

// extractCompositeCodings flattens a token component's evaluated values
// (CodeableConcepts, Codings, or bare code strings) into system+code pairs,
// following the same fallback rules as appendToken (Identifier/ContactPoint carry
// their token in "value"). Values with no usable code are dropped.
func extractCompositeCodings(vals []any) []compositeCoding {
	var out []compositeCoding
	add := func(c any) {
		m, ok := c.(map[string]any)
		if !ok {
			return
		}
		code := asString(m["code"])
		if code == "" {
			code = asString(m["value"])
		}
		if code == "" {
			return
		}
		out = append(out, compositeCoding{system: asString(m["system"]), code: code})
	}
	for _, v := range vals {
		switch val := v.(type) {
		case map[string]any:
			if codings, ok := val["coding"].([]any); ok {
				for _, c := range codings {
					add(c)
				}
			} else {
				add(val)
			}
		case string:
			if val != "" {
				out = append(out, compositeCoding{code: val})
			}
		}
	}
	return out
}

// ─── sp_uri ───────────────────────────────────────────────────────────────────

func appendURI(rs *RowSet, rt, rid, param string, vals []any) {
	for _, v := range vals {
		s := asString(v)
		if s == "" {
			continue
		}
		rs.spURI = append(rs.spURI, []any{rs.tenant, rid, rt, param, s})
	}
}

// ─── sp_reference ─────────────────────────────────────────────────────────────

func appendReference(rs *RowSet, rt, rid, param string, vals []any, lastUpdated time.Time) {
	for _, v := range vals {
		m, ok := v.(map[string]any)
		if !ok {
			// May be a plain reference string
			if s := asString(v); s != "" {
				tType, tID := parseRefString(s)
				// last_updated mirrors resources.last_updated so the sp-first
				// reference walk sorts candidates from idx_sp_ref_recent directly.
				// identifier_system / identifier_value are empty for a bare reference.
				rs.spReference = append(rs.spReference, []any{rs.tenant, rid, rt, param, tType, tID, "", "", lastUpdated})
			}
			continue
		}
		ref := asString(m["reference"])
		var tType, tID string
		if ref != "" {
			tType, tID = parseRefString(ref)
		} else if inlineType, ok := m["resourceType"].(string); ok {
			// The search parameter points at an inline resource rather than a
			// Reference (Bundle composition/message use Bundle.entry[0].resource).
			// Index it as ResourceType/id so chained searches resolve.
			tType, tID = inlineType, asString(m["id"])
		}

		var idSys, idVal string
		if id, ok := m["identifier"].(map[string]any); ok {
			idSys = asString(id["system"])
			idVal = asString(id["value"])
		}

		rs.spReference = append(rs.spReference, []any{rs.tenant, rid, rt, param, tType, tID, idSys, idVal, lastUpdated})
	}
}

// parseRefString splits "Patient/123" into ("Patient", "123"). Versioned
// references like "Patient/123/_history/2" have the history suffix stripped
// before splitting so the parser doesn't treat "_history" as the id segment.
func parseRefString(ref string) (resourceType, id string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	if i := strings.Index(ref, "/_history/"); i >= 0 {
		ref = ref[:i]
	}
	if idx := strings.LastIndex(ref, "/"); idx >= 0 {
		pre := ref[:idx]
		if slashIdx := strings.LastIndex(pre, "/"); slashIdx >= 0 {
			resourceType = pre[slashIdx+1:]
		} else {
			resourceType = pre
		}
		id = ref[idx+1:]
		return
	}
	return "", ref
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func asString(v any) string {
	if v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return s
	default:
		return fmt.Sprintf("%v", v)
	}
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}
