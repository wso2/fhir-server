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
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wso2/fhir-server/internal/index"
)

// Fallback evaluates candidate subscriptions whose criteria include predicates
// that cannot be decided in memory (chains, _has, _text, _content, _filter,
// _list, terminology modifiers, or non-materialized composites). Match calls
// Check at most once per event.
type Fallback interface {
	Check(ctx context.Context, subscriptionIDs []string) (matched []string, err error)
}

// FallbackFunc adapts a function to the Fallback interface.
type FallbackFunc func(ctx context.Context, subscriptionIDs []string) (matched []string, err error)

// Check calls f(ctx, subscriptionIDs).
func (f FallbackFunc) Check(ctx context.Context, subscriptionIDs []string) ([]string, error) {
	return f(ctx, subscriptionIDs)
}

type evalResult uint8

const (
	evalFalse evalResult = iota
	evalTrue
	evalFallback
)

// Match evaluates v against t and returns the sorted IDs of all matching
// subscriptions. Predicates that cannot be decided in Go collect their
// surviving candidate IDs and resolve them in a single call to fb.Check.
func (t *Tree) Match(ctx context.Context, v Values, fb Fallback) ([]string, error) {
	if t == nil || t.Root == nil {
		return nil, nil
	}

	matchedSet := map[string]struct{}{}
	fallbackSet := map[string]struct{}{}
	leaf := len(t.Levels)

	var walk func(n *Node, needsFallback bool)
	walk = func(n *Node, needsFallback bool) {
		if n == nil {
			return
		}
		if n.Level == leaf {
			dst := matchedSet
			if needsFallback {
				dst = fallbackSet
			}
			for _, id := range n.Subs {
				dst[id] = struct{}{}
			}
			return
		}

		// Subscriptions that do not constrain this level always follow *.
		if n.Star != nil {
			walk(n.Star, needsFallback)
		}

		level := t.Levels[n.Level]
		if isFallbackLevel(level) {
			for _, c := range n.Eq {
				walk(c, true)
			}
			for _, c := range n.Scan {
				walk(c, true)
			}
			return
		}

		if len(n.Eq) > 0 {
			matchEq(n, level, v, func(c *Node, childFallback bool) {
				walk(c, needsFallback || childFallback)
			})
		}

		for _, c := range n.Scan {
			if c == nil || c.Pred == nil {
				continue
			}
			switch evalPredicate(level, *c.Pred, v) {
			case evalTrue:
				walk(c, needsFallback)
			case evalFallback:
				walk(c, true)
			}
		}
	}

	walk(t.Root, false)

	// Drop any candidate already confirmed by a direct path.
	for id := range matchedSet {
		delete(fallbackSet, id)
	}

	if len(fallbackSet) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if fb == nil {
			return nil, fmt.Errorf("subscription match: fallback required for %d subscription(s) but Fallback is nil", len(fallbackSet))
		}
		candidates := sortedKeys(fallbackSet)
		fbMatched, err := fb.Check(ctx, candidates)
		if err != nil {
			return nil, err
		}
		for _, id := range fbMatched {
			if _, ok := fallbackSet[id]; ok {
				matchedSet[id] = struct{}{}
			}
		}
	}

	if len(matchedSet) == 0 {
		return nil, nil
	}
	return sortedKeys(matchedSet), nil
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func isChainOrHas(key string) bool {
	return key == "_has" || strings.HasPrefix(key, "_has:") || strings.Contains(key, ".")
}

func isFallbackLevel(level Level) bool {
	return isChainOrHas(level.Key) || level.Type == "special"
}

