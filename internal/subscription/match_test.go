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
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/searchparam"
	pb "github.com/wso2/fhir-server/internal/subscription/subscriptionpb"
)

func fullTestRegistry() *searchparam.Registry {
	r := searchparam.NewRegistry()
	for _, d := range []searchparam.Definition{
		{ResourceType: "Observation", ParamName: "status", ParamType: "token", FHIRPath: "Observation.status"},
		{ResourceType: "Observation", ParamName: "code", ParamType: "token", FHIRPath: "Observation.code"},
		{ResourceType: "Observation", ParamName: "category", ParamType: "token", FHIRPath: "Observation.category"},
		{ResourceType: "Observation", ParamName: "identifier", ParamType: "token", FHIRPath: "Observation.identifier"},
		{ResourceType: "Observation", ParamName: "subject", ParamType: "reference", FHIRPath: "Observation.subject", Targets: []string{"Patient", "Group"}},
		{ResourceType: "Observation", ParamName: "patient", ParamType: "reference", FHIRPath: "Observation.subject.where(resolve() is Patient)", Targets: []string{"Patient"}},
		{ResourceType: "Observation", ParamName: "date", ParamType: "date", FHIRPath: "Observation.effective.ofType(dateTime) | Observation.effective.ofType(Period)"},
		{ResourceType: "Observation", ParamName: "value-quantity", ParamType: "quantity", FHIRPath: "Observation.value.ofType(Quantity)"},
		{ResourceType: "Observation", ParamName: "value-string", ParamType: "string", FHIRPath: "Observation.value.ofType(string)"},
		{ResourceType: "Observation", ParamName: "value-concept", ParamType: "token", FHIRPath: "Observation.value.ofType(CodeableConcept)"},
		{
			ResourceType: "Observation", ParamName: "code-value-quantity", ParamType: "composite", FHIRPath: "Observation",
			Components: []searchparam.ComponentDef{
				{Expression: "code"},
				{Expression: "value.as(Quantity)"},
			},
		},
		{
			ResourceType: "Observation", ParamName: "component-code-value-quantity", ParamType: "composite", FHIRPath: "Observation.component",
			Components: []searchparam.ComponentDef{
				{Expression: "code"},
				{Expression: "value.as(Quantity)"},
			},
		},
		{
			ResourceType: "Observation", ParamName: "code-value-string", ParamType: "composite", FHIRPath: "Observation",
			Components: []searchparam.ComponentDef{
				{Expression: "code"},
				{Expression: "value.as(string)"},
			},
		},
		{
			ResourceType: "Observation", ParamName: "code-value-concept", ParamType: "composite", FHIRPath: "Observation",
			Components: []searchparam.ComponentDef{
				{Expression: "code"},
				{Expression: "value.as(CodeableConcept)"},
			},
		},
		{
			ResourceType: "Observation", ParamName: "unresolvable-composite", ParamType: "composite", FHIRPath: "Observation",
			Components: []searchparam.ComponentDef{
				{Expression: "nonexistentFieldA"},
				{Expression: "nonexistentFieldB"},
			},
		},
		{ResourceType: "Patient", ParamName: "name", ParamType: "string", FHIRPath: "Patient.name.family | Patient.name.given"},
		{ResourceType: "Patient", ParamName: "gender", ParamType: "token", FHIRPath: "Patient.gender"},
		{ResourceType: "Patient", ParamName: "identifier", ParamType: "token", FHIRPath: "Patient.identifier"},
		{ResourceType: "Patient", ParamName: "birthdate", ParamType: "date", FHIRPath: "Patient.birthDate"},
		{ResourceType: "Patient", ParamName: "organization", ParamType: "reference", FHIRPath: "Patient.managingOrganization", Targets: []string{"Organization"}},
		{ResourceType: "Organization", ParamName: "name", ParamType: "string", FHIRPath: "Organization.name"},
		{ResourceType: "Group", ParamName: "name", ParamType: "string", FHIRPath: "Group.name"},
		{ResourceType: "Provenance", ParamName: "target", ParamType: "reference", FHIRPath: "Provenance.target"},
		{ResourceType: "Provenance", ParamName: "agent", ParamType: "reference", FHIRPath: "Provenance.agent.who"},
		{ResourceType: "RiskAssessment", ParamName: "probability", ParamType: "number", FHIRPath: "RiskAssessment.prediction.probability.ofType(decimal)"},
		{ResourceType: "ValueSet", ParamName: "url", ParamType: "uri", FHIRPath: "ValueSet.url"},
	} {
		r.Upsert(d)
	}
	return r
}

func assertMatch(t *testing.T, tr *Tree, v Values, fb Fallback, want []string) {
	t.Helper()
	got, err := tr.Match(context.Background(), v, fb)
	if err != nil {
		t.Fatalf("Match returned unexpected error: %v", err)
	}
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Match = %v, want %v", got, want)
	}
}

// ─── Hand-built tree tests ────────────────────────────────────────────────────

