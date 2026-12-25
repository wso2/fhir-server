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

// Package fhirpath implements a targeted FHIRPath evaluator covering the
// subset of expressions used in FHIR R4 search parameter definitions.
//
// Supported constructs:
//   - Path traversal:    Patient.name.family
//   - Union:             Patient.name | Patient.telecom
//   - ofType():          Observation.value.ofType(Quantity)
//   - where():           Patient.name.where(use='official')
//   - exists():          Patient.name.exists()
//   - Implicit flattening of arrays at every step
package fhirpath

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Evaluate evaluates a FHIRPath expression against a FHIR resource (as
// map[string]any decoded from JSON) and returns all matched leaf values.
//
// Union alternatives (|) are evaluated independently and their results merged.
// Within each alternative the nodes form a chain: output of one node is the
// input to the next (FHIRPath implicit iteration semantics).
func Evaluate(expr string, resource map[string]any) ([]any, error) {
	expr = strings.TrimSpace(expr)
	chains, err := parse(expr)
	if err != nil {
		return nil, err
	}
	var results []any
	for _, chain := range chains {
		// Start each chain with the resource as the single input.
		current := []any{resource}
		for i := 0; i < len(chain); i++ {
			// field.ofType(Type) is either a choice-type path, where the JSON
			// key is fieldType, or a native type filter on an existing field
			// such as entry.resource.ofType(Patient). Handle the pair together
			// so both work without rewriting the expression text.
			if n := chain[i]; n.kind == kindPath && i+1 < len(chain) && chain[i+1].kind == kindOfType {
				next, err := evalFieldOfType(n, chain[i+1], current)
				if err != nil {
					return nil, err
				}
				current = next
				i++ // the ofType node is consumed here
				continue
			}
			next, err := evalNode(chain[i], current)
			if err != nil {
				return nil, err
			}
			current = next
		}
		results = append(results, current...)
	}
	return results, nil
}

// evalFieldOfType evaluates field.ofType(Type). When the field resolves, the
// type is applied as a filter, which is what entry.resource.ofType(Patient)
// needs. When it does not resolve, the field is a FHIR choice element whose
// concrete key is field+Type, such as valueQuantity for value.ofType(Quantity).
func evalFieldOfType(field, of node, inputs []any) ([]any, error) {
	var out []any
	for _, input := range inputs {
		if m, ok := input.(map[string]any); ok {
			if v, exists := m[field.field]; exists {
				// The field is present: ofType acts as a filter on its value.
				filtered, err := applyNode(of, elementsOf(v))
				if err != nil {
					return nil, err
				}
				out = append(out, filtered...)
				continue
			}
			if v, exists := m[choiceKey(field.field, of.typeName)]; exists {
				// Choice element: the concrete key is field+Type.
				out = append(out, elementsOf(v)...)
			}
			continue
		}
		vals, err := applyNode(field, input)
		if err != nil {
			return nil, err
		}
		if len(vals) > 0 {
			filtered, err := applyNode(of, vals)
			if err != nil {
				return nil, err
			}
			out = append(out, filtered...)
		}
	}
	return out, nil
}

func elementsOf(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return []any{v}
}

// choiceKey returns the concrete JSON key for a choice element, e.g.
// ("value", "Quantity") -> "valueQuantity".
func choiceKey(field, typeName string) string {
	if typeName == "" {
		return field
	}
	return field + strings.ToUpper(typeName[:1]) + typeName[1:]
}

// ─── AST ─────────────────────────────────────────────────────────────────────

type nodeKind int

const (
	kindPath           nodeKind = iota // foo.bar.baz
	kindOfType                         // .ofType(X)
	kindWhere                          // .where(key='val')
	kindWhereResolveIs                 // .where(resolve() is Type)
	kindExists                         // .exists()
	kindExtension                      // .extension('url')
)

type node struct {
	kind     nodeKind
	field    string // for kindPath
	hasIndex bool   // for kindPath: an explicit [n] selector
	index    int    // for kindPath: the selected element
	typeName string // for kindOfType, kindWhereResolveIs
	whereKey string // for kindWhere
	whereVal string // for kindWhere
	extURL   string // for kindExtension
}

// ─── Parser ───────────────────────────────────────────────────────────────────

// parseCache memoises the compiled AST of each FHIRPath expression (bounded,
// see exprCache).
// Search-parameter expressions are a small fixed set re-evaluated against every
// indexed resource, so without this each resource re-tokenises and re-parses
// ~20–40 expressions from scratch — pure wasted CPU on the ingest hot path.
//
// The cached *parseResult is treated as immutable: evalNode only reads the node
// tree, never mutates it, so a single compiled AST is safe to share across
// concurrent evaluations.
var parseCache = newExprCache[*parseResult](maxCachedExpressions)

type parseResult struct {
	chains [][]node
	err    error
}

// parse splits a union expression and returns one node-chain per alternative.
// Each chain is evaluated sequentially; results across chains are unioned.
// Results (including parse errors) are memoised per expression string.
func parse(expr string) ([][]node, error) {
	if pr, ok := parseCache.load(expr); ok {
		return pr.chains, pr.err
	}
	chains, err := parseUncached(expr)
	parseCache.store(expr, &parseResult{chains: chains, err: err})
	return chains, err
}

func parseUncached(expr string) ([][]node, error) {
	parts := splitUnion(expr)
	var chains [][]node
	for _, p := range parts {
		chain, err := parseChain(strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		chains = append(chains, chain)
	}
	return chains, nil
}

// splitUnion splits on | but not inside parentheses.
func splitUnion(expr string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(expr); i++ {
		switch expr[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '|':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(expr[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(expr[start:]))
	return parts
}

// parseChain parses a single (non-union) expression into a sequence of nodes
// that will be evaluated left-to-right.
func parseChain(expr string) ([]node, error) {
	// Tokenise by splitting on dots, but keep function-call args intact.
	tokens := tokenise(expr)
	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty expression")
	}

	// Strip leading resource type (first segment with capital letter) — the
	// evaluator is called with the resource already, so "Patient.name" and
	// "name" are equivalent when applied to a Patient.
	if len(tokens) > 0 && isResourceType(tokens[0]) {
		tokens = tokens[1:]
	}

	var nodes []node
	for _, tok := range tokens {
		n, err := parseToken(tok)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// tokenise splits a dot-path expression into tokens, keeping parenthesised
// argument groups together.
func tokenise(expr string) []string {
	var tokens []string
	depth := 0
	start := 0
	for i := 0; i < len(expr); i++ {
		switch expr[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '.':
			if depth == 0 && i > start {
				tokens = append(tokens, expr[start:i])
				start = i + 1
			}
		}
	}
	if start < len(expr) {
		tokens = append(tokens, expr[start:])
	}
	return tokens
}

func parseToken(tok string) (node, error) {
	tok = strings.TrimSpace(tok)

	if strings.HasPrefix(tok, "ofType(") && strings.HasSuffix(tok, ")") {
		return node{kind: kindOfType, typeName: tok[7 : len(tok)-1]}, nil
	}

	if strings.HasPrefix(tok, "where(") && strings.HasSuffix(tok, ")") {
		inner := tok[6 : len(tok)-1]
		return parseWhere(inner)
	}

	if tok == "exists()" || tok == "exists" {
		return node{kind: kindExists}, nil
	}

	if strings.HasPrefix(tok, "extension(") && strings.HasSuffix(tok, ")") {
		url := strings.Trim(tok[10:len(tok)-1], `'"`)
		return node{kind: kindExtension, extURL: url}, nil
	}

	// Plain field name, optionally with an array index selector such as
	// Bundle.entry[0].resource. The index selects a single element; without it
	// the field returns every element.
	field := tok
	n := node{kind: kindPath}
	if i := strings.IndexByte(tok, '['); i >= 0 {
		if j := strings.IndexByte(tok[i:], ']'); j > 0 {
			if v, err := strconv.Atoi(tok[i+1 : i+j]); err == nil {
				field = tok[:i]
				n.hasIndex = true
				n.index = v
			}
		}
	}
	n.field = field
	return n, nil
}

func parseWhere(inner string) (node, error) {
	inner = strings.TrimSpace(inner)

	// resolve() is Type — keep only references whose target is the named type.
	// Used by many standard params (e.g. patient on Encounter is
	// "Encounter.subject.where(resolve() is Patient)"). Without this case the
	// clause falls through to the unsupported branch below and the indexer
	// extracts nothing for ~50 patient/source/etc. params.
	if rest, ok := strings.CutPrefix(inner, "resolve()"); ok {
		rest = strings.TrimSpace(rest)
		if t, ok := strings.CutPrefix(rest, "is "); ok {
			typeName := strings.TrimSpace(t)
			if typeName != "" {
				return node{kind: kindWhereResolveIs, typeName: typeName}, nil
			}
		}
	}

	// Supports: key = 'value'  or  key != 'value'
	// "!=" must be checked before "=" to avoid matching the "=" inside "!="
	for _, sep := range []string{"!=", "="} {
		idx := strings.Index(inner, sep)
		if idx < 0 {
			continue
		}
		key := strings.TrimSpace(inner[:idx])
		val := strings.TrimSpace(inner[idx+len(sep):])
		val = strings.Trim(val, `'"`)
		return node{kind: kindWhere, whereKey: key, whereVal: val, field: sep}, nil
	}
	// Unsupported where clause — treat as pass-through
	return node{kind: kindWhere, whereKey: "", whereVal: ""}, nil
}

func isResourceType(s string) bool {
	return len(s) > 0 && s[0] >= 'A' && s[0] <= 'Z'
}

// ─── Evaluator ────────────────────────────────────────────────────────────────

func evalNode(n node, inputs []any) ([]any, error) {
	var results []any
	for _, input := range inputs {
		vals, err := applyNode(n, input)
		if err != nil {
			return nil, err
		}
		results = append(results, vals...)
	}
	return results, nil
}

// applyNode applies a single AST node to a single input value, returning the
// matched values (which may be multiple due to arrays).
func applyNode(n node, input any) ([]any, error) {
	switch n.kind {

	case kindPath:
		vals := traverseField(input, n.field)
		if n.hasIndex {
			if n.index < 0 || n.index >= len(vals) {
				return nil, nil
			}
			return []any{vals[n.index]}, nil
		}
		return vals, nil

	case kindOfType:
		return filterByType(input, n.typeName), nil

	case kindWhere:
		return filterWhere(input, n.whereKey, n.whereVal, n.field), nil

	case kindWhereResolveIs:
		return filterResolveIs(input, n.typeName), nil

	case kindExists:
		// exists() returns a boolean — not useful for value extraction; return input as-is
		return []any{input}, nil

	case kindExtension:
		return traverseExtension(input, n.extURL), nil
	}

	return nil, fmt.Errorf("unknown node kind %d", n.kind)
}

// traverseField descends into the named field, flattening any arrays along
// the way. This implements FHIRPath's implicit iteration semantics.
func traverseField(input any, field string) []any {
	switch v := input.(type) {
	case map[string]any:
		if val, ok := v[field]; ok {
			return flatten(val)
		}
		return traverseChoiceField(v, field)
	case []any:
		var results []any
		for _, item := range v {
			results = append(results, traverseField(item, field)...)
		}
		return results
	}
	return nil
}

// FHIR R4 choice fields replace [x] with the title-cased concrete datatype, such as effectiveDateTime.
// https://hl7.org/fhir/R4/datatypes.html
var fhirChoiceTypeSuffixes = [...]string{
	"Base64Binary", "Boolean", "Canonical", "Code", "Date", "DateTime",
	"Decimal", "Id", "Instant", "Integer", "Markdown", "Oid",
	"PositiveInt", "String", "Time", "UnsignedInt", "Uri", "Url", "Uuid",
	"Address", "Age", "Annotation", "Attachment", "CodeableConcept", "Coding",
	"ContactPoint", "Count", "Distance", "Duration", "HumanName", "Identifier",
	"Money", "Period", "Quantity", "Range", "Ratio", "Reference",
	"SampledData", "Signature", "Timing", "ContactDetail", "Contributor",
	"DataRequirement", "Expression", "ParameterDefinition", "RelatedArtifact",
	"TriggerDefinition", "UsageContext", "Dosage", "Meta",
}

var choiceSuffixOrder = func() map[string]int {
	m := make(map[string]int, len(fhirChoiceTypeSuffixes))
	for i, s := range fhirChoiceTypeSuffixes {
		m[s] = i
	}
	return m
}()

// traverseChoiceField scans the object's keys rather than building a key per suffix,
// unless the object has more keys than there are suffixes.
func traverseChoiceField(resource map[string]any, field string) []any {
	if len(resource) > len(fhirChoiceTypeSuffixes) {
		var results []any
		for _, suffix := range fhirChoiceTypeSuffixes {
			if val, ok := resource[field+suffix]; ok {
				results = append(results, flatten(val)...)
			}
		}
		return results
	}
	type match struct {
		order int
		val   any
	}
	var matches []match
	for k, v := range resource {
		if suffix, ok := strings.CutPrefix(k, field); ok {
			if i, ok := choiceSuffixOrder[suffix]; ok {
				matches = append(matches, match{i, v})
			}
		}
	}
	if len(matches) > 1 {
		slices.SortFunc(matches, func(a, b match) int { return cmp.Compare(a.order, b.order) })
	}
	var results []any
	for _, m := range matches {
		results = append(results, flatten(m.val)...)
	}
	return results
}

// flatten unwraps a top-level array into individual elements.
func flatten(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return []any{v}
}

// filterByType implements ofType(TypeName). For map inputs we only return
// objects whose "resourceType" matches typeName. FHIR polymorphic field
// resolution (e.g. value[x].ofType(Quantity)) is handled at path traversal,
// not here — so map inputs without a matching resourceType are not a match.
func filterByType(input any, typeName string) []any {
	switch v := input.(type) {
	case map[string]any:
		if rt, ok := v["resourceType"].(string); ok && rt == typeName {
			return []any{v}
		}
		return nil
	case []any:
		var results []any
		for _, item := range v {
			results = append(results, filterByType(item, typeName)...)
		}
		return results
	}
	return nil
}

// filterWhere implements where(key='val') filtering. parseWhere returns a
// where node with an empty key when the clause is unsupported; in that case
// we drop all matches rather than passing input through, so unsupported
// predicates do not silently broaden extraction.
func filterWhere(input any, key, val, op string) []any {
	if key == "" {
		return nil
	}
	switch v := input.(type) {
	case map[string]any:
		fieldVal, ok := v[key]
		if !ok {
			return nil
		}
		match := fmt.Sprintf("%v", fieldVal) == val
		if op == "!=" {
			match = !match
		}
		if match {
			return []any{v}
		}
		return nil
	case []any:
		var results []any
		for _, item := range v {
			results = append(results, filterWhere(item, key, val, op)...)
		}
		return results
	}
	return nil
}

// filterResolveIs implements where(resolve() is TypeName) for Reference inputs.
// Since indexing has no DB context to actually resolve the reference, we accept
// a reference whose .reference string is a "TypeName/..." literal (which is how
// references look after the transaction-bundle rewriter normalises urn:uuid
// fullUrls into Type/id form). References lacking a typed prefix (e.g. an
// unresolved "urn:uuid:..." or a bare id) are dropped — correct, because the
// FHIRPath says "is TypeName" and we cannot prove the target type without
// fetching it.
func filterResolveIs(input any, typeName string) []any {
	prefix := typeName + "/"
	switch v := input.(type) {
	case map[string]any:
		if ref, ok := v["reference"].(string); ok && strings.HasPrefix(ref, prefix) {
			return []any{v}
		}
		return nil
	case []any:
		var results []any
		for _, item := range v {
			results = append(results, filterResolveIs(item, typeName)...)
		}
		return results
	}
	return nil
}

// traverseExtension finds extension entries matching a URL.
func traverseExtension(input any, url string) []any {
	extensions := traverseField(input, "extension")
	var results []any
	for _, ext := range extensions {
		m, ok := ext.(map[string]any)
		if !ok {
			continue
		}
		if u, ok := m["url"].(string); ok && u == url {
			results = append(results, m)
		}
	}
	return results
}

// ─── Polymorphic field helper ─────────────────────────────────────────────────

// EvaluatePolymorphic handles expressions like "Observation.value.ofType(Quantity)"
// by looking for the concrete field "valueQuantity" in the resource.
func EvaluatePolymorphic(expr string, resource map[string]any) ([]any, error) {
	// Pre-process: convert "foo.ofType(Bar)" into a direct lookup of "fooBar"
	expr = expandPolymorphic(expr)
	return Evaluate(expr, resource)
}

func expandPolymorphic(expr string) string {
	const marker = ".ofType("
	for {
		idx := strings.Index(expr, marker)
		if idx < 0 {
			break
		}
		end := strings.Index(expr[idx:], ")")
		if end < 0 {
			break
		}
		typeName := expr[idx+len(marker) : idx+end]

		// Find the field before .ofType
		pre := expr[:idx]
		lastDot := strings.LastIndex(pre, ".")
		var field string
		if lastDot < 0 {
			field = pre
			pre = ""
		} else {
			field = pre[lastDot+1:]
			pre = pre[:lastDot]
		}

		// FHIR camelCase: valueQuantity, onsetDateTime — capitalize the type name's first letter.
		var concreteField string
		if len(typeName) > 0 {
			concreteField = field + strings.ToUpper(typeName[:1]) + typeName[1:]
		} else {
			concreteField = field
		}
		if pre == "" {
			expr = concreteField + expr[idx+end+1:]
		} else {
			expr = pre + "." + concreteField + expr[idx+end+1:]
		}
	}
	return expr
}
