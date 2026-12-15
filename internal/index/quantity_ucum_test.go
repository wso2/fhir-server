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

package index

import (
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/searchparam"
)

func TestAppendQuantityCanonicalMass(t *testing.T) {
	rs := NewRowSet("t", 0)
	ts := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	appendQuantity(rs, "MedicationAdministration", "dose-g", "dose", []any{
		map[string]any{"value": float64(1), "system": "http://unitsofmeasure.org", "code": "g"},
	}, ts)
	appendQuantity(rs, "MedicationAdministration", "dose-mg", "dose", []any{
		map[string]any{"value": float64(1000), "system": "http://unitsofmeasure.org", "code": "mg"},
	}, ts)
	appendQuantity(rs, "MedicationAdministration", "dose-score", "dose", []any{
		map[string]any{"value": float64(3), "system": "http://unitsofmeasure.org", "code": "{score}"},
	}, ts)
	if len(rs.spQuantity) != 3 {
		t.Fatalf("rows = %d, want 3", len(rs.spQuantity))
	}
	gVal, gUnit := rs.spQuantity[0][9], rs.spQuantity[0][10]
	mgVal, mgUnit := rs.spQuantity[1][9], rs.spQuantity[1][10]
	if gVal != mgVal || gUnit != mgUnit {
		t.Fatalf("1 g canonical (%v %v) != 1000 mg canonical (%v %v)", gVal, gUnit, mgVal, mgUnit)
	}
	if gUnit != "g" || gVal != float64(1) {
		t.Fatalf("canonical = %v %v, want 1 g", gVal, gUnit)
	}
	if rs.spQuantity[2][9] != nil || rs.spQuantity[2][10] != nil {
		t.Fatalf("non-convertible unit stored canonical %v %v, want NULL", rs.spQuantity[2][9], rs.spQuantity[2][10])
	}
}

func TestAppendCompositeCanonicalHemoglobin(t *testing.T) {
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
	e := New(reg)
	ts := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

	indexOne := func(id string, value float64, code string) *RowSet {
		rs := NewRowSet("t", 0)
		e.Extract(rs, "Observation", id, map[string]any{
			"resourceType": "Observation",
			"id":           id,
			"code": map[string]any{"coding": []any{map[string]any{
				"system": "http://loinc.org", "code": "718-7",
			}}},
			"valueQuantity": map[string]any{
				"value": value, "system": "http://unitsofmeasure.org", "code": code,
			},
		}, ts)
		return rs
	}
	dl := indexOne("hb-dl", 13.5, "g/dL")
	l := indexOne("hb-l", 135, "g/L")
	if len(dl.spComposite) != 1 || len(l.spComposite) != 1 {
		t.Fatalf("composite rows g/dL=%d g/L=%d, want 1 and 1", len(dl.spComposite), len(l.spComposite))
	}
	// Row: ... qty_code, canonical_value, canonical_units, last_updated
	if dl.spComposite[0][11] != l.spComposite[0][11] || dl.spComposite[0][12] != l.spComposite[0][12] {
		t.Fatalf("composite canonical g/dL %v %v vs g/L %v %v",
			dl.spComposite[0][11], dl.spComposite[0][12], l.spComposite[0][11], l.spComposite[0][12])
	}
	if dl.spComposite[0][12] != "g/L" || dl.spComposite[0][11] != float64(135) {
		t.Fatalf("composite canonical = %v %v, want 135 g/L", dl.spComposite[0][11], dl.spComposite[0][12])
	}
	if len(dl.spQuantity) != 1 || dl.spQuantity[0][9] != float64(135) || dl.spQuantity[0][10] != "g/L" {
		t.Fatalf("value-quantity canonical = %v %v, want 135 g/L", dl.spQuantity[0][9], dl.spQuantity[0][10])
	}
}
