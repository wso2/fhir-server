//go:build integration

// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package handler_test

import (
	"net/http"
	"strings"
	"testing"
)

// One tenant's SearchParameter must not change how another tenant's resources
// are indexed. Before the fix, a SearchParameter reusing a built-in code
// replaced the definition in the registry every tenant shares (the database
// kept the built-in row), so patients written afterwards in any tenant went
// missing from that search.
func TestIntegration_SearchParameterCannotOverrideBuiltInAcrossTenants(t *testing.T) {
	srv, reg := newServerWithRegistry(t)

	createPatient := func(mrn string) {
		t.Helper()
		resp := iDo(t, srv, http.MethodPost, "/t/tenant-b/fhir/r4/Patient", map[string]any{
			"resourceType": "Patient",
			"gender":       "female",
			"identifier":   []any{map[string]any{"system": "urn:mrn", "value": mrn}},
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create patient %s: status %d", mrn, resp.StatusCode)
		}
		resp.Body.Close()
	}
	found := func(mrn string) float64 {
		t.Helper()
		resp := iDo(t, srv, http.MethodGet, "/t/tenant-b/fhir/r4/Patient?identifier=urn:mrn|"+mrn+"&_summary=count", nil)
		m := iJSON(t, resp)
		total, _ := m["total"].(float64)
		return total
	}
	builtIn, _ := reg.Lookup("Patient", "identifier")

	createPatient("MRN-1")

	attacks := []struct {
		name   string
		method string
		path   string
		body   map[string]any
	}{
		{"create, wrong expression", http.MethodPost, "/t/tenant-a/fhir/r4/SearchParameter", map[string]any{
			"resourceType": "SearchParameter", "url": "http://example.com/sp/a", "name": "a", "status": "active",
			"description": "a", "code": "identifier", "base": []any{"Patient"}, "type": "token", "expression": "Patient.gender",
		}},
		{"create, wrong type", http.MethodPost, "/t/tenant-a/fhir/r4/SearchParameter", map[string]any{
			"resourceType": "SearchParameter", "url": "http://example.com/sp/b", "name": "b", "status": "active",
			"description": "b", "code": "identifier", "base": []any{"Patient"}, "type": "string", "expression": "Patient.identifier.value",
		}},
		{"transaction Bundle", http.MethodPost, "/t/tenant-a/fhir/r4", map[string]any{
			"resourceType": "Bundle", "type": "transaction",
			"entry": []any{map[string]any{
				"request": map[string]any{"method": "POST", "url": "SearchParameter"},
				"resource": map[string]any{
					"resourceType": "SearchParameter", "url": "http://example.com/sp/c", "name": "c", "status": "active",
					"description": "c", "code": "identifier", "base": []any{"Patient"}, "type": "token", "expression": "Patient.gender",
				},
			}},
		}},
		{"conditional delete, wrong expression", http.MethodDelete, "/t/tenant-a/fhir/r4/SearchParameter?url=http://example.com/sp/a", nil},
		{"conditional delete, wrong type", http.MethodDelete, "/t/tenant-a/fhir/r4/SearchParameter?url=http://example.com/sp/b", nil},
	}
	for i, a := range attacks {
		resp := iDo(t, srv, a.method, a.path, a.body)
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			t.Fatalf("%s: status %d", a.name, resp.StatusCode)
		}
		if def, ok := reg.Lookup("Patient", "identifier"); !ok || def.FHIRPath != builtIn.FHIRPath || def.ParamType != builtIn.ParamType {
			t.Errorf("%s: Patient.identifier = %+v, %v; want the built-in %+v", a.name, def, ok, builtIn)
		}
		mrn := "MRN-after-" + string(rune('a'+i))
		createPatient(mrn)
		if n := found(mrn); n != 1 {
			t.Errorf("%s: tenant-b patient %s found %v times by identifier, want 1", a.name, mrn, n)
		}
		if n := found("MRN-1"); n != 1 {
			t.Errorf("%s: tenant-b patient MRN-1 found %v times by identifier, want 1", a.name, n)
		}
	}
}

// A custom SearchParameter belongs to the tenant that created it. Another
// tenant posting or deleting a SearchParameter with the same code must not
// change how the owner's resources are indexed.
func TestIntegration_SearchParameterCannotChangeOtherTenantsCustomParameter(t *testing.T) {
	srv, _ := newServerWithRegistry(t)

	sp := func(id, expr string) map[string]any {
		return map[string]any{
			"resourceType": "SearchParameter", "id": id, "url": "http://example.com/sp/" + id, "name": id,
			"status": "active", "description": id, "code": "nickname", "base": []any{"Patient"},
			"type": "string", "expression": expr,
		}
	}
	put := func(path string, body map[string]any) {
		t.Helper()
		resp := iDo(t, srv, http.MethodPut, path, body)
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			t.Fatalf("PUT %s: status %d", path, resp.StatusCode)
		}
	}
	patient := func(id string) {
		t.Helper()
		put("/t/tenant-a/fhir/r4/Patient/"+id, map[string]any{
			"resourceType": "Patient", "id": id,
			"name": []any{map[string]any{"given": []any{"Zed"}, "family": "Other"}},
		})
	}
	found := func(step string, want ...string) {
		t.Helper()
		m := iJSON(t, iDo(t, srv, http.MethodGet, "/t/tenant-a/fhir/r4/Patient?nickname=Zed&_sort=_id", nil))
		var got []string
		entries, _ := m["entry"].([]any)
		for _, e := range entries {
			res, _ := e.(map[string]any)["resource"].(map[string]any)
			id, _ := res["id"].(string)
			got = append(got, id)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: tenant-a nickname=Zed found %v, want %v", step, got, want)
		}
	}

	put("/t/tenant-a/fhir/r4/SearchParameter/sp-a", sp("sp-a", "Patient.name.given"))
	patient("n1")
	found("tenant-a's parameter", "n1")

	put("/t/tenant-b/fhir/r4/SearchParameter/sp-b", sp("sp-b", "Patient.name.family"))
	patient("n2")
	found("after tenant-b creates the same code", "n1", "n2")

	resp := iDo(t, srv, http.MethodDelete, "/t/tenant-b/fhir/r4/SearchParameter/sp-b", nil)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("tenant-b delete: status %d", resp.StatusCode)
	}
	patient("n3")
	found("after tenant-b deletes its parameter", "n1", "n2", "n3")
}