func TestMatchEmptyAndNilTree(t *testing.T) {
	var nilTree *Tree
	assertMatch(t, nilTree, Values{}, nil, nil)

	empty := New("Observation")
	assertMatch(t, empty, Values{}, nil, nil)

	// Subscription with empty criteria sits directly at root (Level == 0 == len(Levels)).
	reg := fullTestRegistry()
	emptyCrit := New("Observation")
	emptyCrit.Put("s-all", mustParse(t, reg, "Observation"))
	assertMatch(t, emptyCrit, Values{}, nil, []string{"s-all"})
}

func TestMatchHandBuiltStarOnlyPaths(t *testing.T) {
	tr := &Tree{
		ResourceType: "Observation",
		Levels: []Level{
			{Key: "status", Type: "token"},
			{Key: "code", Type: "token"},
			{Key: "date", Type: "date"},
		},
		Root: &Node{
			Level: 0,
			Star: &Node{
				Level: 1,
				Star: &Node{
					Level: 2,
					Star: &Node{
						Level: 3,
						Subs:  []string{"star-all"},
					},
				},
			},
		},
	}
	assertMatch(t, tr, Values{}, nil, []string{"star-all"})
}

func TestMatchHandBuiltCollapsedLevels(t *testing.T) {
	// Root tests level 0 (status); Eq "final" skips levels 1 and 2 straight to
	// level 3 (name); Star skips straight to leaf (level 4).
	pStatus := Predicate{Terms: []Term{{Clauses: [][]string{{"final"}}}}, Hashable: true}
	pName := Predicate{Terms: []Term{{Modifier: "exact", Clauses: [][]string{{"Alice"}}}}}
	tr := &Tree{
		ResourceType: "Patient",
		Levels: []Level{
			{Key: "status", Type: "token"},
			{Key: "code", Type: "token"},
			{Key: "subject", Type: "reference"},
			{Key: "name", Type: "string"},
		},
		Root: &Node{
			Level: 0,
			Eq: map[string]*Node{
				pStatus.EqKey("status", "token"): {
					Level: 3,
					Pred:  &pStatus,
					Scan: []*Node{
						{Level: 4, Pred: &pName, Subs: []string{"sub-collapsed"}},
					},
					Star: &Node{Level: 4, Subs: []string{"sub-status-only"}},
				},
			},
			Star: &Node{Level: 4, Subs: []string{"sub-any"}},
		},
	}

	assertMatch(t, tr, Values{
		Tokens:  map[string][]TokenValue{"status": {{Code: "final"}}},
		Strings: map[string][]StringValue{"name": {{Exact: "Alice", Lower: "alice"}}},
	}, nil, []string{"sub-any", "sub-collapsed", "sub-status-only"})

	assertMatch(t, tr, Values{
		Tokens:  map[string][]TokenValue{"status": {{Code: "final"}}},
		Strings: map[string][]StringValue{"name": {{Exact: "alice", Lower: "alice"}}},
	}, nil, []string{"sub-any", "sub-status-only"})

	assertMatch(t, tr, Values{
		Tokens: map[string][]TokenValue{"status": {{Code: "preliminary"}}},
	}, nil, []string{"sub-any"})
}

func TestMatchHandBuiltORAndANDClauses(t *testing.T) {
	// (a OR b) AND (c OR d)
	p := Predicate{
		Terms: []Term{{
			Clauses: [][]string{
				{"a", "b"},
				{"c", "d"},
			},
		}},
	}
	tr := &Tree{
		ResourceType: "Observation",
		Levels:       []Level{{Key: "code", Type: "token"}},
		Root: &Node{
			Level: 0,
			Scan:  []*Node{{Level: 1, Pred: &p, Subs: []string{"sub-1"}}},
		},
	}

	assertMatch(t, tr, Values{Tokens: map[string][]TokenValue{"code": {{Code: "a"}}}}, nil, nil)
	assertMatch(t, tr, Values{Tokens: map[string][]TokenValue{"code": {{Code: "a"}, {Code: "b"}}}}, nil, nil)
	assertMatch(t, tr, Values{Tokens: map[string][]TokenValue{"code": {{Code: "b"}, {Code: "c"}}}}, nil, []string{"sub-1"})
	assertMatch(t, tr, Values{Tokens: map[string][]TokenValue{"code": {{Code: "a"}, {Code: "d"}}}}, nil, []string{"sub-1"})
}

func TestMatchHandBuiltMultipleTerms(t *testing.T) {
	// code=a AND code:not=b AND code:text=gluc
	p := Predicate{
		Terms: []Term{
			{Modifier: "", Clauses: [][]string{{"a"}}},
			{Modifier: "not", Clauses: [][]string{{"b"}}},
			{Modifier: "text", Clauses: [][]string{{"gluc"}}},
		},
	}
	tr := &Tree{
		ResourceType: "Observation",
		Levels:       []Level{{Key: "code", Type: "token"}},
		Root: &Node{
			Level: 0,
			Scan:  []*Node{{Level: 1, Pred: &p, Subs: []string{"sub-multi"}}},
		},
	}

	assertMatch(t, tr, Values{
		Tokens: map[string][]TokenValue{"code": {{Code: "a", Display: "Blood Glucose"}}},
	}, nil, []string{"sub-multi"})

	// Fails :not term.
	assertMatch(t, tr, Values{
		Tokens: map[string][]TokenValue{"code": {{Code: "a", Display: "Blood Glucose"}, {Code: "b"}}},
	}, nil, nil)

	// Fails :text term.
	assertMatch(t, tr, Values{
		Tokens: map[string][]TokenValue{"code": {{Code: "a", Display: "Heart Rate"}}},
	}, nil, nil)
}

