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

package fhirttl

import (
	"strings"
	"testing"
)

func TestToTurtle_Basic(t *testing.T) {
	r := map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"active":       true,
		"gender":       "female",
		"name":         []any{map[string]any{"family": "Smith"}},
	}
	out, err := ToTurtle(r)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "a fhir:Patient") {
		t.Errorf("missing type: %s", s)
	}
	if !strings.Contains(s, `fhir:gender "female"`) {
		t.Errorf("missing gender: %s", s)
	}
	if !strings.Contains(s, "fhir:active true") {
		t.Errorf("missing active: %s", s)
	}
}

func TestToTurtle_AllowsPrimitiveExtensionKeys(t *testing.T) {
	// Underscore-prefixed keys hold FHIR primitive extensions (valid, storable);
	// they must serialize and round-trip, not be rejected as illegal names.
	r := map[string]any{
		"resourceType": "Patient",
		"birthDate":    "2020-01-01",
		"_birthDate": map[string]any{
			"extension": []any{map[string]any{
				"url":       "http://hl7.org/fhir/StructureDefinition/data-absent-reason",
				"valueCode": "unknown",
			}},
		},
	}
	out, err := ToTurtle(r)
	if err != nil {
		t.Fatalf("primitive-extension key must serialize, got error: %v", err)
	}
	if !strings.Contains(string(out), "fhir:_birthDate") {
		t.Errorf("expected fhir:_birthDate predicate in output:\n%s", out)
	}
	back, err := FromTurtle(out)
	if err != nil {
		t.Fatalf("FromTurtle: %v", err)
	}
	if _, ok := back["_birthDate"].(map[string]any); !ok {
		t.Errorf("_birthDate should round-trip as an object, got %T", back["_birthDate"])
	}
}

func TestToTurtle_RejectsInvalidNames(t *testing.T) {
	cases := []map[string]any{
		{"resourceType": `Patient . fhir:injected "pwned"`, "name": []any{map[string]any{"family": "x"}}},
		{"resourceType": "Patient", `injected ; fhir:x "y"`: "z"},
		{"resourceType": "Patient", "name": []any{map[string]any{`family ] . fhir:evil "z"`: "x"}}},
		// A leading underscore is allowed, but must not be a hole for injection.
		{"resourceType": "Patient", `_status ; fhir:evil "x"`: "z"},
	}
	for _, r := range cases {
		if out, err := ToTurtle(r); err == nil {
			t.Errorf("ToTurtle(%v): expected error for illegal name, got output %q", r, out)
		}
	}
}

func TestFromTurtle_RejectsExcessiveNesting(t *testing.T) {
	var b strings.Builder
	b.WriteString("@prefix fhir: <http://hl7.org/fhir/> .\n[ a fhir:Patient ; fhir:x ")
	const depth = maxTurtleDepth + 50
	for i := 0; i < depth; i++ {
		b.WriteString("( ")
	}
	b.WriteString(`"v"`)
	for i := 0; i < depth; i++ {
		b.WriteString(" )")
	}
	b.WriteString(" ] .\n")

	if _, err := FromTurtle([]byte(b.String())); err == nil {
		t.Fatal("FromTurtle: expected an error for input past the depth limit, got nil")
	}
}

func TestTurtle_RoundTrip(t *testing.T) {
	original := map[string]any{
		"resourceType": "Observation",
		"id":           "obs1",
		"status":       "final",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6"}},
			"text":   "Systolic BP",
		},
		"valueQuantity": map[string]any{"value": float64(120), "unit": "mmHg"},
	}
	ttl, err := ToTurtle(original)
	if err != nil {
		t.Fatal("ToTurtle:", err)
	}
	back, err := FromTurtle(ttl)
	if err != nil {
		t.Fatalf("FromTurtle: %v\n--- turtle ---\n%s", err, string(ttl))
	}
	if back["resourceType"] != "Observation" {
		t.Errorf("resourceType: got %v", back["resourceType"])
	}
	if back["status"] != "final" {
		t.Errorf("status: got %v", back["status"])
	}
	code, _ := back["code"].(map[string]any)
	if code == nil {
		t.Fatalf("code not parsed as object: %T", back["code"])
	}
	if code["text"] != "Systolic BP" {
		t.Errorf("code.text: got %v", code["text"])
	}
	coding, _ := code["coding"].([]any)
	if len(coding) != 1 {
		t.Fatalf("coding: got %d entries", len(coding))
	}
	c0, _ := coding[0].(map[string]any)
	if c0["code"] != "8480-6" {
		t.Errorf("coding[0].code: got %v", c0["code"])
	}
	vq, _ := back["valueQuantity"].(map[string]any)
	if vq == nil || vq["value"] != float64(120) {
		t.Errorf("valueQuantity.value: got %v", back["valueQuantity"])
	}
}

func TestToTurtle_GoIntegersAndStringLists(t *testing.T) {
	out, err := ToTurtle(map[string]any{
		"resourceType": "Bundle",
		"total":        1234567,
		"limit":        int64(50),
		"format":       []string{"json", `a"b`},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"fhir:total 1234567", "fhir:limit 50", `fhir:format ( "json" "a\"b" )`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
}
