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
	"errors"
	"regexp"
	"testing"
)

// existsRe collapses each EXISTS (...) term so a test can read the boolean
// shape of the generated condition.
var existsRe = regexp.MustCompile(`(NOT )?EXISTS \((?:[^()]|\([^()]*\))*\)`)

func filterShape(t *testing.T, expr string) string {
	t.Helper()
	b := &queryBuilder{rt: "Patient", reg: paramSweepRegistry()}
	b.writeBase()
	base := b.where.String()
	b.applyFilter(expr)
	if b.err != nil {
		t.Fatalf("_filter %q: %v", expr, b.err)
	}
	return existsRe.ReplaceAllString(b.where.String()[len(base):], "T")
}

func TestApplyFilterPrecedence(t *testing.T) {
	cases := []struct{ expr, want string }{
		{"name eq a", " AND T"},
		{"name eq a or name eq b and name eq c", " AND (T OR (T AND T))"},
		{"name eq a and name eq b or name eq c", " AND ((T AND T) OR T)"},
		{"(name eq a or name eq b) and name eq c", " AND ((T OR T) AND T)"},
		{"name eq a or (name eq b and name eq c)", " AND (T OR (T AND T))"},
		{"(name eq a)", " AND T"},
	}
	for _, tc := range cases {
		if got := filterShape(t, tc.expr); got != tc.want {
			t.Errorf("_filter %q: shape %q, want %q", tc.expr, got, tc.want)
		}
	}
}

func TestApplyFilterMalformed(t *testing.T) {
	for _, expr := range []string{
		"name eq a or",
		"(name eq a",
		"name eq a)",
		"name xx a",
		"name eq a and and name eq b",
		"name pr false",
	} {
		b := &queryBuilder{rt: "Patient", reg: paramSweepRegistry()}
		b.writeBase()
		b.applyFilter(expr)
		var unsup *UnsupportedParamError
		if !errors.As(b.err, &unsup) {
			t.Errorf("_filter %q: want UnsupportedParamError, got %v", expr, b.err)
		}
	}
	b := &queryBuilder{rt: "Patient", reg: paramSweepRegistry()}
	b.writeBase()
	before := b.where.String()
	b.applyFilter("  ")
	if b.err != nil || b.where.String() != before {
		t.Errorf("empty _filter should be ignored, got err=%v where=%q", b.err, b.where.String())
	}
}