func TestMatchHandBuiltEqWithoutPredAndDedup(t *testing.T) {
	// Multiple tokens sharing a system hit the same Eq child; sub ID must appear once.
	tr := &Tree{
		ResourceType: "Observation",
		Levels:       []Level{{Key: "code", Type: "token"}},
		Root: &Node{
			Level: 0,
			Eq: map[string]*Node{
				tokenEqKey("http://loinc.org|"): {Level: 1, Subs: []string{"sub-sys"}},
			},
		},
	}
	v := Values{
		Tokens: map[string][]TokenValue{
			"code": {
				{System: "http://loinc.org", Code: "1975-2"},
				{System: "http://loinc.org", Code: "2339-0"},
			},
		},
	}
	assertMatch(t, tr, v, nil, []string{"sub-sys"})
}

// ─── Per-type evaluator unit tests ────────────────────────────────────────────

func TestMatchString(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Patient")
	tr.Put("prefix", mustParse(t, reg, "Patient?name=Sm"))
	tr.Put("exact", mustParse(t, reg, "Patient?name:exact=Smith"))
	tr.Put("contains", mustParse(t, reg, "Patient?name:contains=MIT"))
	tr.Put("missing-true", mustParse(t, reg, "Patient?name:missing=true"))
	tr.Put("missing-false", mustParse(t, reg, "Patient?name:missing=false"))
	tr.Put("wildcard", mustParse(t, reg, "Patient?name:contains=50%25_a"))
	tr.Put("accent", mustParse(t, reg, "Patient?name=Jose"))

	assertMatch(t, tr, Values{
		Strings: map[string][]StringValue{"name": {{Exact: "Smith", Lower: "smith"}}},
	}, nil, []string{"contains", "exact", "missing-false", "prefix"})

	// Case mismatch fails :exact but still passes prefix and :contains.
	assertMatch(t, tr, Values{
		Strings: map[string][]StringValue{"name": {{Exact: "smith", Lower: "smith"}}},
	}, nil, []string{"contains", "missing-false", "prefix"})

	// Missing string.
	assertMatch(t, tr, Values{}, nil, []string{"missing-true"})

	// SQL LIKE metacharacters (% and _) must match literally, not as wildcards.
	assertMatch(t, tr, Values{
		Strings: map[string][]StringValue{"name": {{Exact: "50X_A", Lower: "50x_a"}}},
	}, nil, []string{"missing-false"})
	assertMatch(t, tr, Values{
		Strings: map[string][]StringValue{"name": {{Exact: "50%_A", Lower: "50%_a"}}},
	}, nil, []string{"missing-false", "wildcard"})

	// Mirrors store/search.go: strings.ToLower only, no accent stripping.
	assertMatch(t, tr, Values{
		Strings: map[string][]StringValue{"name": {{Exact: "José", Lower: "josé"}}},
	}, nil, []string{"missing-false"})
}

func TestMatchToken(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Observation")
	tr.Put("bare", mustParse(t, reg, "Observation?code=1975-2"))
	tr.Put("sys-code", mustParse(t, reg, "Observation?code=http://loinc.org|1975-2"))
	tr.Put("pipe-code", mustParse(t, reg, "Observation?code=|1975-2"))
	tr.Put("sys-only", mustParse(t, reg, "Observation?code=http://loinc.org|"))
	tr.Put("not-single", mustParse(t, reg, "Observation?status:not=cancelled"))
	tr.Put("not-or", mustParse(t, reg, "Observation?status:not=cancelled,entered-in-error"))
	tr.Put("text", mustParse(t, reg, "Observation?code:text=bilirubin"))
	tr.Put("of-type", mustParse(t, reg, "Observation?identifier:of-type=http://terminology.hl7.org/CodeSystem/v2-0203|MR|12345"))
	tr.Put("of-type-nosys", mustParse(t, reg, "Observation?identifier:of-type=MR|12345"))
	tr.Put("missing", mustParse(t, reg, "Observation?category:missing=true"))

	v := Values{
		Tokens: map[string][]TokenValue{
			"code":       {{System: "http://loinc.org", Code: "1975-2", Display: "Total Bilirubin"}},
			"status":     {{Code: "final"}},
			"identifier": {{System: "http://hospital.org", Code: "12345"}},
			"identifier" + index.OfTypeSuffix: {{
				System:  "http://terminology.hl7.org/CodeSystem/v2-0203",
				Code:    "MR",
				Display: "12345",
			}},
		},
	}
	assertMatch(t, tr, v, nil, []string{
		"bare", "missing", "not-or", "not-single", "of-type", "of-type-nosys", "pipe-code", "sys-code", "sys-only", "text",
	})

	// status=cancelled must fail both not-single and not-or (NOT (cancelled OR entered-in-error)).
	vCancelled := Values{
		Tokens: map[string][]TokenValue{
			"status": {{Code: "cancelled"}},
		},
	}
	assertMatch(t, tr, vCancelled, nil, []string{"missing"})

	// status=entered-in-error passes not-single but fails not-or.
	vErr := Values{
		Tokens: map[string][]TokenValue{
			"status": {{Code: "entered-in-error"}},
		},
	}
	assertMatch(t, tr, vErr, nil, []string{"missing", "not-single"})

	// Empty tokens still satisfy :not (matches NOT EXISTS).
	assertMatch(t, tr, Values{}, nil, []string{"missing", "not-or", "not-single"})
}

