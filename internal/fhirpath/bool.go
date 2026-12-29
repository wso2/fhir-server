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

package fhirpath

// EvaluateBool evaluates a FHIRPath boolean-result expression against a
// resource and returns (result, error). It handles the constraint sublanguage
// commonly used in StructureDefinition.constraint[].expression:
//
//   - Binary operators: implies, and, or, xor
//   - Comparisons: =, !=, <, >, <=, >= (using string representation)
//   - Path navigation with .exists(), .empty(), .count() comparisons
//   - Unary: not() as a function on a path-result
//   - .matches(regex) — substring match (full regex requires regexp package)
//   - .startsWith(str)
//
// The strategy: recursively split on the lowest-precedence binary operator,
// evaluate each side, combine. Leaf expressions are evaluated via Evaluate()
// and their truthiness is: non-empty result = true, empty = false.
//
// Precedence (lowest to highest): implies < xor < or < and < comparison < path
import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// EvaluateBool evaluates expr as a boolean FHIRPath expression against resource.
func EvaluateBool(expr string, resource map[string]any) (bool, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true, nil
	}
	// Choice-type paths such as value.ofType(Quantity) are resolved by the
	// evaluator, which looks up the concrete key (valueQuantity) when the field
	// itself is absent, so an invariant sees the value it means.
	return compileBool(expr).eval(resource)
}

type boolKind int

const (
	boolImplies boolKind = iota
	boolXor
	boolOr
	boolAnd
	boolCompare
	boolGroup
	boolNot
	boolExists
	boolEmpty
	boolNotFn
	boolCount
	boolMatches
	boolStartsWith
	boolPath
)

// boolExpr is a boolean expression parsed once; only path lookups run per resource.
type boolExpr struct {
	kind        boolKind
	left, right *boolExpr
	path        string // path operand; left operand of a comparison
	rhs         string // right operand of a comparison
	op          string // comparison operator; text after .count()
	arg         string // .matches() pattern or .startsWith() argument
	re          *regexp.Regexp
}

var boolCache = newExprCache[*boolExpr](maxCachedExpressions)

func compileBool(expr string) *boolExpr {
	if cached, ok := boolCache.load(expr); ok {
		return cached
	}
	b := parseBool(expr)
	boolCache.store(expr, b)
	return b
}

func parseBool(expr string) *boolExpr {
	expr = strings.TrimSpace(expr)

	// Lowest precedence first: implies, xor, or, and.
	for _, bin := range []struct {
		op   string
		kind boolKind
	}{{"implies", boolImplies}, {"xor", boolXor}, {" or ", boolOr}, {" and ", boolAnd}} {
		if left, right, ok := splitBinaryOp(expr, bin.op); ok {
			return &boolExpr{kind: bin.kind, left: parseBool(left), right: parseBool(right)}
		}
	}

	// Comparison operators
	for _, op := range []string{"!=", "<=", ">=", "=", "<", ">"} {
		if left, right, ok := splitComparison(expr, op); ok {
			return &boolExpr{kind: boolCompare, path: left, rhs: right, op: op}
		}
	}

	// Path expression with terminal function.
	return parsePathExpr(expr)
}

