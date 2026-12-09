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