func TestMatchBuiltinIDAndLastUpdated(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Patient")
	tr.Put("id-eq", mustParse(t, reg, "Patient?_id=pat-1"))
	tr.Put("id-or", mustParse(t, reg, "Patient?_id=pat-1,pat-2"))
	tr.Put("lu-eq", mustParse(t, reg, "Patient?_lastUpdated=2026-06-15T10:15:30Z"))
	tr.Put("lu-gt", mustParse(t, reg, "Patient?_lastUpdated=gt2026-06-15T10:15:30Z"))
	tr.Put("lu-le", mustParse(t, reg, "Patient?_lastUpdated=le2026-06-15T10:15:30Z"))
	tr.Put("lu-ge", mustParse(t, reg, "Patient?_lastUpdated=ge2026-06-15"))
	tr.Put("lu-lt", mustParse(t, reg, "Patient?_lastUpdated=lt2026-06-15"))

	// Sub-second timestamp inside 10:15:30 covers eq and le, not gt.
	ts := time.Date(2026, 6, 15, 10, 15, 30, 123_456_789, time.UTC)
	assertMatch(t, tr, Values{ID: "pat-1", LastUpdated: ts}, nil, []string{
		"id-eq", "id-or", "lu-eq", "lu-ge", "lu-le",
	})

	// Next second triggers gt, not eq or le.
	tsNext := time.Date(2026, 6, 15, 10, 15, 31, 0, time.UTC)
	assertMatch(t, tr, Values{ID: "pat-2", LastUpdated: tsNext}, nil, []string{
		"id-or", "lu-ge", "lu-gt",
	})
}

func TestMatchDateComparatorsAndPeriods(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Observation")
	tr.Put("eq", mustParse(t, reg, "Observation?date=eq2020-06-15"))
	tr.Put("ne", mustParse(t, reg, "Observation?date=ne2020-06-15"))
	tr.Put("gt", mustParse(t, reg, "Observation?date=gt2020-06-15"))
	tr.Put("lt", mustParse(t, reg, "Observation?date=lt2020-06-15"))
	tr.Put("ge", mustParse(t, reg, "Observation?date=ge2020-06-15"))
	tr.Put("le", mustParse(t, reg, "Observation?date=le2020-06-15"))
	tr.Put("sa", mustParse(t, reg, "Observation?date=sa2020-06-15"))
	tr.Put("eb", mustParse(t, reg, "Observation?date=eb2020-06-15"))
	tr.Put("ap", mustParse(t, reg, "Observation?date=ap2020-06-15"))
	tr.Put("missing", mustParse(t, reg, "Observation?date:missing=true"))

	// Instant inside 2020-06-15.
	noon := time.Date(2020, 6, 15, 12, 0, 0, 0, time.UTC)
	assertMatch(t, tr, Values{Dates: map[string][]DateValue{"date": {{Low: noon, High: noon}}}}, nil,
		[]string{"ap", "eq", "ge", "le"})

	// Straddling period [2020-06-01, 2020-06-30]: not contained in 2020-06-15 (so
	// eq is false and ne is true), overlaps it (ap), and straddles gt/lt/ge/le
	// without starting after (sa) or ending before (eb).
	pLow := time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC)
	pHigh := time.Date(2020, 6, 30, 23, 59, 59, 0, time.UTC)
	assertMatch(t, tr, Values{Dates: map[string][]DateValue{"date": {{Low: pLow, High: pHigh}}}}, nil,
		[]string{"ap", "ge", "gt", "le", "lt", "ne"})

	// Strictly after 2020-06-15.
	after := time.Date(2020, 6, 16, 0, 0, 0, 0, time.UTC)
	assertMatch(t, tr, Values{Dates: map[string][]DateValue{"date": {{Low: after, High: after}}}}, nil,
		[]string{"ge", "gt", "ne", "sa"})

	// Strictly before 2020-06-15.
	before := time.Date(2020, 6, 14, 23, 59, 59, 0, time.UTC)
	assertMatch(t, tr, Values{Dates: map[string][]DateValue{"date": {{Low: before, High: before}}}}, nil,
		[]string{"eb", "le", "lt", "ne"})

	// Missing date: ne is false (EXISTS semantics), only :missing=true matches.
	assertMatch(t, tr, Values{}, nil, []string{"missing"})
}

