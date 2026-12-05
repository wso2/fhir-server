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

// EqKey returns the canonical Node.Eq map key for a hashable predicate on the
// given parameter. Token predicates (other than _id) use distinct prefixes per
// syntactic form (bare code, |code, system|, system|code) so a code containing
// '|' cannot collide with a system|code predicate.
func (p Predicate) EqKey(paramName, paramType string) string {
	if p.Hashable && paramName != "_id" && paramType == "token" &&
		len(p.Terms) == 1 && len(p.Terms[0].Clauses) == 1 && len(p.Terms[0].Clauses[0]) == 1 {
		return tokenEqKey(p.Terms[0].Clauses[0][0])
	}
	return p.Key()
}

func tokenEqKey(val string) string {
	if parts := strings.SplitN(val, "|", 2); len(parts) == 2 {
		sys, code := parts[0], parts[1]
		switch {
		case sys == "":
			return "\x1ep" + code
		case code == "":
			return "\x1es" + sys
		default:
			return "\x1eb" + sys + "|" + code
		}
	}
	return "\x1ec" + val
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
			if mod == "missing" && v != "true" && v != "false" {
				return Criteria{}, &CriteriaError{Msg: fmt.Sprintf("criteria parameter %q must be true or false", rawKey)}
			}
			var ors []string
			if ptype == "special" || key == "_lastUpdated" {
				if strings.TrimSpace(v) == "" {
					return Criteria{}, &CriteriaError{Msg: fmt.Sprintf("criteria parameter %q has an empty value", rawKey)}
				}
				ors = []string{v}
			} else {
				// Split on every comma (including "\,") to match store/search.go's combinedExists.
				rawOrs := strings.Split(v, ",")
				ors = make([]string, len(rawOrs))
				normRef := ptype == "reference" && !isChainOrHas(key) &&
					mod != "identifier" && mod != "missing" && mod != "above" && mod != "below"
				for i, o := range rawOrs {
					o = strings.TrimSpace(o)
					if o == "" {
						return Criteria{}, &CriteriaError{Msg: fmt.Sprintf("criteria parameter %q has an empty value", rawKey)}
					}
					if normRef {
						o = normalizeReferenceValue(o)
					}
					ors[i] = o
				}
			}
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

// parseQuery decodes a criteria query with Go's url.ParseQuery so
// Subscription.criteria matches the HTTP search endpoint ('+' -> space,
// %2B -> '+', invalid escapes and bare ';' rejected).
func parseQuery(query string) (map[string][]string, error) {
	values, err := url.ParseQuery(query)
	if err != nil {
		return nil, &CriteriaError{Msg: fmt.Sprintf("criteria query is invalid: %v", err)}
	}
	return values, nil
}

// classify returns the level key, param type and modifier for one query key.
// Chains and _has walk to other resources, so the whole raw key is the level:
// subject:Patient.name and subject.name are different tests.
func classify(rt, rawKey, param, modifier string, reg *searchparam.Registry) (key, ptype, mod string, err error) {
	if param == "_has" {
		if err := checkHas(rt, modifier, reg); err != nil {
			return "", "", "", err
		}
		return rawKey, "reference", "", nil
	}
	if strings.Contains(param, ".") || strings.Contains(modifier, ".") {
		if err := checkChain(rt, param, modifier, reg); err != nil {
			return "", "", "", err
		}
		return rawKey, "reference", "", nil
	}
	ptype, err = checkParam(rt, param, modifier, reg)
	if err != nil {
		return "", "", "", err
	}
	return param, ptype, modifier, nil
}

// checkParam returns the type of a plain (non-chained) parameter and checks
// its modifier is one FHIR R4 defines for that type.
func checkParam(rt, param, modifier string, reg *searchparam.Registry) (string, error) {
	ptype, ok := builtinParamType[param]
	var targets []string
	if !ok && reg != nil {
		if def, found := reg.Lookup(rt, param); found {
			ptype, targets, ok = def.ParamType, def.Targets, true
		}
	}
	if !ok {
		return "", &CriteriaError{Msg: fmt.Sprintf("unknown search parameter %q for %s", param, rt)}
	}
	if modifier != "" && !validModifier(ptype, modifier, targets, reg) {
		return "", &CriteriaError{Msg: fmt.Sprintf("modifier :%s is not valid for %s parameter %q", modifier, ptype, param)}
	}
	return ptype, nil
}

// validModifier follows the modifiers R4 search.html defines per type. A
// reference also takes a resource type name as its modifier, which must be one
// of the param's targets when the registry lists them.
func validModifier(ptype, modifier string, targets []string, reg *searchparam.Registry) bool {
	if modifier == "missing" {
		return true
	}
	switch ptype {
	case "string":
		return modifier == "exact" || modifier == "contains"
	case "token":
		switch modifier {
		case "text", "not", "above", "below", "in", "not-in", "of-type":
			return true
		}
	case "reference":
		switch modifier {
		case "identifier", "above", "below":
			return true
		}
		return reg == nil || (knownType(reg, modifier) && (len(targets) == 0 || contains(targets, modifier)))
	case "uri":
		return modifier == "above" || modifier == "below"
	}
	return false
}

// checkChain checks a chained parameter (subject.name, subject:Patient.name,
// and longer chains): every hop must be a reference parameter whose targets
// include the next type, and the last hop must be a known parameter.
func checkChain(rt, param, modifier string, reg *searchparam.Registry) error {
	if reg == nil {
		return nil
	}
	var ref, target, rest string
	if i := strings.IndexByte(param, '.'); i >= 0 {
		ref, rest = param[:i], param[i+1:]
		if modifier != "" {
			rest += ":" + modifier
		}
	} else {
		i := strings.IndexByte(modifier, '.')
		ref, target, rest = param, modifier[:i], modifier[i+1:]
	}
	def, ok := reg.Lookup(rt, ref)
	if !ok || def.ParamType != "reference" {
		return &CriteriaError{Msg: fmt.Sprintf("chained parameter %q is not a reference parameter of %s", ref, rt)}
	}
	if target == "" {
		// Same inference as search (buildChainedCondition): the ref name as a
		// type (patient -> Patient), else the param's only target.
		if guess := strings.ToUpper(ref[:1]) + ref[1:]; knownType(reg, guess) {
			target = guess
		} else if len(def.Targets) == 1 {
			target = def.Targets[0]
		}
	}
	if target == "" {
		return &CriteriaError{Msg: fmt.Sprintf("chained parameter %q of %s needs a target type", ref, rt)}
	}
	if !knownType(reg, target) || (len(def.Targets) > 0 && !contains(def.Targets, target)) {
		return &CriteriaError{Msg: fmt.Sprintf("%s.%s cannot refer to %s", rt, ref, target)}
	}
	next, nextMod, _ := strings.Cut(rest, ":")
	if strings.Contains(next, ".") || strings.Contains(nextMod, ".") {
		return checkChain(target, next, nextMod, reg)
	}
	_, err := checkParam(target, next, nextMod, reg)
	return err
}

// checkHas checks _has:Source:refParam:valueParam (valueParam may itself be a
// _has): Source must have a reference parameter that can point at rt, and
// valueParam must be a known parameter of Source.
func checkHas(rt, modifier string, reg *searchparam.Registry) error {
	parts := strings.SplitN(modifier, ":", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return &CriteriaError{Msg: "_has must be _has:Type:reference:parameter"}
	}
	if reg == nil {
		return nil
	}
	source, ref, rest := parts[0], parts[1], parts[2]
	if !knownType(reg, source) {
		return &CriteriaError{Msg: fmt.Sprintf("_has type %q is not supported", source)}
	}
	def, ok := reg.Lookup(source, ref)
	if !ok || def.ParamType != "reference" || (len(def.Targets) > 0 && !contains(def.Targets, rt)) {
		return &CriteriaError{Msg: fmt.Sprintf("%s.%s is not a reference to %s", source, ref, rt)}
	}
	next, nextMod, _ := strings.Cut(rest, ":")
	if next == "_has" {
		return &CriteriaError{Msg: "_has does not support nested reverse chains"}
	}
	if nextMod != "" {
		return &CriteriaError{Msg: "_has does not support modifiers on the terminal parameter"}
	}
	_, err := checkParam(source, next, "", reg)
	return err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// KnownType reports whether the registry has search parameters for rt.
func KnownType(reg *searchparam.Registry, rt string) bool {
	return rt != "" && reg != nil && knownType(reg, rt)
}

func knownType(reg *searchparam.Registry, rt string) bool {
	for _, t := range reg.ResourceTypes() {
		if t == rt {
			return true
		}
	}
	return false
}

func normalizeReferenceValue(v string) string {
	typ, id := parseSearchReference(v)
	if typ != "" {
		return typ + "/" + id
	}
	return id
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