// matchEq looks up matching children in n.Eq for hashable levels (token, uri,
// _id, reference) and invokes visit at most once per child node.
func matchEq(n *Node, level Level, v Values, visit func(c *Node, childFallback bool)) {
	var seen map[*Node]struct{}
	emit := func(c *Node, fb bool) {
		if c == nil {
			return
		}
		if seen == nil {
			seen = map[*Node]struct{}{}
		}
		if _, dup := seen[c]; dup {
			return
		}
		seen[c] = struct{}{}
		visit(c, fb)
	}

	if level.Key == "_id" {
		if v.ID != "" {
			emit(n.Eq["\x1e"+v.ID], false)
		}
		return
	}

	switch level.Type {
	case "token":
		for _, tok := range v.Tokens[level.Key] {
			if !strings.Contains(tok.Code, "|") {
				emit(n.Eq["\x1ec"+tok.Code], false)
			}
			emit(n.Eq["\x1ep"+tok.Code], false)
			if tok.System != "" && !strings.Contains(tok.System, "|") {
				emit(n.Eq["\x1es"+tok.System], false)
				emit(n.Eq["\x1eb"+tok.System+"|"+tok.Code], false)
			}
		}
	case "uri":
		for _, u := range v.URIs[level.Key] {
			emit(n.Eq["\x1e"+u], false)
		}
	case "reference":
		for _, ref := range v.References[level.Key] {
			if ref.TargetType != "" {
				emit(n.Eq["\x1e"+ref.TargetType+"/"+ref.TargetID], false)
			}
			emit(n.Eq["\x1e"+ref.TargetID], false)
		}
	default:
		for _, c := range n.Eq {
			if c == nil || c.Pred == nil {
				continue
			}
			switch evalPredicate(level, *c.Pred, v) {
			case evalTrue:
				emit(c, false)
			case evalFallback:
				emit(c, true)
			}
		}
	}
}

func evalPredicate(level Level, pred Predicate, v Values) evalResult {
	res := evalTrue
	for _, term := range pred.Terms {
		tr := evalTerm(level, term, v)
		if tr == evalFalse {
			return evalFalse
		}
		if tr == evalFallback {
			res = evalFallback
		}
	}
	return res
}

func evalTerm(level Level, term Term, v Values) evalResult {
	if isFallbackLevel(level) {
		return evalFallback
	}

	if level.Key == "_id" {
		// Mirrors store/search.go: applyParam handles _id before applySearchParam
		// and matches r.fhir_id = trimmed value regardless of modifier (e.g. _id:text).
		return evalClauses(term.Clauses, func(val string) bool {
			return strings.TrimSpace(val) == v.ID
		})
	}

	if level.Key == "_lastUpdated" {
		if term.Modifier != "" {
			return evalFallback
		}
		return evalClauses(term.Clauses, func(val string) bool {
			return matchLastUpdated(v.LastUpdated, val)
		})
	}

	if term.Modifier == "missing" {
		hasVal, ok := hasValuesForMissing(level, v)
		if !ok {
			return evalFallback
		}
		return evalClauses(term.Clauses, func(val string) bool {
			if strings.TrimSpace(val) == "true" {
				return !hasVal
			}
			return hasVal
		})
	}

	switch level.Type {
	case "string":
		switch term.Modifier {
		case "", "exact", "contains":
			rows := v.Strings[level.Key]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchStringValue(rows, term.Modifier, val)
			})
		default:
			return evalFallback
		}

	case "token":
		switch term.Modifier {
		case "":
			rows := v.Tokens[level.Key]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchTokenValue(rows, val)
			})
		case "not":
			// Search negates each comma-OR clause as NOT (EXISTS(v1) OR EXISTS(v2)).
			rows := v.Tokens[level.Key]
			for _, clause := range term.Clauses {
				if clauseMatchesAny(clause, func(val string) bool {
					return matchTokenValue(rows, val)
				}) {
					return evalFalse
				}
			}
			return evalTrue
		case "text":
			rows := v.Tokens[level.Key]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchTokenTextValue(rows, val)
			})
		case "of-type":
			rows := v.Tokens[level.Key+index.OfTypeSuffix]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchTokenOfTypeValue(rows, val)
			})
		default:
			return evalFallback
		}

	case "date", "dateTime", "instant", "Period":
		if term.Modifier != "" {
			return evalFallback
		}
		rows := v.Dates[level.Key]
		return evalClauses(term.Clauses, func(val string) bool {
			return matchDateValue(rows, val)
		})

	case "number":
		if term.Modifier != "" {
			return evalFallback
		}
		rows := v.Numbers[level.Key]
		return evalClauses(term.Clauses, func(val string) bool {
			return matchNumberValue(rows, val)
		})

	case "quantity":
		if term.Modifier != "" {
			return evalFallback
		}
		rows := v.Quantities[level.Key]
		return evalClauses(term.Clauses, func(val string) bool {
			return matchQuantityValue(rows, val)
		})

	case "uri":
		switch term.Modifier {
		case "", "below", "above":
			rows := v.URIs[level.Key]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchURIValue(rows, term.Modifier, val)
			})
		default:
			return evalFallback
		}

	case "reference":
		switch term.Modifier {
		case "above", "below":
			return evalFallback
		case "identifier":
			rows := v.References[level.Key]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchReferenceIdentifierValue(rows, val)
			})
		default:
			rows := v.References[level.Key]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchReferenceValue(rows, term.Modifier, val)
			})
		}

	case "composite":
		if term.Modifier != "" {
			return evalFallback
		}
		def, ok := v.CompositeDefs[level.Key]
		if !ok {
			if tokenFirst, ok2 := v.TokenQuantityComposites[level.Key]; ok2 {
				def = index.CompositeParam{TokenQuantity: true, TokenFirst: tokenFirst}
				ok = true
			}
		}
		if !ok {
			return evalFallback
		}
		if def.TokenQuantity {
			rows := v.Composites[level.Key]
			return evalClauses(term.Clauses, func(val string) bool {
				return matchCompositeTokenQuantityValue(rows, def.TokenFirst, val)
			})
		}
		if !isGoCompositeComponent(def.Comp1Type) || !isGoCompositeComponent(def.Comp2Type) {
			return evalFallback
		}
		return evalClauses(term.Clauses, func(val string) bool {
			return matchCompositePairValue(def, val, v)
		})

	default:
		return evalFallback
	}
}