func TestMatchNumberAndQuantity(t *testing.T) {
	reg := fullTestRegistry()

	// Number: 65 has precision band [64.999994, 65.000007] at 6 dp; must not match gt65 or lt65.
	numTree := New("RiskAssessment")
	for _, p := range []string{"eq", "ne", "gt", "lt", "ge", "le", "sa", "eb", "ap"} {
		numTree.Put(p, mustParse(t, reg, "RiskAssessment?probability="+p+"65"))
	}
	low65, high65, _ := parseNumericBand("65")
	assertMatch(t, numTree, Values{
		Numbers: map[string][]NumberValue{"probability": {{Value: 65, Low: low65, High: high65}}},
	}, nil, []string{"ap", "eq", "ge", "le"})

	// Quantity with unit filtering.
	qtyTree := New("Observation")
	qtyTree.Put("any-unit", mustParse(t, reg, "Observation?value-quantity=gt100"))
	qtyTree.Put("full-unit", mustParse(t, reg, "Observation?value-quantity=ge120|http://unitsofmeasure.org|mm[Hg]"))
	qtyTree.Put("code-only", mustParse(t, reg, "Observation?value-quantity=le120||mm[Hg]"))
	qtyTree.Put("sys-only", mustParse(t, reg, "Observation?value-quantity=eq120|http://unitsofmeasure.org|"))
	qtyTree.Put("wrong-unit", mustParse(t, reg, "Observation?value-quantity=eq120||mg"))

	low120, high120, _ := parseNumericBand("120")
	assertMatch(t, qtyTree, Values{
		Quantities: map[string][]QuantityValue{"value-quantity": {{
			Value: 120, Low: low120, High: high120,
			System: "http://unitsofmeasure.org", Code: "mm[Hg]",
		}}},
	}, nil, []string{"any-unit", "code-only", "full-unit", "sys-only"})
}

func TestMatchReference(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Observation")
	tr.Put("type-id", mustParse(t, reg, "Observation?subject=Patient/123"))
	tr.Put("bare-id", mustParse(t, reg, "Observation?subject=123"))
	tr.Put("abs-url", mustParse(t, reg, "Observation?subject=https://example.org/fhir/Patient/123"))
	tr.Put("versioned", mustParse(t, reg, "Observation?subject=Patient/123/_history/2"))
	tr.Put("type-mod", mustParse(t, reg, "Observation?subject:Patient=123"))
	tr.Put("wrong-type-mod", mustParse(t, reg, "Observation?subject:Group=123"))
	tr.Put("ident-full", mustParse(t, reg, "Observation?subject:identifier=http://hosp.org/mrn|M99"))
	tr.Put("ident-bare", mustParse(t, reg, "Observation?subject:identifier=M99"))
	tr.Put("missing", mustParse(t, reg, "Observation?subject:missing=true"))

	v := Values{
		References: map[string][]ReferenceValue{
			"subject": {{
				TargetType:       "Patient",
				TargetID:         "123",
				IdentifierSystem: "http://hosp.org/mrn",
				IdentifierValue:  "M99",
			}},
		},
	}
	assertMatch(t, tr, v, nil, []string{
		"abs-url", "bare-id", "ident-bare", "ident-full", "type-id", "type-mod", "versioned",
	})

	assertMatch(t, tr, Values{}, nil, []string{"missing"})
}

func TestMatchURI(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("ValueSet")
	tr.Put("exact", mustParse(t, reg, "ValueSet?url=http://example.org/fhir/vs/bp"))
	tr.Put("below", mustParse(t, reg, "ValueSet?url:below=http://example.org/fhir/vs"))
	tr.Put("above", mustParse(t, reg, "ValueSet?url:above=http://example.org/fhir/vs/bp/v2"))
	tr.Put("miss", mustParse(t, reg, "ValueSet?url:below=http://other.org/"))
	tr.Put("profile", mustParse(t, reg, "ValueSet?_profile=http://hl7.org/fhir/StructureDefinition/shareablevalueset"))

	v := Values{
		URIs: map[string][]string{
			"url":      {"http://example.org/fhir/vs/bp"},
			"_profile": {"http://hl7.org/fhir/StructureDefinition/shareablevalueset"},
		},
	}
	assertMatch(t, tr, v, nil, []string{"above", "below", "exact", "profile"})
}

func TestMatchCompositeTokenQuantity(t *testing.T) {
	reg := fullTestRegistry()
	ext := index.New(reg)
	tr := New("Observation")
	tr.Put("sbp-high", mustParse(t, reg, "Observation?component-code-value-quantity=http://loinc.org|8480-6$gt140|http://unitsofmeasure.org|mm[Hg]"))
	tr.Put("dbp-high", mustParse(t, reg, "Observation?component-code-value-quantity=8462-4$gt90"))
	tr.Put("cross-no", mustParse(t, reg, "Observation?component-code-value-quantity=8462-4$gt140"))

	obs := map[string]any{
		"resourceType": "Observation",
		"id":           "bp-1",
		"status":       "final",
		"component": []any{
			map[string]any{
				"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6"}}},
				"valueQuantity": map[string]any{"value": float64(150), "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
			},
			map[string]any{
				"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8462-4"}}},
				"valueQuantity": map[string]any{"value": float64(85), "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
			},
		},
	}
	v := ExtractValues(ext, "Observation", "bp-1", obs, time.Now().UTC())
	// Must match sbp-high only; must NOT cross-match 8462-4 with 150.
	assertMatch(t, tr, v, nil, []string{"sbp-high"})
}

