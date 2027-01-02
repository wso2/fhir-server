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

package patch

import "testing"

func TestXMLPatch_Replace(t *testing.T) {
	doc := map[string]any{"resourceType": "Patient", "id": "p1", "gender": "female"}
	diff := `<diff xmlns="http://hl7.org/fhir">
	  <replace sel="/f:Patient/f:gender/@value">male</replace>
	</diff>`
	out, err := ApplyXMLPatch(doc, []byte(diff))
	if err != nil {
		t.Fatal(err)
	}
	if out["gender"] != "male" {
		t.Errorf("gender: got %v, want male", out["gender"])
	}
}

func TestXMLPatch_Remove(t *testing.T) {
	doc := map[string]any{"resourceType": "Patient", "id": "p1", "gender": "female", "active": true}
	diff := `<diff><remove sel="/f:Patient/f:active"/></diff>`
	out, err := ApplyXMLPatch(doc, []byte(diff))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["active"]; ok {
		t.Error("active should be removed")
	}
	if out["gender"] != "female" {
		t.Error("gender should survive")
	}
}

func TestXMLPatch_AddElement(t *testing.T) {
	doc := map[string]any{"resourceType": "Patient", "id": "p1"}
	diff := `<diff><add sel="/f:Patient" type="element"><birthDate value="1990-01-01"/></add></diff>`
	out, err := ApplyXMLPatch(doc, []byte(diff))
	if err != nil {
		t.Fatal(err)
	}
	if out["birthDate"] != "1990-01-01" {
		t.Errorf("birthDate: got %v, want 1990-01-01", out["birthDate"])
	}
}

func TestXMLPatch_IndexedPath(t *testing.T) {
	doc := map[string]any{
		"resourceType": "Patient", "id": "p1",
		"name": []any{
			map[string]any{"family": "Smith"},
			map[string]any{"family": "Jones"},
		},
	}
	// Replace the family of the SECOND name (1-based index 2).
	diff := `<diff><replace sel="/f:Patient/f:name[2]/f:family/@value">Brown</replace></diff>`
	out, err := ApplyXMLPatch(doc, []byte(diff))
	if err != nil {
		t.Fatal(err)
	}
	names, _ := out["name"].([]any)
	n1, _ := names[1].(map[string]any)
	if n1["family"] != "Brown" {
		t.Errorf("name[1].family: got %v, want Brown", n1["family"])
	}
	n0, _ := names[0].(map[string]any)
	if n0["family"] != "Smith" {
		t.Error("name[0] should be unchanged")
	}
}

func TestXPathToPointer(t *testing.T) {
	cases := map[string]string{
		"/f:Patient/f:gender/@value":                      "/gender",
		"/f:Patient/f:active":                             "/active",
		"/f:Patient/f:name[1]/f:family/@value":            "/name/0/family",
		"/f:Observation/f:code/f:coding[2]/f:code/@value": "/code/coding/1/code",
	}
	for sel, want := range cases {
		got, err := xpathToPointer(sel)
		if err != nil {
			t.Errorf("%s: %v", sel, err)
			continue
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", sel, got, want)
		}
	}
}

func TestXMLPatch_MalformedDiff(t *testing.T) {
	remove := `<remove sel="/f:Patient/f:gender"/>`
	cases := map[string]string{
		"missing end tag":         `<diff>` + remove,
		"cut off in the next op":  `<diff>` + remove + `<remove sel="/f:Pat`,
		"wrong end tag":           `<diff>` + remove + `</dif>`,
		"bad markup after an op":  `<diff>` + remove + `<<remove sel="/f:Patient/f:active"/></diff>`,
		"remove is never closed":  `<diff><remove sel="/f:Patient/f:gender">`,
		"replace is never closed": `<diff>` + remove + `<replace sel="/f:Patient/f:active/@value">true`,
	}
	for name, diff := range cases {
		t.Run(name, func(t *testing.T) {
			doc := map[string]any{"resourceType": "Patient", "id": "p1", "gender": "female", "active": true}
			out, err := ApplyXMLPatch(doc, []byte(diff))
			if err == nil {
				t.Errorf("want an error, got %v", out)
			}
		})
	}
}
