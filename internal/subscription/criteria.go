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
// It has one term per modifier the criteria uses on that parameter
// (code=a&code:not=b gives two); all terms must hold.
type Predicate struct {
	Terms []Term
	// Hashable marks a single exact value on a token, reference or uri param with
	// no modifier: matching can find it with one map lookup instead of a scan.
	Hashable bool
}

// Term is one modifier's test. Repeated occurrences of the parameter are AND-ed
// clauses; the comma-separated values inside one clause are OR-ed. Values keep
// their comparator prefix (ge2020-01-01) so every search operation survives
// parsing unchanged.
type Term struct {
	Modifier string
	Clauses  [][]string
}

// Key is the canonical identity of the predicate. Two subscriptions that test a
// level the same way share the node under this key.
func (p Predicate) Key() string {
	terms := make([]string, len(p.Terms))
	for i, t := range p.Terms {
		parts := make([]string, len(t.Clauses))
		for j, c := range t.Clauses {
			parts[j] = strings.Join(c, "\x1f")
		}
		terms[i] = t.Modifier + "\x1e" + strings.Join(parts, "\x1d")
	}
	return strings.Join(terms, "\x1c")
}

// Criteria is a parsed Subscription.criteria: the resource type it watches and
// one predicate per level key.
type Criteria struct {
	ResourceType string
	Preds        map[string]Predicate
	Types        map[string]string   // level key -> search param type
	Query        map[string][]string // decoded query, for validation against search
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
	values, err := parseQuery(query)
	if err != nil {
		return Criteria{}, err
	}

	c := Criteria{ResourceType: rt, Preds: map[string]Predicate{}, Types: map[string]string{}, Query: values}
	clauses := map[string]map[string][][]string{} // level key -> modifier -> clauses
	for rawKey, vals := range values {
		param, modifier, _ := strings.Cut(rawKey, ":")
		if ignoredParams[param] {
			continue
		}
		key, ptype, mod, err := classify(rt, rawKey, param, modifier, reg)
		if err != nil {
			return Criteria{}, err
		}
		c.Types[key] = ptype
		if clauses[key] == nil {
			clauses[key] = map[string][][]string{}
		}
		for _, v := range vals {
			ors := splitOr(v)
			sort.Strings(ors)
			clauses[key][mod] = append(clauses[key][mod], ors)
		}
	}
	for key, byMod := range clauses {
		var p Predicate
		for mod, cl := range byMod {
			sort.Slice(cl, func(i, j int) bool { return strings.Join(cl[i], ",") < strings.Join(cl[j], ",") })
			p.Terms = append(p.Terms, Term{Modifier: mod, Clauses: cl})
		}
		sort.Slice(p.Terms, func(i, j int) bool { return p.Terms[i].Modifier < p.Terms[j].Modifier })
		t := p.Terms[0]
		p.Hashable = len(p.Terms) == 1 && t.Modifier == "" && len(t.Clauses) == 1 && len(t.Clauses[0]) == 1 && hashableType(c.Types[key])
		c.Preds[key] = p
	}
	return c, nil
}

// parseQuery splits a criteria query on '&' and percent-decodes keys and
// values. Unlike url.ParseQuery it keeps '+' literal, so timezone offsets such as
// date=ge2020-01-01T00:00:00+10:00 work as written, and it allows ';' in values.
func parseQuery(query string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, part := range strings.Split(query, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		key, err := url.PathUnescape(k)
		if err != nil {
			return nil, &CriteriaError{Msg: fmt.Sprintf("criteria query is invalid: %v", err)}
		}
		val, err := url.PathUnescape(v)
		if err != nil {
			return nil, &CriteriaError{Msg: fmt.Sprintf("criteria query is invalid: %v", err)}
		}
		out[key] = append(out[key], val)
	}
	return out, nil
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