// ─── Fallback & pruning tests ─────────────────────────────────────────────────

func TestMatchFallbackRoutingAndSingleCall(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Observation")
	tr.Put("direct", mustParse(t, reg, "Observation?status=final"))
	tr.Put("chain-eq", mustParse(t, reg, "Observation?subject:Patient.name=Smith"))
	tr.Put("chain-scan", mustParse(t, reg, "Observation?subject:Patient.name=Smith,Jones"))
	tr.Put("has", mustParse(t, reg, "Observation?_has:Provenance:target:agent=Practitioner/1"))
	tr.Put("text", mustParse(t, reg, "Observation?_text=glucose"))
	tr.Put("content", mustParse(t, reg, "Observation?_content=glucose"))
	tr.Put("filter", mustParse(t, reg, "Observation?_filter=status eq final"))
	tr.Put("list", mustParse(t, reg, "Observation?_list=list-1"))
	tr.Put("tok-in", mustParse(t, reg, "Observation?code:in=http://example.org/vs"))
	tr.Put("tok-notin", mustParse(t, reg, "Observation?code:not-in=http://example.org/vs"))
	tr.Put("tok-below", mustParse(t, reg, "Observation?code:below=http://snomed.info/sct|123"))
	tr.Put("ref-below", mustParse(t, reg, "Observation?subject:below=Patient/1"))
	tr.Put("unresolvable-comp", mustParse(t, reg, "Observation?unresolvable-composite=123$hello"))

	var calls int
	var gotCandidates []string
	fb := FallbackFunc(func(_ context.Context, ids []string) ([]string, error) {
		calls++
		gotCandidates = append([]string(nil), ids...)
		// Include an extra non-candidate ID to verify Match intersects results with candidates.
		return []string{"chain-eq", "list", "rogue-non-candidate"}, nil
	})

	v := Values{
		Tokens: map[string][]TokenValue{"status": {{Code: "final"}}},
	}
	assertMatch(t, tr, v, fb, []string{"chain-eq", "direct", "list"})
	if calls != 1 {
		t.Fatalf("Fallback.Check called %d times, want 1", calls)
	}
	wantCandidates := []string{
		"chain-eq", "chain-scan", "content", "filter", "has", "list",
		"ref-below", "text", "tok-below", "tok-in", "tok-notin", "unresolvable-comp",
	}
	if !reflect.DeepEqual(gotCandidates, wantCandidates) {
		t.Errorf("fallback candidates = %v, want %v", gotCandidates, wantCandidates)
	}
}

func TestMatchFallbackPruning(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Observation")
	// Chain (level rank 1) combined with date (level rank 3): failing date must
	// prune the branch so Fallback is never called.
	tr.Put("chain-and-date", mustParse(t, reg, "Observation?subject:Patient.name=Smith&date=ge2025-01-01"))
	// Compound predicate on one level: code:in (fallback) AND code:not=bad (false).
	tr.Put("compound-pruned", mustParse(t, reg, "Observation?code:in=http://example.org/vs&code:not=bad"))

	calls := 0
	fb := FallbackFunc(func(_ context.Context, ids []string) ([]string, error) {
		calls++
		return ids, nil
	})

	oldDate := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	v := Values{
		Dates:  map[string][]DateValue{"date": {{Low: oldDate, High: oldDate}}},
		Tokens: map[string][]TokenValue{"code": {{Code: "bad"}}},
	}
	assertMatch(t, tr, v, fb, nil)
	if calls != 0 {
		t.Fatalf("Fallback.Check called %d times, want 0 (all fallback branches should be pruned)", calls)
	}
}

