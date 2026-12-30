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

package fhirxml

import (
	"reflect"
	"strings"
	"testing"
)

func TestToXML_Patient(t *testing.T) {
	resource := map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"active":       true,
		"gender":       "female",
		"name":         []any{map[string]any{"family": "Smith", "given": []any{"Alice"}}},
	}
	out, err := ToXML(resource)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, `<Patient xmlns="http://hl7.org/fhir">`) {
		t.Errorf("missing Patient root with xmlns: %s", s[:min(len(s), 200)])
	}
	if !strings.Contains(s, `<id value="p1"`) {
		t.Errorf("missing id element: %s", s[:min(len(s), 200)])
	}
	if !strings.Contains(s, `<active value="true"`) {
		t.Errorf("missing active element: %s", s)
	}
	if !strings.Contains(s, `<gender value="female"`) {
		t.Errorf("missing gender element: %s", s)
	}
	if !strings.Contains(s, `<family value="Smith"`) {
		t.Errorf("missing family element: %s", s)
	}
}

func TestFromXML_Patient(t *testing.T) {
	xmlData := `<?xml version="1.0" encoding="UTF-8"?>
<Patient xmlns="http://hl7.org/fhir">
  <id value="p1"/>
  <active value="true"/>
  <gender value="female"/>
  <name>
    <family value="Smith"/>
    <given value="Alice"/>
  </name>
</Patient>`
	m, err := FromXML([]byte(xmlData))
	if err != nil {
		t.Fatal(err)
	}
	if m["resourceType"] != "Patient" {
		t.Errorf("resourceType: got %v", m["resourceType"])
	}
	if m["id"] != "p1" {
		t.Errorf("id: got %v", m["id"])
	}
	// active and gender come from value attributes
	if m["active"] != "true" {
		t.Errorf("active: got %v", m["active"])
	}
	if m["gender"] != "female" {
		t.Errorf("gender: got %v", m["gender"])
	}
	name, _ := m["name"].(map[string]any)
	if name == nil {
		t.Fatal("name not parsed as map")
	}
	if name["family"] != "Smith" {
		t.Errorf("name.family: got %v", name["family"])
	}
}

func TestFromXML_NoSyntheticResourceTypeOnChildren(t *testing.T) {
	// Nested complex elements must NOT receive a synthetic resourceType — only
	// the root resource carries it. Regression for the decodeStarted bug.
	xmlData := `<?xml version="1.0" encoding="UTF-8"?>
<Patient xmlns="http://hl7.org/fhir">
  <name>
    <family value="Smith"/>
  </name>
</Patient>`
	m, err := FromXML([]byte(xmlData))
	if err != nil {
		t.Fatal(err)
	}
	if m["resourceType"] != "Patient" {
		t.Errorf("root resourceType: got %v", m["resourceType"])
	}
	name, _ := m["name"].(map[string]any)
	if name == nil {
		t.Fatalf("name not parsed as object: %T", m["name"])
	}
	if _, ok := name["resourceType"]; ok {
		t.Errorf("nested name element must not have a synthetic resourceType, got %v", name["resourceType"])
	}
	if name["family"] != "Smith" {
		t.Errorf("name.family: got %v", name["family"])
	}
}

func TestRoundTrip(t *testing.T) {
	original := map[string]any{
		"resourceType": "Observation",
		"id":           "obs1",
		"status":       "final",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6", "display": "Systolic BP"}},
			"text":   "Systolic blood pressure",
		},
		"valueQuantity": map[string]any{
			"value":  float64(120),
			"unit":   "mmHg",
			"system": "http://unitsofmeasure.org",
			"code":   "mm[Hg]",
		},
	}
	xmlBytes, err := ToXML(original)
	if err != nil {
		t.Fatal("ToXML:", err)
	}
	back, err := FromXML(xmlBytes)
	if err != nil {
		t.Fatal("FromXML:", err)
	}
	if back["resourceType"] != "Observation" {
		t.Errorf("roundtrip resourceType: got %v", back["resourceType"])
	}
	if back["status"] != "final" {
		t.Errorf("roundtrip status: got %v", back["status"])
	}
}

func TestFromXML_NestedResources(t *testing.T) {
	m, err := FromXML([]byte(`<Bundle xmlns="http://hl7.org/fhir"><type value="transaction"/><entry><resource><Patient><name><family value="A"/></name></Patient></resource></entry></Bundle>`))
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := m["entry"].(map[string]any)
	resource, _ := entry["resource"].(map[string]any)
	if resource["resourceType"] != "Patient" {
		t.Fatalf("entry.resource: want a Patient, got %v", entry["resource"])
	}
	name, _ := resource["name"].(map[string]any)
	if name["family"] != "A" {
		t.Errorf("entry.resource.name.family: got %v", resource["name"])
	}
}

