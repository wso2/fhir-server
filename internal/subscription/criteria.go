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

package subscription

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/wso2/fhir-server/internal/searchparam"
)

// Predicate is the test a subscription places on one level (search parameter).
// Repeated occurrences of the parameter are AND-ed clauses; the comma-separated
// values inside one clause are OR-ed. Values keep their comparator prefix
// (ge2020-01-01) so every search operation survives parsing unchanged.
type Predicate struct {
	Modifier string
	Clauses  [][]string
	// Hashable marks a single exact value on a token, reference or uri param with
	// no modifier: matching can find it with one map lookup instead of a scan.
	Hashable bool
}

// Key is the canonical identity of the predicate. Two subscriptions that test a
// level the same way share the node under this key.
func (p Predicate) Key() string {
	parts := make([]string, len(p.Clauses))
	for i, c := range p.Clauses {
		parts[i] = strings.Join(c, "\x1f")
	}
	return p.Modifier + "\x1e" + strings.Join(parts, "\x1d")
}

// Criteria is a parsed Subscription.criteria: the resource type it watches and
// one predicate per level key.
type Criteria struct {
	ResourceType string
	Preds        map[string]Predicate
	Types        map[string]string // level key -> search param type
}

// CriteriaError reports criteria the server cannot accept.
type CriteriaError struct{ Msg string }

func (e *CriteriaError) Error() string { return e.Msg }

// ignoredParams shape the response of a search, not which resources match.
var ignoredParams = map[string]bool{
	"_format": true, "_pretty": true, "_count": true, "_page": true, "_include": true,
	"_revinclude": true, "_summary": true, "_elements": true, "_total": true, "_sort": true,
}

// builtinParamType covers the parameters that apply to every resource but are
// not rows in the search parameter registry.
var builtinParamType = map[string]string{
	"_id":          "token",
	"_tag":         "token",
	"_security":    "token",
	"_language":    "token",
	"_profile":     "uri",
	"_source":      "uri",
	"_lastUpdated": "date",
	"_text":        "special",
	"_content":     "special",
	"_filter":      "special",
	"_list":        "special",
}

// ParseCriteria parses a Subscription.criteria string such as
// "Observation?code=http://loinc.org|1975-2&status=final".
func ParseCriteria(criteria string, reg *searchparam.Registry) (Criteria, error) {
	rt, query, _ := strings.Cut(strings.TrimSpace(criteria), "?")
	if rt == "" {
		return Criteria{}, &CriteriaError{Msg: "criteria must start with a resource type"}
	}
	if reg != nil && !knownType(reg, rt) {
		return Criteria{}, &CriteriaError{Msg: fmt.Sprintf("criteria resource type %q is not supported", rt)}
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return Criteria{}, &CriteriaError{Msg: fmt.Sprintf("criteria query is invalid: %v", err)}
	}

	c := Criteria{ResourceType: rt, Preds: map[string]Predicate{}, Types: map[string]string{}}
	clauses := map[string][][]string{}
	modifiers := map[string]string{}
	for rawKey, vals := range values {
		param, modifier, _ := strings.Cut(rawKey, ":")
		if ignoredParams[param] {
			continue
		}
		key, ptype, mod, err := classify(rt, rawKey, param, modifier, reg)
		if err != nil {
			return Criteria{}, err
		}
		if prev, ok := modifiers[key]; ok && prev != mod {
			return Criteria{}, &CriteriaError{Msg: fmt.Sprintf("criteria uses %q with different modifiers", param)}
		}
		modifiers[key] = mod
		c.Types[key] = ptype
		for _, v := range vals {
			ors := splitOr(v)
			sort.Strings(ors)
			clauses[key] = append(clauses[key], ors)
		}
	}
	for key, cl := range clauses {
		sort.Slice(cl, func(i, j int) bool { return strings.Join(cl[i], ",") < strings.Join(cl[j], ",") })
		p := Predicate{Modifier: modifiers[key], Clauses: cl}
		p.Hashable = p.Modifier == "" && len(cl) == 1 && len(cl[0]) == 1 && hashableType(c.Types[key])
		c.Preds[key] = p
	}
	return c, nil
}

// classify returns the level key, param type and modifier for one query key.
// Chains and _has walk to other resources, so the whole raw key is the level:
// subject:Patient.name and subject.name are different tests.
func classify(rt, rawKey, param, modifier string, reg *searchparam.Registry) (key, ptype, mod string, err error) {
	if param == "_has" || strings.Contains(param, ".") || strings.Contains(modifier, ".") {
		return rawKey, "reference", "", nil
	}
	if t, ok := builtinParamType[param]; ok {
		return param, t, modifier, nil
	}
	if reg != nil {
		if def, ok := reg.Lookup(rt, param); ok {
			return param, def.ParamType, modifier, nil
		}
	}
	return "", "", "", &CriteriaError{Msg: fmt.Sprintf("unknown search parameter %q for %s", param, rt)}
}

func knownType(reg *searchparam.Registry, rt string) bool {
	for _, t := range reg.ResourceTypes() {
		if t == rt {
			return true
		}
	}
	return false
}

// splitOr splits a search value on unescaped commas (FHIR escapes a literal
// comma as "\,").
func splitOr(v string) []string {
	var out []string
	var cur strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '\\' && i+1 < len(v) {
			cur.WriteByte(v[i])
			cur.WriteByte(v[i+1])
			i++
			continue
		}
		if v[i] == ',' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(v[i])
	}
	return append(out, cur.String())
}

func hashableType(t string) bool {
	return t == "token" || t == "reference" || t == "uri"
}

// typeRank orders levels by how cheaply a match can test them: hashable types
// first, ranged types next, free text after, anything else last.
func typeRank(t string) int {
	switch t {
	case "token":
		return 0
	case "reference":
		return 1
	case "uri":
		return 2
	case "date", "number", "quantity":
		return 3
	case "string":
		return 4
	default:
		return 5
	}
}