func (b *boolExpr) eval(res map[string]any) (bool, error) {
	switch b.kind {
	case boolImplies:
		l, err := b.left.eval(res)
		if err != nil {
			return false, err
		}
		if !l {
			return true, nil // vacuously true
		}
		return b.right.eval(res)
	case boolXor:
		l, err := b.left.eval(res)
		if err != nil {
			return false, err
		}
		r, err := b.right.eval(res)
		if err != nil {
			return false, err
		}
		return l != r, nil
	case boolOr:
		l, err := b.left.eval(res)
		if err != nil {
			return false, err
		}
		if l {
			return true, nil
		}
		return b.right.eval(res)
	case boolAnd:
		l, err := b.left.eval(res)
		if err != nil {
			return false, err
		}
		if !l {
			return false, nil
		}
		return b.right.eval(res)
	case boolCompare:
		return evalComparison(b.path, b.rhs, b.op, res)
	case boolGroup:
		return b.left.eval(res)
	case boolNot:
		v, err := b.left.eval(res)
		return !v, err
	case boolExists, boolEmpty, boolNotFn:
		vals, err := Evaluate(b.path, res)
		if err != nil {
			return false, nil // treat as empty
		}
		switch b.kind {
		case boolExists:
			return len(vals) > 0 && !isNilOrEmpty(vals[0]), nil
		case boolEmpty:
			return len(vals) == 0 || isNilOrEmpty(vals[0]), nil
		}
		v, _ := b.left.eval(res)
		return !v, nil
	case boolCount:
		vals, err := Evaluate(b.path, res)
		cnt := 0
		if err == nil {
			cnt = len(vals)
		}
		if b.op == "" {
			return cnt > 0, nil
		}
		return parseBool(fmt.Sprintf("%d%s", cnt, b.op)).eval(res)
	case boolMatches:
		vals, err := Evaluate(b.path, res)
		if err != nil || len(vals) == 0 {
			return false, nil
		}
		sv := fmt.Sprintf("%v", vals[0])
		if b.re == nil {
			return strings.Contains(sv, b.arg), nil // fallback to substring
		}
		return b.re.MatchString(sv), nil
	case boolStartsWith:
		vals, err := Evaluate(b.path, res)
		if err != nil || len(vals) == 0 {
			return false, nil
		}
		return strings.HasPrefix(fmt.Sprintf("%v", vals[0]), b.arg), nil
	}

	// Bare path. A single Boolean result is its own value, which FHIRPath
	// requires and a boolean choice element needs: value.ofType(boolean)
	// resolves valueBoolean: false to one Boolean, and that must evaluate to
	// false rather than to existence. Any other non-empty result is true.
	vals, err := Evaluate(b.path, res)
	if err != nil {
		return false, nil
	}
	if len(vals) == 1 {
		if bv, ok := vals[0].(bool); ok {
			return bv, nil
		}
	}
	return len(vals) > 0 && !isNilOrEmpty(vals[0]), nil
}

// splitBinaryOp splits expr on the LAST occurrence of op that is not inside
// parentheses or quotes. Returns (left, right, true) or ("", "", false).
//
// The scan starts at the last byte. Starting at len-len(op) hides a closer
// that sits in that tail (`'history')` against " or ", `'instance'` against
// "!="), and the opener is then read as an unmatched closer, so the operator
// to its left is never considered. The for-loop decrement steps past an
// opener after i is set to it; stopping on the opener would treat it as a
// second closer. https://hl7.org/fhirpath/N1/#string
func splitBinaryOp(expr, op string) (string, string, bool) {
	if op == "" || len(expr) < len(op) {
		return "", "", false
	}
	depth := 0
	for i := len(expr) - 1; i >= 0; i-- {
		switch expr[i] {
		case ')':
			depth++
			continue
		case '(':
			depth--
			continue
		case '"', '\'':
			quote := expr[i]
			j := i - 1
			for j >= 0 && expr[j] != quote {
				j--
			}
			if j < 0 {
				return "", "", false
			}
			i = j
			continue
		}
		if depth != 0 || i+len(op) > len(expr) {
			continue
		}
		if strings.EqualFold(expr[i:i+len(op)], op) {
			left := strings.TrimSpace(expr[:i])
			right := strings.TrimSpace(expr[i+len(op):])
			if left != "" && right != "" {
				return left, right, true
			}
		}
	}
	return "", "", false
}

// splitComparison splits on the LAST comparison operator not inside parens.
func splitComparison(expr, op string) (string, string, bool) {
	return splitBinaryOp(expr, op)
}