func TestMatchFallbackNilAndErrors(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Observation")
	tr.Put("chain", mustParse(t, reg, "Observation?subject:Patient.name=Smith"))

	if _, err := tr.Match(context.Background(), Values{}, nil); err == nil {
		t.Fatal("expected error when fallback is needed and Fallback is nil")
	}

	wantErr := errors.New("db unavailable")
	fb := FallbackFunc(func(context.Context, []string) ([]string, error) {
		return nil, wantErr
	})
	if _, err := tr.Match(context.Background(), Values{}, fb); !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tr.Match(ctx, Values{}, fb); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// ─── ExtractEventValues + protobuf round-trip end-to-end unit test ────────────

func TestExtractEventValuesAndProtoRoundTrip(t *testing.T) {
	reg := fullTestRegistry()
	ext := index.New(reg)

	tr := New("Observation")
	tr.Put("s-tag", mustParse(t, reg, "Observation?_tag=http://example.org/tags|urgent"))
	tr.Put("s-sec", mustParse(t, reg, "Observation?_security=http://terminology.hl7.org/CodeSystem/v3-Confidentiality|R"))
	tr.Put("s-prof", mustParse(t, reg, "Observation?_profile=http://hl7.org/fhir/us/core/StructureDefinition/us-core-vital-signs"))
	tr.Put("s-src", mustParse(t, reg, "Observation?_source:below=http://ehr.example.org/"))
	tr.Put("s-lang", mustParse(t, reg, "Observation?_language=en"))
	tr.Put("s-combo", mustParse(t, reg, "Observation?status=final&code=http://loinc.org|2339-0&subject=Patient/p1&value-quantity=gt100||mg/dL"))
	tr.Put("s-no", mustParse(t, reg, "Observation?status=preliminary"))

	rawTree, err := MarshalProto(tr)
	if err != nil {
		t.Fatalf("MarshalProto: %v", err)
	}
	decoded, err := UnmarshalProto("Observation", rawTree)
	if err != nil {
		t.Fatalf("UnmarshalProto: %v", err)
	}

	lu := time.Date(2026, 6, 15, 12, 30, 0, 500_000, time.UTC)
	resJSON, _ := json.Marshal(map[string]any{
		"resourceType": "Observation",
		"id":           "obs-99",
		"language":     "en",
		"meta": map[string]any{
			"profile": []any{"http://hl7.org/fhir/us/core/StructureDefinition/us-core-vital-signs"},
			"source":  "http://ehr.example.org/lab-1",
			"tag":     []any{map[string]any{"system": "http://example.org/tags", "code": "urgent"}},
			"security": []any{map[string]any{
				"system": "http://terminology.hl7.org/CodeSystem/v3-Confidentiality",
				"code":   "R",
			}},
		},
		"status": "final",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "2339-0", "display": "Glucose"}},
		},
		"subject":       map[string]any{"reference": "Patient/p1"},
		"valueQuantity": map[string]any{"value": 145.5, "system": "http://unitsofmeasure.org", "code": "mg/dL"},
	})

	ev := MatchEvent{
		Tenant:       "default",
		ResourceType: "Observation",
		ID:           "obs-99",
		VersionID:    1,
		Op:           OpCreate,
		Resource:     resJSON,
		LastUpdated:  lu,
	}
	vals, err := ExtractEventValues(ext, ev)
	if err != nil {
		t.Fatalf("ExtractEventValues: %v", err)
	}
	assertMatch(t, decoded, vals, nil, []string{"s-combo", "s-lang", "s-prof", "s-sec", "s-src", "s-tag"})
}

func TestMatchTokenEqKeyCollision(t *testing.T) {
	reg := fullTestRegistry()
	tr := New("Patient")
	tr.Put("sys-code-wrong", mustParse(t, reg, "Patient?identifier=urn:test|demo"))
	tr.Put("sys-code-or", mustParse(t, reg, "Patient?identifier=urn:test|demo,absent"))
	tr.Put("sys-code-not", mustParse(t, reg, "Patient?identifier:not=urn:test|demo"))
	tr.Put("pipe-code", mustParse(t, reg, "Patient?identifier=|urn:test|demo"))
	tr.Put("exact-sys-code", mustParse(t, reg, "Patient?identifier=urn:other|urn:test|demo"))
	tr.Put("sys-only", mustParse(t, reg, "Patient?identifier=urn:other|"))
	tr.Put("pipe-in-sys-query", mustParse(t, reg, "Patient?identifier=a|b|c"))

	// Code itself contains '|', must NOT match identifier=urn:test|demo.
	v := Values{
		Tokens: map[string][]TokenValue{
			"identifier": {{System: "urn:other", Code: "urn:test|demo"}},
		},
	}
	assertMatch(t, tr, v, nil, []string{"exact-sys-code", "pipe-code", "sys-code-not", "sys-only"})

	// System itself contains '|': search splits on first '|' so system="a|b", code="c" must NOT match a|b|c.
	vPipeSys := Values{
		Tokens: map[string][]TokenValue{
			"identifier": {{System: "a|b", Code: "c"}},
		},
	}
	assertMatch(t, tr, vPipeSys, nil, []string{"sys-code-not"})
}

