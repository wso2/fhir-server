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
	"math"
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/ucum"
)

func TestQuantityCanonicalSQL(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "value-quantity", ParamType: "quantity"})
	reg.Upsert(searchparam.Definition{
		ResourceType: "Observation", ParamName: "code-value-quantity", ParamType: "composite",
		Components: []searchparam.ComponentDef{
			{Expression: "code"},
			{Expression: "value.as(Quantity)"},
		},
	})
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "code", ParamType: "token"})
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "value-quantity", ParamType: "quantity", FHIRPath: "Observation.value.ofType(Quantity)"})

	b := &queryBuilder{rt: "Observation", reg: reg}
	b.writeBase()
	b.applyParam("value-quantity", "1000|http://unitsofmeasure.org|mg")
	if b.err != nil {
		t.Fatal(b.err)
	}
	sql := b.where.String()
	for _, want := range []string{"s.canonical_value", "s.canonical_units", "s.canonical_value IS NULL", "s.code ="} {
		if !strings.Contains(sql, want) {
			t.Errorf("mg search SQL missing %q\n%s", want, sql)
		}
	}
	// The canonical branch compares the dimension, not the raw unit code.
	canon := sql[:strings.Index(sql, "s.canonical_value IS NULL")]
	if strings.Contains(canon, "s.code =") {
		t.Errorf("canonical branch must not require the raw unit code\n%s", sql)
	}
	if !hasArg(b.args, "g") {
		t.Errorf("args %v, want canonical dimension g", b.args)
	}
	if !hasFloatNear(b.args, 1, 1e-9) {
		t.Errorf("args %v, want canonical value 1 (1000 mg)", b.args)
	}

	// No unit: value only, no canonical comparison.
	bare := &queryBuilder{rt: "Observation", reg: reg}
	bare.writeBase()
	bare.applyParam("value-quantity", "1000")
	if bare.err != nil {
		t.Fatal(bare.err)
	}
	if strings.Contains(bare.where.String(), "canonical") {
		t.Errorf("unitless search must not use canonical columns\n%s", bare.where.String())
	}

	// Not convertible: exact system+code, no canonical columns.
	raw := &queryBuilder{rt: "Observation", reg: reg}
	raw.writeBase()
	raw.applyParam("value-quantity", "5|http://unitsofmeasure.org|{score}")
	if raw.err != nil {
		t.Fatal(raw.err)
	}
	rawSQL := raw.where.String()
	if strings.Contains(rawSQL, "canonical_value") || strings.Contains(rawSQL, "canonical_units") {
		t.Errorf("non-convertible unit must keep exact code comparison\n%s", rawSQL)
	}
	if !strings.Contains(rawSQL, "s.code =") || !strings.Contains(rawSQL, "s.system =") {
		t.Errorf("non-convertible unit must filter system and code\n%s", rawSQL)
	}
}

func TestQuantityApproximatePrefixWidens(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "value-quantity", ParamType: "quantity"})

	b := &queryBuilder{rt: "Observation", reg: reg}
	b.writeBase()
	b.applyParam("value-quantity", "ap120|http://unitsofmeasure.org|mm[Hg]")
	if b.err != nil {
		t.Fatal(b.err)
	}
	sql := b.where.String()
	if !strings.Contains(sql, "s.canonical_value") || !strings.Contains(sql, "s.canonical_units") {
		t.Fatalf("ap search must compare canonical columns\n%s", sql)
	}
	low, high, dim, ok := ucum.CanonicalBand("ap", 120, "mm[Hg]")
	if !ok || dim != "Pa" {
		t.Fatalf("band ok=%v dim=%q", ok, dim)
	}
	if !hasFloatNear(b.args, low, 1e-9) || !hasFloatNear(b.args, high, 1e-9) {
		t.Fatalf("args %v, want ap band [%v, %v]", b.args, low, high)
	}
	center, _, _ := ucum.Convert(120, "mm[Hg]")
	if math.Abs(low/center-0.9) > 1e-6 || math.Abs(high/center-1.1) > 1e-6 {
		t.Fatalf("ap120 band [%v, %v] is not ±10%% of %v", low, high, center)
	}

	// Same 10% widen on a unitless quantity, compared on the raw value.
	unitless := &queryBuilder{rt: "Observation", reg: reg}
	unitless.writeBase()
	unitless.applyParam("value-quantity", "ap120")
	if unitless.err != nil {
		t.Fatal(unitless.err)
	}
	rawLo, rawHi := ucum.SearchBand("ap", 120)
	if !hasFloatNear(unitless.args, rawLo, 1e-9) || !hasFloatNear(unitless.args, rawHi, 1e-9) {
		t.Fatalf("unitless ap args %v, want [%v, %v]", unitless.args, rawLo, rawHi)
	}
	if math.Abs(rawLo/120-0.9) > 1e-4 || math.Abs(rawHi/120-1.1) > 1e-4 {
		t.Fatalf("unitless ap120 band [%v, %v], want about [108, 132]", rawLo, rawHi)
	}
}

func TestCompositeQuantityCanonicalSQL(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "code", ParamType: "token", FHIRPath: "Observation.code"})
	reg.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "value-quantity", ParamType: "quantity", FHIRPath: "Observation.value.ofType(Quantity)"})
	reg.Upsert(searchparam.Definition{
		ResourceType: "Observation", ParamName: "code-value-quantity", ParamType: "composite", FHIRPath: "Observation",
		Components: []searchparam.ComponentDef{
			{Expression: "code"},
			{Expression: "value.as(Quantity)"},
		},
	})

	b := &queryBuilder{rt: "Observation", reg: reg}
	b.writeBase()
	b.applyParam("code-value-quantity", "http://loinc.org|718-7$gt10|http://unitsofmeasure.org|g/dL")
	if b.err != nil {
		t.Fatal(b.err)
	}
	sql := b.where.String()
	for _, want := range []string{"sp_composite_token_quantity", "s.canonical_value", "s.canonical_units", "s.canonical_value IS NULL", "s.qty_code ="} {
		if !strings.Contains(sql, want) {
			t.Errorf("composite SQL missing %q\n%s", want, sql)
		}
	}
	if !hasArg(b.args, "g/L") {
		t.Errorf("args %v, want canonical dimension g/L", b.args)
	}
	// gt10 g/dL is gt100 g/L. The strict edge is the high side of the precision band.
	if !hasFloatNear(b.args, 100, 1e-3) {
		t.Errorf("args %v, want canonical bound near 100 g/L", b.args)
	}
}

func hasArg(args []any, want string) bool {
	for _, a := range args {
		if s, ok := a.(string); ok && s == want {
			return true
		}
	}
	return false
}

func hasFloatNear(args []any, want, tol float64) bool {
	for _, a := range args {
		f, ok := a.(float64)
		if ok && math.Abs(f-want) <= tol {
			return true
		}
	}
	return false
}
