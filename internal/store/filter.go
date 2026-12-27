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

package store

import (
	"fmt"
	"strings"
)

// applyFilter parses a FHIR _filter expression and applies the resulting
// predicate to the query builder. The supported grammar subset is:
//
//	expr     = andExpr ('or' andExpr)*
//	andExpr  = primary ('and' primary)*
//	primary  = '(' expr ')' | term
//	term     = param op value | param 'pr' ['true']
//	op       = 'eq'|'ne'|'co'|'sw'|'gt'|'lt'|'ge'|'le'
//
// 'and' binds tighter than 'or', as the _filter grammar requires.
// 'eq' maps to the default search; 'co' maps to the :contains modifier;
// 'sw' maps to the default string prefix; 'ne' maps to :not; 'gt'/'lt'/
// 'ge'/'le' are passed as FHIR date/number comparator prefixes.
// 'pr' checks for :missing=false.
//
// Unsupported or malformed constructs set b.err with an UnsupportedParamError
// rather than dropping part of the expression.
func (b *queryBuilder) applyFilter(expr string) {
	if strings.TrimSpace(expr) == "" {
		return // an empty search parameter is ignored
	}
	p := &filterParser{input: expr, b: b}
	cond := p.parseExpr()
	if b.err != nil {
		return
	}
	p.skipWS()
	if p.pos < len(p.input) {
		b.err = &UnsupportedParamError{Msg: fmt.Sprintf("_filter: unexpected %q", p.input[p.pos:])}
		return
	}
	b.and(cond)
}

type filterParser struct {
	input string
	pos   int
	b     *queryBuilder
}

func (p *filterParser) peek() string {
	p.skipWS()
	if p.pos >= len(p.input) {
		return ""
	}
	return p.input[p.pos:]
}

func (p *filterParser) skipWS() {
	for p.pos < len(p.input) && (p.input[p.pos] == ' ' || p.input[p.pos] == '\t') {
		p.pos++
	}
}

func (p *filterParser) consume(n int) {
	p.pos += n
}

// keyword consumes kw ("and" / "or") when it is the next word.
func (p *filterParser) keyword(kw string) bool {
	rest := p.peek()
	if !strings.HasPrefix(rest, kw) {
		return false
	}
	if len(rest) > len(kw) {
		switch rest[len(kw)] {
		case ' ', '\t', '(':
		default:
			return false
		}
	}
	p.consume(len(kw))
	return true
}

// parseExpr parses an 'or' of andExprs and returns its SQL condition.
func (p *filterParser) parseExpr() string {
	parts := []string{p.parseAnd()}
	for p.b.err == nil && p.keyword("or") {
		parts = append(parts, p.parseAnd())
	}
	return joinConds(parts, " OR ")
}

// parseAnd parses an 'and' of primaries and returns its SQL condition.
func (p *filterParser) parseAnd() string {
	parts := []string{p.parsePrimary()}
	for p.b.err == nil && p.keyword("and") {
		parts = append(parts, p.parsePrimary())
	}
	return joinConds(parts, " AND ")
}

// parsePrimary parses a parenthesised expression or a single term. A term
// that yields no condition fails the search instead of being dropped, which
// would silently widen (under 'and') or change (under 'or') the result.
func (p *filterParser) parsePrimary() string {
	if p.b.err != nil {
		return ""
	}
	if strings.HasPrefix(p.peek(), "(") {
		p.consume(1)
		cond := p.parseExpr()
		if p.b.err != nil {
			return ""
		}
		if !strings.HasPrefix(p.peek(), ")") {
			p.b.err = &UnsupportedParamError{Msg: "_filter: missing closing parenthesis"}
			return ""
		}
		p.consume(1)
		return cond
	}
	cond := p.parseTerm()
	if cond == "" && p.b.err == nil {
		p.b.err = &UnsupportedParamError{Msg: fmt.Sprintf("_filter: cannot evaluate the expression near %q", p.peek())}
	}
	return cond
}

// joinConds joins conditions with sep, parenthesised when there is more than one.
func joinConds(conds []string, sep string) string {
	if len(conds) == 1 {
		return conds[0]
	}
	return "(" + strings.Join(conds, sep) + ")"
}

// parseTerm handles a single predicate: param op value, param pr, or (expr).
// Returns the SQL condition string (already in a form suitable for b.and()).
func (p *filterParser) parseTerm() string {
	p.skipWS()
	if p.pos >= len(p.input) {
		return ""
	}

	// Parenthesised sub-expression — evaluate in-place.
	if p.input[p.pos] == '(' {
		p.consume(1)
		p.parseExpr()
		p.skipWS()
		if p.pos < len(p.input) && p.input[p.pos] == ')' {
			p.consume(1)
		}
		return "" // already applied via parseExpr
	}

	// Read the param name (letters, digits, dashes, dots, colons).
	param := p.readToken()
	if param == "" {
		return ""
	}

	p.skipWS()
	op := p.readToken()
	if op == "" {
		return ""
	}

	// pr (present): maps to :missing=false.
	if op == "pr" {
		if rest := p.peek(); strings.HasPrefix(rest, "true") && (len(rest) == 4 || rest[4] == ' ' || rest[4] == ')') {
			p.consume(4)
		} else if strings.HasPrefix(rest, "false") {
			p.b.err = &UnsupportedParamError{Msg: "_filter operator pr false is not supported"}
			return ""
		}
		cond, ok := p.b.buildExistsForValue(param, "missing", "false")
		if !ok {
			return ""
		}
		return "EXISTS (" + cond + ")"
	}

	p.skipWS()
	value := p.readValue()

	// Map _filter operators to search param and modifier.
	switch op {
	case "eq":
		cond, ok := p.b.buildExistsForValue(param, "", value)
		if ok {
			return "EXISTS (" + cond + ")"
		}
	case "ne":
		cond, ok := p.b.buildExistsForValue(param, "", value)
		if ok {
			return "NOT EXISTS (" + cond + ")"
		}
	case "co":
		cond, ok := p.b.buildExistsForValue(param, "contains", value)
		if ok {
			return "EXISTS (" + cond + ")"
		}
	case "sw":
		// starts-with — default string prefix match
		cond, ok := p.b.buildExistsForValue(param, "", value)
		if ok {
			return "EXISTS (" + cond + ")"
		}
	case "gt", "lt", "ge", "le":
		// Prefix the value with the comparator so buildDateExists/buildNumberExists
		// handle it correctly (they parse comparator prefixes).
		cond, ok := p.b.buildExistsForValue(param, "", op+value)
		if ok {
			return "EXISTS (" + cond + ")"
		}
	default:
		p.b.err = &UnsupportedParamError{Msg: "_filter operator " + op + " is not supported"}
	}
	return ""
}

// readToken reads a run of characters up to whitespace or a closing parenthesis.
func (p *filterParser) readToken() string {
	p.skipWS()
	start := p.pos
	for p.pos < len(p.input) && p.input[p.pos] != ' ' && p.input[p.pos] != '\t' && p.input[p.pos] != ')' {
		p.pos++
	}
	return p.input[start:p.pos]
}

// readValue reads a quoted or unquoted value.
func (p *filterParser) readValue() string {
	p.skipWS()
	if p.pos >= len(p.input) {
		return ""
	}
	if p.input[p.pos] == '"' {
		p.consume(1)
		start := p.pos
		for p.pos < len(p.input) && p.input[p.pos] != '"' {
			p.pos++
		}
		val := p.input[start:p.pos]
		if p.pos < len(p.input) {
			p.consume(1) // consume closing "
		}
		return val
	}
	return p.readToken()
}