func evalClauses(clauses [][]string, matchVal func(string) bool) evalResult {
	for _, clause := range clauses {
		if !clauseMatchesAny(clause, matchVal) {
			return evalFalse
		}
	}
	return evalTrue
}

func clauseMatchesAny(clause []string, matchVal func(string) bool) bool {
	for _, v := range clause {
		if matchVal(v) {
			return true
		}
	}
	return false
}

func hasValuesForMissing(level Level, v Values) (has bool, ok bool) {
	switch level.Type {
	case "string":
		return len(v.Strings[level.Key]) > 0, true
	case "token":
		return len(v.Tokens[level.Key]) > 0, true
	case "date", "dateTime", "instant", "Period":
		return len(v.Dates[level.Key]) > 0, true
	case "number":
		return len(v.Numbers[level.Key]) > 0, true
	case "quantity":
		return len(v.Quantities[level.Key]) > 0, true
	case "uri":
		return len(v.URIs[level.Key]) > 0, true
	case "reference":
		return len(v.References[level.Key]) > 0, true
	default:
		return false, false
	}
}

// ─── Per-type matchers (mirror internal/store/search.go) ──────────────────────

func matchStringValue(rows []StringValue, modifier, rawVal string) bool {
	return matchStringValueRaw(rows, modifier, strings.TrimSpace(rawVal))
}

func matchStringValueRaw(rows []StringValue, modifier, val string) bool {
	switch modifier {
	case "exact":
		for _, r := range rows {
			if r.Exact == val {
				return true
			}
		}
	case "contains":
		needle := strings.ToLower(val)
		for _, r := range rows {
			lower := r.Lower
			if lower == "" && r.Exact != "" {
				lower = strings.ToLower(r.Exact)
			}
			if strings.Contains(lower, needle) {
				return true
			}
		}
	default:
		prefix := strings.ToLower(val)
		for _, r := range rows {
			lower := r.Lower
			if lower == "" && r.Exact != "" {
				lower = strings.ToLower(r.Exact)
			}
			if strings.HasPrefix(lower, prefix) {
				return true
			}
		}
	}
	return false
}

func matchTokenValue(rows []TokenValue, rawVal string) bool {
	return matchTokenValueRaw(rows, strings.TrimSpace(rawVal))
}

func matchTokenValueRaw(rows []TokenValue, val string) bool {
	if parts := strings.SplitN(val, "|", 2); len(parts) == 2 {
		sys, code := parts[0], parts[1]
		switch {
		case sys == "":
			for _, r := range rows {
				if r.Code == code {
					return true
				}
			}
		case code == "":
			for _, r := range rows {
				if r.System == sys {
					return true
				}
			}
		default:
			for _, r := range rows {
				if r.System == sys && r.Code == code {
					return true
				}
			}
		}
		return false
	}
	for _, r := range rows {
		if r.Code == val {
			return true
		}
	}
	return false
}