func evalComparison(leftExpr, rightExpr, op string, res map[string]any) (bool, error) {
	lv := evalLeafStr(leftExpr, res)
	rv := evalLeafStr(rightExpr, res)
	// Try numeric comparison first.
	lf, lerr := strconv.ParseFloat(lv, 64)
	rf, rerr := strconv.ParseFloat(rv, 64)
	if lerr == nil && rerr == nil {
		switch op {
		case "=":
			return lf == rf, nil
		case "!=":
			return lf != rf, nil
		case "<":
			return lf < rf, nil
		case ">":
			return lf > rf, nil
		case "<=":
			return lf <= rf, nil
		case ">=":
			return lf >= rf, nil
		}
	}
	// String comparison.
	switch op {
	case "=":
		return lv == rv, nil
	case "!=":
		return lv != rv, nil
	case "<":
		return lv < rv, nil
	case ">":
		return lv > rv, nil
	case "<=":
		return lv <= rv, nil
	case ">=":
		return lv >= rv, nil
	}
	return false, fmt.Errorf("unknown comparison operator %q", op)
}

// evalLeafStr evaluates a leaf expression to its string representation.
// For path expressions it returns the string value of the first result.
// For quoted literals it strips the quotes.
func evalLeafStr(expr string, res map[string]any) string {
	expr = strings.TrimSpace(expr)
	if len(expr) >= 2 && (expr[0] == '\'' || expr[0] == '"') && expr[len(expr)-1] == expr[0] {
		return expr[1 : len(expr)-1]
	}
	vals, err := Evaluate(expr, res)
	if err != nil || len(vals) == 0 {
		return ""
	}
	return fmt.Sprintf("%v", vals[0])
}

// parsePathExpr handles path expressions with terminal boolean functions
// like .exists(), .empty(), .count(), .not(), .matches(), .startsWith().
func parsePathExpr(expr string) *boolExpr {
	expr = strings.TrimSpace(expr)

	// Strip outer parentheses (grouping).
	if strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")") {
		return &boolExpr{kind: boolGroup, left: parseBool(strings.TrimSpace(expr[1 : len(expr)-1]))}
	}

	// not(inner)
	if strings.HasPrefix(expr, "not(") && strings.HasSuffix(expr, ")") {
		return &boolExpr{kind: boolNot, left: parseBool(strings.TrimSpace(expr[4 : len(expr)-1]))}
	}

	// Terminal functions on a path: path.func(arg)
	for _, fn := range []struct {
		suffix string
		kind   boolKind
	}{{".exists()", boolExists}, {".empty()", boolEmpty}, {".not()", boolNotFn}} {
		if path, ok := strings.CutSuffix(expr, fn.suffix); ok {
			b := &boolExpr{kind: fn.kind, path: path}
			if fn.kind == boolNotFn {
				b.left = parseBool(path)
			}
			return b
		}
	}

	// .count() comparisons: path.count() op N
	if idx := strings.LastIndex(expr, ".count()"); idx >= 0 {
		return &boolExpr{kind: boolCount, path: expr[:idx], op: strings.TrimSpace(expr[idx+8:])}
	}

	// .matches(pattern)
	if idx := strings.LastIndex(expr, ".matches("); idx >= 0 {
		patStr := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(expr[idx+9:]), "'"), "')")
		patStr = strings.TrimSuffix(strings.TrimSuffix(patStr, "'"), ")")
		b := &boolExpr{kind: boolMatches, path: expr[:idx], arg: patStr}
		if re, err := regexp.Compile(patStr); err == nil {
			b.re = re
		}
		return b
	}

	// .startsWith(str)
	if idx := strings.LastIndex(expr, ".startsWith("); idx >= 0 {
		arg := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(expr[idx+12:]), "'"), "')")
		arg = strings.TrimSuffix(strings.TrimSuffix(arg, "'"), ")")
		return &boolExpr{kind: boolStartsWith, path: expr[:idx], arg: arg}
	}

	return &boolExpr{kind: boolPath, path: expr}
}

func isNilOrEmpty(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return s == ""
	}
	return false
}
