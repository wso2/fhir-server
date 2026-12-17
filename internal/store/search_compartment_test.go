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
	"strconv"
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/searchparam"
)

func observationCompartmentRegistry() *searchparam.Registry {
	reg := idFirstTestRegistry()
	reg.Upsert(searchparam.Definition{
		ResourceType: "Observation", ParamName: "performer", ParamType: "reference",
		Targets: []string{"Patient", "Practitioner"},
	})
	return reg
}

// TestReferenceAny_OneQueryPagesTheDisjunction locks the compartment predicate:
// subject OR performer is one predicate, both names survive into the fetch
// (so a later parameter is not dropped), and the requested LIMIT/OFFSET is
// applied to that disjunction. A resource that matches both names is one row
// because the walk dedupes on fhir_id, or the fetch is a single resources scan.
func TestReferenceAny_OneQueryPagesTheDisjunction(t *testing.T) {
	b := &queryBuilder{rt: "Observation", reg: observationCompartmentRegistry()}
	b.writeBase()
	b.orReferenceParams([]string{"subject", "performer"}, "Patient/p1")
	if b.err != nil {
		t.Fatalf("orReferenceParams: %v", b.err)
	}
	if b.predicateCount != 1 {
		t.Fatalf("compartment OR must be one predicate, got %d", b.predicateCount)
	}
	if !strings.Contains(b.where.String(), " OR ") {
		t.Fatalf("count predicate must OR the reference params:\n%s", b.where.String())
	}

	sql := b.fetchSQL(20, 1000)
	if !sqlUsesArg(sql, b.args, "subject") || !sqlUsesArg(sql, b.args, "performer") {
		t.Fatalf("fetch SQL dropped a compartment parameter:\n%s\nargs=%v", sql, b.args)
	}
	if !sqlUsesArg(sql, b.args, "Patient") || !sqlUsesArg(sql, b.args, "p1") {
		t.Fatalf("fetch SQL dropped the compartment owner:\n%s\nargs=%v", sql, b.args)
	}
	if !argsContain(b.args, 20) || !argsContain(b.args, 1000) {
		t.Fatalf("fetch must bind the requested limit and offset, args=%v\n%s", b.args, sql)
	}
	if strings.Contains(sql, "UNION ALL") && !strings.Contains(sql, "DISTINCT ON (fhir_id)") {
		t.Fatalf("union of reference params must dedupe by resource id:\n%s", sql)
	}
	if !strings.Contains(sql, " OR ") && !strings.Contains(sql, "UNION ALL") {
		t.Fatalf("fetch must search every compartment parameter:\n%s", sql)
	}
}

// TestReferenceAny_AndCallerParam keeps a caller filter (code=) in the same
// query as the compartment OR. Direct-driving only the reference walk would
// drop the code predicate and return observations that do not match it.
func TestReferenceAny_AndCallerParam(t *testing.T) {
	b := &queryBuilder{rt: "Observation", reg: observationCompartmentRegistry()}
	b.writeBase()
	b.applyParam("code", "8302-2")
	b.orReferenceParams([]string{"subject", "performer"}, "Patient/p1")
	if b.err != nil {
		t.Fatalf("build: %v", b.err)
	}
	if b.predicateCount != 2 {
		t.Fatalf("caller param AND compartment OR = 2 predicates, got %d", b.predicateCount)
	}
	sql := b.fetchSQL(20, 40)
	if !strings.Contains(sql, " OR ") {
		t.Fatalf("fetch dropped the reference OR when a caller param is present:\n%s", sql)
	}
	for _, want := range []string{"8302-2", "subject", "performer", "p1"} {
		if !sqlUsesArg(sql, b.args, want) {
			t.Fatalf("fetch SQL dropped %q:\n%s\nargs=%v", want, sql, b.args)
		}
	}
}

// A parameter the registry does not know is still part of the disjunction.
// Capturing only the known parameter and walking that body would page a
// subset while the count included the unknown one.
func TestReferenceAny_UnknownParamStaysInFetch(t *testing.T) {
	reg := idFirstTestRegistry() // subject is a reference; performer is unknown
	b := &queryBuilder{rt: "Observation", reg: reg}
	b.writeBase()
	b.orReferenceParams([]string{"subject", "performer"}, "Patient/p1")
	if b.err != nil {
		t.Fatalf("orReferenceParams: %v", b.err)
	}
	sql := b.fetchSQL(10, 0)
	if !strings.Contains(sql, " OR ") {
		t.Fatalf("unknown disjunct must stay in the WHERE OR, not a partial walk:\n%s", sql)
	}
	if !sqlUsesArg(sql, b.args, "performer") {
		t.Fatalf("fetch dropped the unknown parameter:\n%s", sql)
	}
}

func TestOrReferenceParams_EmptyNamesNoPredicate(t *testing.T) {
	b := &queryBuilder{rt: "Encounter", reg: searchparam.NewRegistry()}
	b.writeBase()
	b.orReferenceParams([]string{"", ""}, "Encounter/e1")
	if b.err != nil {
		t.Fatal(b.err)
	}
	if b.predicateCount != 0 {
		t.Fatalf("empty param names must not add a predicate, got %d", b.predicateCount)
	}
}

func TestOrReferenceParams_EmptyTargetInvalid(t *testing.T) {
	b := &queryBuilder{rt: "Observation", reg: observationCompartmentRegistry()}
	b.writeBase()
	b.orReferenceParams([]string{"subject"}, "  ")
	var invalid *InvalidParamError
	if !errors.As(b.err, &invalid) {
		t.Fatalf("err = %v, want InvalidParamError", b.err)
	}
}

func sqlUsesArg(sql string, args []any, want string) bool {
	for i, a := range args {
		s, ok := a.(string)
		if !ok || s != want {
			continue
		}
		if placeholderInSQL(sql, "$"+strconv.Itoa(i+1)) {
			return true
		}
	}
	return false
}

func placeholderInSQL(sql, ph string) bool {
	for i := 0; i+len(ph) <= len(sql); i++ {
		if sql[i:i+len(ph)] != ph {
			continue
		}
		end := i + len(ph)
		if end < len(sql) && sql[end] >= '0' && sql[end] <= '9' {
			continue
		}
		return true
	}
	return false
}

func argsContain(args []any, want any) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