func matchTokenTextValue(rows []TokenValue, rawVal string) bool {
	needle := strings.ToLower(strings.TrimSpace(rawVal))
	for _, r := range rows {
		if strings.Contains(strings.ToLower(r.Display), needle) {
			return true
		}
	}
	return false
}

func matchTokenOfTypeValue(rows []TokenValue, rawVal string) bool {
	val := strings.TrimSpace(rawVal)
	parts := strings.SplitN(val, "|", 3)
	var typeSys, typeCode, idValue string
	switch len(parts) {
	case 3:
		typeSys, typeCode, idValue = parts[0], parts[1], parts[2]
	case 2:
		typeCode, idValue = parts[0], parts[1]
	default:
		idValue = val
	}
	for _, r := range rows {
		if typeSys != "" && r.System != typeSys {
			continue
		}
		if typeCode != "" && r.Code != typeCode {
			continue
		}
		if idValue != "" && r.Display != idValue {
			continue
		}
		return true
	}
	return false
}

func matchLastUpdated(lastUpdated time.Time, rawVal string) bool {
	prefix, dateStr := extractComparatorPrefix(rawVal)
	low, high, err := expandDateStringForSearch(dateStr)
	if err != nil {
		return false
	}
	t := truncMicro(lastUpdated)
	lowT := truncMicro(low)
	highX := truncMicro(searchBandEnd(high, dateStr))
	switch prefix {
	case "gt":
		return !t.Before(highX)
	case "lt":
		return t.Before(lowT)
	case "ge":
		return !t.Before(lowT)
	case "le":
		return t.Before(highX)
	default:
		return !t.Before(lowT) && t.Before(highX)
	}
}

func matchDateValue(rows []DateValue, rawVal string) bool {
	val := strings.TrimSpace(rawVal)
	prefix, dateStr := extractComparatorPrefix(val)
	low, high, err := expandDateStringForSearch(dateStr)
	if err != nil {
		return false
	}
	lowT := truncMicro(low)
	highX := truncMicro(searchBandEnd(high, dateStr))

	for _, r := range rows {
		switch prefix {
		case "ge":
			if !r.High.Before(lowT) {
				return true
			}
		case "gt":
			if !r.High.Before(highX) {
				return true
			}
		case "eb":
			if r.High.Before(lowT) {
				return true
			}
		case "le":
			if r.Low.Before(highX) {
				return true
			}
		case "lt":
			if r.Low.Before(lowT) {
				return true
			}
		case "sa":
			if !r.Low.Before(highX) {
				return true
			}
		case "ne":
			if r.Low.Before(lowT) || !r.High.Before(highX) {
				return true
			}
		case "ap":
			if r.Low.Before(highX) && !r.High.Before(lowT) {
				return true
			}
		default: // eq
			if !r.Low.Before(lowT) && r.High.Before(highX) {
				return true
			}
		}
	}
	return false
}

func matchNumberValue(rows []NumberValue, rawVal string) bool {
	return matchNumberValueRaw(rows, strings.TrimSpace(rawVal))
}

func matchNumberValueRaw(rows []NumberValue, val string) bool {
	prefix, numStr := extractComparatorPrefix(val)
	low, high, ok := parseNumericBand(numStr)
	if !ok {
		return false
	}
	for _, r := range rows {
		if matchNumericRange(prefix, r.Low, r.High, low, high) {
			return true
		}
	}
	return false
}

func matchQuantityValue(rows []QuantityValue, rawVal string) bool {
	return matchQuantityValueRaw(rows, strings.TrimSpace(rawVal))
}

func matchQuantityValueRaw(rows []QuantityValue, val string) bool {
	numPart := val
	var system, code string
	if parts := strings.SplitN(val, "|", 3); len(parts) > 1 {
		numPart = parts[0]
		system = parts[1]
		if len(parts) == 3 {
			code = parts[2]
		}
	}
	prefix, numStr := extractComparatorPrefix(numPart)
	low, high, ok := parseNumericBand(numStr)
	if !ok {
		return false
	}
	for _, r := range rows {
		if system != "" && r.System != system {
			continue
		}
		if code != "" && r.Code != code {
			continue
		}
		if matchNumericRange(prefix, r.Low, r.High, low, high) {
			return true
		}
	}
	return false
}