func TestRoundPgDecimal6AndNumericParity(t *testing.T) {
	cases := []struct {
		in   float64
		want float64
	}{
		{0.00012450001245000123 - 0.00012450001245000123*1e-7, 0.000125},
		{0.00012450001245000123 + 0.00012450001245000123*1e-7, 0.000125},
		{-0.0001245, -0.000125},
		{0.9999995, 1.0},
		{9.9999995, 10.0},
		{-0.0000001, 0},
		{65 - 65*1e-7, 64.999994},
		{65 + 65*1e-7, 65.000007},
	}
	for _, tc := range cases {
		if got := roundPgDecimal6(tc.in); got != tc.want {
			t.Errorf("roundPgDecimal6(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}

	reg := fullTestRegistry()
	ext := index.New(reg)
	tr := New("Observation")
	tr.Put("qty-124", mustParse(t, reg, "Observation?value-quantity=0.000124"))
	tr.Put("qty-125", mustParse(t, reg, "Observation?value-quantity=0.000125"))
	tr.Put("comp-124", mustParse(t, reg, "Observation?code-value-quantity=demo$0.000124"))
	tr.Put("comp-125", mustParse(t, reg, "Observation?code-value-quantity=demo$0.000125"))

	obs := map[string]any{
		"resourceType":  "Observation",
		"id":            "o-round",
		"status":        "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "urn:test", "code": "demo"}}},
		"valueQuantity": map[string]any{"value": 0.00012450001245000123},
	}
	v := ExtractValues(ext, "Observation", "o-round", obs, time.Now().UTC())
	assertMatch(t, tr, v, nil, []string{"comp-125", "qty-125"})
}

func TestMatchNonMaterializedCompositesAndIDModifiersInGo(t *testing.T) {
	reg := fullTestRegistry()
	ext := index.New(reg)
	tr := New("Observation")
	tr.Put("comp-str-hit", mustParse(t, reg, "Observation?code-value-string=demo$ready"))
	tr.Put("comp-str-miss", mustParse(t, reg, "Observation?code-value-string=demo$other"))
	tr.Put("comp-con-hit", mustParse(t, reg, "Observation?code-value-concept=demo$266919005"))
	tr.Put("comp-con-miss", mustParse(t, reg, "Observation?code-value-concept=demo$999"))
	tr.Put("id-text-hit", mustParse(t, reg, "Observation?_id:text=obs-1"))
	tr.Put("id-text-miss", mustParse(t, reg, "Observation?_id:text=obs-2"))

	obs := map[string]any{
		"resourceType":         "Observation",
		"id":                   "obs-1",
		"status":               "final",
		"code":                 map[string]any{"coding": []any{map[string]any{"code": "demo"}}},
		"valueString":          "ready now",
		"valueCodeableConcept": map[string]any{"coding": []any{map[string]any{"system": "http://snomed.info/sct", "code": "266919005"}}},
	}
	v := ExtractValues(ext, "Observation", "obs-1", obs, time.Now().UTC())
	// Fallback is nil: all of these must be decided purely in Go (and thus work on deletes).
	assertMatch(t, tr, v, nil, []string{"comp-con-hit", "comp-str-hit", "id-text-hit"})
}

func TestUnmarshalProtoV1Upgrade(t *testing.T) {
	// Construct a legacy format_version=1 blob containing untrimmed values,
	// an escaped comma, a token with '|', and an absolute versioned reference.
	v1 := &pb.SubscriptionTree{
		FormatVersion: 1,
		ResourceType:  "Observation",
		Subscriptions: []*pb.Subscription{
			{
				Id: "sub-trim-tok",
				Predicates: []*pb.LevelPredicate{{
					LevelKey: "status", LevelType: "token",
					Predicate: &pb.Predicate{Hashable: true, Terms: []*pb.Term{{Clauses: []*pb.Clause{{Values: []string{" final "}}}}}},
				}},
			},
			{
				Id: "sub-pipe-tok",
				Predicates: []*pb.LevelPredicate{{
					LevelKey: "identifier", LevelType: "token",
					Predicate: &pb.Predicate{Hashable: true, Terms: []*pb.Term{{Clauses: []*pb.Clause{{Values: []string{"urn:test|demo"}}}}}},
				}},
			},
			{
				Id: "sub-abs-ref",
				Predicates: []*pb.LevelPredicate{{
					LevelKey: "subject", LevelType: "reference",
					Predicate: &pb.Predicate{Hashable: true, Terms: []*pb.Term{{Clauses: []*pb.Clause{{Values: []string{"https://example.org/fhir/Patient/42/_history/2"}}}}}},
				}},
			},
			{
				Id: "sub-escaped-comma",
				Predicates: []*pb.LevelPredicate{{
					LevelKey: "value-string", LevelType: "string",
					Predicate: &pb.Predicate{Hashable: false, Terms: []*pb.Term{{Modifier: "exact", Clauses: []*pb.Clause{{Values: []string{`Nobody\,Ready`}}}}}},
				}},
			},
		},
	}
	raw, err := proto.Marshal(v1)
	if err != nil {
		t.Fatalf("marshal v1: %v", err)
	}
	tr, err := UnmarshalProto("Observation", raw)
	if err != nil {
		t.Fatalf("UnmarshalProto v1: %v", err)
	}
	checkInvariants(t, tr)

	v := Values{
		Tokens: map[string][]TokenValue{
			"status":     {{Code: "final"}},
			"identifier": {{System: "urn:other", Code: "urn:test|demo"}},
		},
		References: map[string][]ReferenceValue{
			"subject": {{TargetType: "Patient", TargetID: "42"}},
		},
		Strings: map[string][]StringValue{
			"value-string": {{Exact: "Ready", Lower: "ready"}},
		},
	}
	// sub-pipe-tok must NOT match (A1 collision fixed on upgrade); the other 3 must match.
	assertMatch(t, tr, v, nil, []string{"sub-abs-ref", "sub-escaped-comma", "sub-trim-tok"})
}
