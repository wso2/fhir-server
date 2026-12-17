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
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/searchparam"
)

func TestApplyParam_UnsupportedTokenModifier(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "DiagnosticReport", ParamName: "status", ParamType: "token"})

	b := &queryBuilder{rt: "DiagnosticReport", reg: reg}
	b.applyParam("status:bogus", "final")
	var unsup *UnsupportedParamError
	if !errors.As(b.err, &unsup) {
		t.Fatalf("status:bogus: b.err = %v, want *UnsupportedParamError", b.err)
	}
}

func TestApplyParam_UnsupportedReferenceModifier(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "DiagnosticReport", ParamName: "based-on", ParamType: "reference"})

	b := &queryBuilder{rt: "DiagnosticReport", reg: reg}
	b.applyParam("based-on:bogus", "x")
	var unsup *UnsupportedParamError
	if !errors.As(b.err, &unsup) {
		t.Fatalf("based-on:bogus: b.err = %v, want *UnsupportedParamError", b.err)
	}
}

func TestApplyParam_ReferenceTypeModifierStillWorks(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "subject", ParamType: "reference"})

	b := &queryBuilder{rt: "Observation", reg: reg}
	b.applyParam("subject:Patient", "123")
	if b.err != nil {
		t.Fatalf("subject:Patient=123: b.err = %v, want nil", b.err)
	}
	if b.where.Len() == 0 && len(b.args) == 0 {
		t.Fatal("expected a reference filter to be applied")
	}
}

func TestApplyParam_UnknownParamLenientIgnored(t *testing.T) {
	b := &queryBuilder{rt: "DiagnosticReport", reg: searchparam.NewRegistry()}
	b.applyParam("bogus-param", "1")
	if b.err != nil {
		t.Fatalf("lenient unknown: b.err = %v, want nil", b.err)
	}
	if len(b.args) != 0 || b.where.Len() != 0 {
		t.Fatalf("lenient unknown should add no filter: where=%q args=%v", b.where.String(), b.args)
	}
	if len(b.ignored) != 1 || b.ignored[0] != "bogus-param" {
		t.Fatalf("ignored = %v, want [bogus-param]", b.ignored)
	}
}

func TestApplyParam_UnknownParamStrictRejected(t *testing.T) {
	b := &queryBuilder{rt: "DiagnosticReport", reg: searchparam.NewRegistry(), strictHandling: true}
	b.applyParam("bogus-param", "1")
	var unsup *UnsupportedParamError
	if !errors.As(b.err, &unsup) {
		t.Fatalf("strict unknown: b.err = %v, want *UnsupportedParamError", b.err)
	}
}

func TestApplyParam_EmptyStringValueIgnored(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "name", ParamType: "string"})

	b := &queryBuilder{rt: "Patient", reg: reg}
	b.applyParam("name", "")
	if b.err != nil || len(b.args) != 0 {
		t.Fatalf("name=: b.err = %v, args = %v, want no error and no filter", b.err, b.args)
	}
	b2 := &queryBuilder{rt: "Patient", reg: reg}
	b2.applyParam("name:exact", "")
	if b2.err != nil || len(b2.args) != 0 {
		t.Fatalf("name:exact=: b.err = %v, args = %v, want no error and no filter", b2.err, b2.args)
	}
}

func TestApplyParam_SpecialParamModifierRejected(t *testing.T) {
	for _, key := range []string{"_id:bogus", "_lastUpdated:bogus", "_text:bogus", "_content:bogus", "_id:missing"} {
		b := &queryBuilder{rt: "Patient", reg: searchparam.NewRegistry()}
		b.applyParam(key, "1")
		var unsup *UnsupportedParamError
		if !errors.As(b.err, &unsup) {
			t.Errorf("%s=1: b.err = %v, want *UnsupportedParamError", key, b.err)
		}
		if b.where.Len() != 0 || len(b.args) != 0 {
			t.Errorf("%s=1: built a predicate despite the modifier (where=%q args=%v)", key, b.where.String(), b.args)
		}
	}
}

func TestApplyParam_EmptySpecialAndMissingDoNotConstrain(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "name", ParamType: "string"})

	for _, key := range []string{"_id", "_text", "_content", "name:missing"} {
		b := &queryBuilder{rt: "Patient", reg: reg}
		b.applyParam(key, "")
		if b.err != nil || b.where.Len() != 0 || len(b.args) != 0 {
			t.Errorf("%s=: err=%v where=%q args=%v, want no error and no predicate", key, b.err, b.where.String(), b.args)
		}
	}

	// A real _id still constrains; a present :missing still builds a predicate.
	id := &queryBuilder{rt: "Patient", reg: reg}
	id.applyParam("_id", "abc")
	if id.err != nil || id.where.Len() == 0 {
		t.Fatalf("_id=abc: err=%v where=%q, want a predicate", id.err, id.where.String())
	}
	missing := &queryBuilder{rt: "Patient", reg: reg}
	missing.applyParam("name:missing", "true")
	if missing.err != nil || !strings.Contains(missing.where.String(), "NOT EXISTS") {
		t.Fatalf("name:missing=true: err=%v where=%q, want NOT EXISTS", missing.err, missing.where.String())
	}
}

func TestApplyParam_UnsupportedModifierEmptyValueStillRejected(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "name", ParamType: "string"})

	for _, key := range []string{"name:bogus", "_id:bogus"} {
		b := &queryBuilder{rt: "Patient", reg: reg}
		b.applyParam(key, "")
		var unsup *UnsupportedParamError
		if !errors.As(b.err, &unsup) {
			t.Errorf("%s=: b.err = %v, want *UnsupportedParamError", key, b.err)
		}
		if b.where.Len() != 0 || len(b.args) != 0 {
			t.Errorf("%s=: built a predicate (where=%q args=%v)", key, b.where.String(), b.args)
		}
	}
}

func TestApplyParam_UnknownParamNonFiniteValueIgnored(t *testing.T) {
	// Replaces the old heuristic-path pin: unknown params are ignored under
	// lenient Prefer handling, so non-finite-looking values are not retyped
	// as numbers and rejected.
	for _, value := range []string{"Nan", "inf", "Infinity"} {
		b := &queryBuilder{rt: "Patient", reg: searchparam.NewRegistry()}
		b.applyParam("nickname", value)
		if b.err != nil {
			t.Errorf("nickname=%s: b.err = %v, want nil", value, b.err)
		}
		if len(b.args) != 0 {
			t.Errorf("nickname=%s: args = %v, want none (ignored)", value, b.args)
		}
	}
}