func matchURIValue(rows []string, modifier, rawVal string) bool {
	return matchURIValueRaw(rows, modifier, strings.TrimSpace(rawVal))
}

func matchURIValueRaw(rows []string, modifier, val string) bool {
	switch modifier {
	case "below":
		for _, r := range rows {
			if strings.HasPrefix(r, val) {
				return true
			}
		}
	case "above":
		for _, r := range rows {
			if strings.HasPrefix(val, r) {
				return true
			}
		}
	default:
		for _, r := range rows {
			if r == val {
				return true
			}
		}
	}
	return false
}

func matchReferenceIdentifierValue(rows []ReferenceValue, rawVal string) bool {
	value := strings.TrimSpace(rawVal)
	system, val := "", value
	if i := strings.Index(value, "|"); i >= 0 {
		system, val = value[:i], value[i+1:]
	}
	for _, r := range rows {
		if system != "" {
			if r.IdentifierSystem == system && r.IdentifierValue == val {
				return true
			}
		} else {
			if r.IdentifierValue == val {
				return true
			}
		}
	}
	return false
}

func matchReferenceValue(rows []ReferenceValue, modifier, rawVal string) bool {
	typ, id := parseSearchReference(rawVal)
	if typ == "" && modifier != "" {
		typ = modifier
	}
	for _, r := range rows {
		if typ != "" {
			if r.TargetType == typ && r.TargetID == id {
				return true
			}
		} else {
			if r.TargetID == id {
				return true
			}
		}
	}
	return false
}

func isGoCompositeComponent(paramType string) bool {
	switch paramType {
	case "string", "token", "date", "dateTime", "instant", "Period", "number", "quantity", "uri", "reference":
		return true
	default:
		return false
	}
}

func matchCompositePairValue(def index.CompositeParam, rawVal string, v Values) bool {
	val := strings.TrimSpace(rawVal)
	dollarIdx := strings.IndexByte(val, '$')
	if dollarIdx < 0 {
		return false
	}
	val1, val2 := val[:dollarIdx], val[dollarIdx+1:]
	return matchCompositeComponent(def.Comp1Name, def.Comp1Type, val1, v) &&
		matchCompositeComponent(def.Comp2Name, def.Comp2Type, val2, v)
}

func matchCompositeComponent(paramName, paramType, val string, v Values) bool {
	switch paramType {
	case "string":
		return matchStringValueRaw(v.Strings[paramName], "", val)
	case "token":
		return matchTokenValueRaw(v.Tokens[paramName], val)
	case "date", "dateTime", "instant", "Period":
		return matchDateValue(v.Dates[paramName], val)
	case "number":
		return matchNumberValueRaw(v.Numbers[paramName], val)
	case "quantity":
		return matchQuantityValueRaw(v.Quantities[paramName], val)
	case "uri":
		return matchURIValueRaw(v.URIs[paramName], "", val)
	case "reference":
		return matchReferenceValue(v.References[paramName], "", val)
	default:
		return false
	}
}

func matchCompositeTokenQuantityValue(rows []CompositeTokenQuantityValue, tokenFirst bool, rawVal string) bool {
	val := strings.TrimSpace(rawVal)
	dollarIdx := strings.IndexByte(val, '$')
	if dollarIdx < 0 {
		return false
	}
	tokVal, qtyVal := val[:dollarIdx], val[dollarIdx+1:]
	if !tokenFirst {
		tokVal, qtyVal = qtyVal, tokVal
	}

	numPart := qtyVal
	var qsys, qcode string
	if parts := strings.SplitN(qtyVal, "|", 3); len(parts) > 1 {
		numPart = parts[0]
		qsys = parts[1]
		if len(parts) == 3 {
			qcode = parts[2]
		}
	}
	prefix, numStr := extractComparatorPrefix(numPart)
	low, high, ok := parseNumericBand(numStr)
	if !ok {
		return false
	}

	var hasPipe bool
	var tsys, tcode string
	if parts := strings.SplitN(tokVal, "|", 2); len(parts) == 2 {
		hasPipe = true
		tsys, tcode = parts[0], parts[1]
	}

	for _, r := range rows {
		if hasPipe {
			switch {
			case tsys != "" && tcode != "":
				if r.System != tsys || r.Code != tcode {
					continue
				}
			case tsys != "":
				if r.System != tsys {
					continue
				}
			default:
				if r.Code != tcode {
					continue
				}
			}
		} else if r.Code != tokVal {
			continue
		}
		if qsys != "" && r.QtySystem != qsys {
			continue
		}
		if qcode != "" && r.QtyCode != qcode {
			continue
		}
		if matchNumericRange(prefix, r.Low, r.High, low, high) {
			return true
		}
	}
	return false
}