func TestFromXML_EmptyResourceKeepsType(t *testing.T) {
	m, err := FromXML([]byte(`<Bundle xmlns="http://hl7.org/fhir"><type value="collection"/><entry><resource><Patient/></resource></entry></Bundle>`))
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := m["entry"].(map[string]any)
	if resource, _ := entry["resource"].(map[string]any); resource["resourceType"] != "Patient" {
		t.Errorf("entry.resource: want a Patient, got %#v", entry["resource"])
	}
	root, err := FromXML([]byte("<Patient xmlns=\"http://hl7.org/fhir\">\n</Patient>"))
	if err != nil || root["resourceType"] != "Patient" {
		t.Errorf("root: got %v, %v", root, err)
	}
	for _, in := range []string{`<Patient value="x"/>`, `<Patient>text</Patient>`} {
		if got, err := FromXML([]byte(in)); err == nil {
			t.Errorf("%s: want an error, got %v", in, got)
		}
	}
	withValue, err := FromXML([]byte(`<Patient value="x"><id value="p"/></Patient>`))
	if err != nil || withValue["value"] != "x" {
		t.Errorf("value with children: got %v, %v", withValue, err)
	}
}

func TestToXML_NestedResources(t *testing.T) {
	out, err := ToXML(map[string]any{
		"resourceType": "Patient",
		"contained":    []any{map[string]any{"resourceType": "Practitioner", "id": "p1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "<Practitioner") {
		t.Fatalf("contained resource must be wrapped in an element named after its type, got %s", out)
	}
	back, err := FromXML(out)
	if err != nil {
		t.Fatal(err)
	}
	contained, _ := back["contained"].(map[string]any)
	if contained["resourceType"] != "Practitioner" || contained["id"] != "p1" {
		t.Errorf("round trip: got contained %v", back["contained"])
	}
}

func TestFromXML_IDAndExtensionURLAttributes(t *testing.T) {
	m, err := FromXML([]byte(`<Patient xmlns="http://hl7.org/fhir"><id value="p1"/>
  <extension url="http://example.org/race">
    <extension url="text"><valueString value="Asian"/></extension>
  </extension>
  <text><status value="generated"/><div xmlns="http://www.w3.org/1999/xhtml" id="n1">Hello</div></text>
  <contact id="c1"><gender value="male"/></contact>
</Patient>`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"extension": map[string]any{
			"url":       "http://example.org/race",
			"extension": map[string]any{"url": "text", "valueString": "Asian"},
		},
		"text":    map[string]any{"status": "generated", "div": "Hello"},
		"contact": map[string]any{"id": "c1", "gender": "male"},
	}
	if !reflect.DeepEqual(m, want) {
		t.Errorf("got  %v\nwant %v", m, want)
	}
}

func TestToXML_IDAndExtensionURLAttributes(t *testing.T) {
	out, err := ToXML(map[string]any{
		"resourceType":      "Patient",
		"id":                "p1",
		"extension":         []any{map[string]any{"url": "http://example.org/a", "valueString": "x"}},
		"modifierExtension": []any{map[string]any{"url": "http://example.org/b", "valueString": "y"}},
		"contact":           []any{map[string]any{"id": "c1", "gender": "male"}},
		"photo":             []any{map[string]any{"url": "http://example.org/p.png"}},
		"contained":         []any{map[string]any{"resourceType": "Practitioner", "id": "pr1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`<id value="p1">`,
		`<extension url="http://example.org/a">`,
		`<modifierExtension url="http://example.org/b">`,
		`<contact id="c1">`,
		`<url value="http://example.org/p.png">`,
		`<id value="pr1">`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
	for _, bad := range []string{`<url value="http://example.org/a">`, `<url value="http://example.org/b">`, `<id value="c1">`} {
		if strings.Contains(string(out), bad) {
			t.Errorf("unexpected %s in %s", bad, out)
		}
	}
}

func TestToXML_RejectsInvalidElementName(t *testing.T) {
	cases := []map[string]any{
		{"resourceType": "Patient", "injected><forged": "x"},
		{"resourceType": "Patient", "name;evil": "x"},
		{"resourceType": "Pat ient"},
		{"resourceType": "Patient?><!--"},
	}
	for _, resource := range cases {
		out, err := ToXML(resource)
		if err == nil {
			t.Errorf("ToXML(%v): expected error for illegal name, got output %q", resource, out)
		}
	}
}

func TestToXML_AllowsNormalNames(t *testing.T) {
	resource := map[string]any{
		"resourceType": "Patient",
		"active":       true,
		"name":         []any{map[string]any{"family": "Smith"}},
	}
	if _, err := ToXML(resource); err != nil {
		t.Fatalf("ToXML of a normal resource must succeed: %v", err)
	}
}

func TestFromXML_RejectsExcessiveNesting(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<Patient xmlns="http://hl7.org/fhir">`)
	const depth = maxXMLDepth + 50
	for i := 0; i < depth; i++ {
		b.WriteString("<x>")
	}
	for i := 0; i < depth; i++ {
		b.WriteString("</x>")
	}
	b.WriteString(`</Patient>`)

	if _, err := FromXML([]byte(b.String())); err == nil {
		t.Fatal("FromXML: expected an error for input past the depth limit, got nil")
	}
}

func TestFromXML_AllowsReasonableNesting(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<Patient xmlns="http://hl7.org/fhir">`)
	const depth = 20
	for i := 0; i < depth; i++ {
		b.WriteString("<x>")
	}
	b.WriteString(`<family value="Smith"/>`)
	for i := 0; i < depth; i++ {
		b.WriteString("</x>")
	}
	b.WriteString(`</Patient>`)

	if _, err := FromXML([]byte(b.String())); err != nil {
		t.Fatalf("FromXML of moderately nested input must succeed: %v", err)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