// ─── Shared parsing & range helpers (mirror internal/store/search.go) ─────────

func parseNumericBand(numStr string) (low, high float64, ok bool) {
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, 0, false
	}
	eps := math.Abs(f) * 1e-7
	if eps == 0 {
		eps = 1e-7
	}
	return quantizeBand(f - eps), quantizeBand(f + eps), true
}

func matchNumericRange(prefix string, rLow, rHigh, sLow, sHigh float64) bool {
	switch prefix {
	case "ge":
		return rHigh >= sLow
	case "gt":
		return rHigh > sHigh
	case "eb":
		return rHigh < sLow
	case "le":
		return rLow <= sHigh
	case "lt":
		return rLow < sLow
	case "sa":
		return rLow > sHigh
	case "ne":
		return !(rLow <= sHigh && rHigh >= sLow)
	default: // eq, ap
		return rLow <= sHigh && rHigh >= sLow
	}
}

func extractComparatorPrefix(s string) (prefix, rest string) {
	for _, p := range []string{"eq", "ne", "gt", "lt", "ge", "le", "sa", "eb", "ap"} {
		if strings.HasPrefix(s, p) && len(s) > 2 {
			return p, s[2:]
		}
	}
	return "eq", s
}

func searchBandEnd(high time.Time, value string) time.Time {
	if high.Nanosecond() == 0 && !strings.Contains(value, ".") {
		return high.Add(time.Second)
	}
	return high.Add(time.Microsecond)
}

func expandDateStringForSearch(s string) (low, high time.Time, err error) {
	s = strings.TrimSpace(s)
	switch len(s) {
	case 4:
		t, e := time.ParseInLocation("2006", s, time.UTC)
		if e != nil {
			return time.Time{}, time.Time{}, e
		}
		low = t
		high = time.Date(t.Year(), 12, 31, 23, 59, 59, 0, time.UTC)
	case 7:
		t, e := time.ParseInLocation("2006-01", s, time.UTC)
		if e != nil {
			return time.Time{}, time.Time{}, e
		}
		low = t
		high = t.AddDate(0, 1, 0).Add(-time.Second)
	case 10:
		t, e := time.ParseInLocation("2006-01-02", s, time.UTC)
		if e != nil {
			return time.Time{}, time.Time{}, e
		}
		low = t
		high = t.Add(24*time.Hour - time.Second)
	default:
		t, e := time.Parse(time.RFC3339, s)
		if e != nil {
			t, e = time.Parse("2006-01-02T15:04:05", s)
		}
		if e != nil {
			for _, layout := range []string{"2006-01-02T15:04Z07:00", "2006-01-02T15:04"} {
				if t, e = time.Parse(layout, s); e == nil {
					low, high = t, t.Add(time.Minute-time.Second)
					return
				}
			}
			return time.Time{}, time.Time{}, e
		}
		low, high = t, t
	}
	return
}

func parseSearchReference(value string) (resourceType, id string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", ""
	}
	if i := strings.Index(value, "/_history/"); i >= 0 {
		value = value[:i]
	}
	if idx := strings.LastIndex(value, "/"); idx >= 0 {
		pre := value[:idx]
		if slashIdx := strings.LastIndex(pre, "/"); slashIdx >= 0 {
			resourceType = pre[slashIdx+1:]
		} else {
			resourceType = pre
		}
		return resourceType, value[idx+1:]
	}
	return "", value
}
