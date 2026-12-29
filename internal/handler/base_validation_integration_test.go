//go:build integration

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

package handler_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"net/http/httptest"

	"github.com/wso2/fhir-server/internal/basedef"
	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/testutil"
)

// baseValidationServer builds a server with the base R4 definitions loaded.
func baseValidationServer(t *testing.T, opts ...handler.Options) *httptest.Server {
	t.Helper()
	pool := testutil.MustSeededDB(t)
	if _, err := basedef.Load(context.Background(), pool, true); err != nil {
		t.Fatalf("load base definitions: %v", err)
	}
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	var ready atomic.Int32
	ready.Store(1)
	srv := httptest.NewServer(handler.NewRouter(s, pool, reg, "http://test-server/fhir/r4", &ready, opts...))
	t.Cleanup(srv.Close)
	return srv
}

// $validate must coerce XML/Turtle primitives before base type-checking, exactly
// like the write paths — otherwise a boolean/integer arriving as a string is
// falsely rejected. Both formats are checked against the loaded base definitions.
func TestIntegration_Validate_CoercesStructuredPrimitives(t *testing.T) {
	srv := baseValidationServer(t)

	post := func(name, contentType, body string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/fhir/r4/Patient/$validate", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s $validate: %v", name, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s $validate: want 200 (valid), got %d: %v", name, resp.StatusCode, iJSON(t, resp))
		}
	}

	// XML: active (boolean) and multipleBirthInteger (integer) arrive as strings
	// from the decoder; without coercion base type-checking would reject them.
	post("XML", "application/fhir+xml", `<?xml version="1.0" encoding="UTF-8"?>
<Patient xmlns="http://hl7.org/fhir">
  <active value="true"/>
  <multipleBirthInteger value="3"/>
</Patient>`)

	// Turtle: the same resource in FHIR Turtle.
	post("Turtle", "application/fhir+turtle",
		"@prefix fhir: <http://hl7.org/fhir/> .\n[ a fhir:Patient ;\n  fhir:active true ;\n  fhir:multipleBirthInteger 3 ] .\n")
}

// An Observation missing the required status is rejected by base validation
// even though no profile is supplied. code is present so this isolates base
// validation from the legacy validateRequiredFields check (which only requires
// Observation.code).
func TestIntegration_BaseValidation_RejectsMissingRequired(t *testing.T) {
	srv := baseValidationServer(t)

	resp := iDo(t, srv, http.MethodPost, "/fhir/r4/Observation",
		map[string]any{
			"resourceType": "Observation",
			"code":         map[string]any{"text": "heart rate"},
		})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		body := iJSON(t, resp)
		t.Fatalf("want 422 for Observation without status, got %d: %v", resp.StatusCode, body)
	}
	resp.Body.Close()
}

// A structurally valid Observation (status + code present) is accepted.
func TestIntegration_BaseValidation_AcceptsValid(t *testing.T) {
	srv := baseValidationServer(t)

	resp := iDo(t, srv, http.MethodPost, "/fhir/r4/Observation",
		map[string]any{
			"resourceType": "Observation",
			"status":       "final",
			"code":         map[string]any{"text": "heart rate"},
		})
	if resp.StatusCode != http.StatusCreated {
		body := iJSON(t, resp)
		t.Fatalf("want 201 for valid Observation, got %d: %v", resp.StatusCode, body)
	}
	resp.Body.Close()
}

// A choice-type element (Immunization.occurrence[x]) satisfies its required
// cardinality through a concrete variant, so a valid Immunization is accepted.
func TestIntegration_BaseValidation_ChoiceTypeAccepted(t *testing.T) {
	srv := baseValidationServer(t)

	resp := iDo(t, srv, http.MethodPost, "/fhir/r4/Immunization",
		map[string]any{
			"resourceType":       "Immunization",
			"status":             "completed",
			"vaccineCode":        map[string]any{"text": "COVID-19"},
			"patient":            map[string]any{"reference": "Patient/x"},
			"occurrenceDateTime": "2026-01-01",
		})
	if resp.StatusCode != http.StatusCreated {
		body := iJSON(t, resp)
		t.Fatalf("want 201 for valid Immunization with occurrenceDateTime, got %d: %v", resp.StatusCode, body)
	}
	resp.Body.Close()
}

// With base validation disabled, an Observation missing only status (code
// present, so the legacy required-field check passes) is accepted.
func TestIntegration_BaseValidation_Disabled(t *testing.T) {
	srv := baseValidationServer(t, handler.Options{DisableBaseValidation: true})

	resp := iDo(t, srv, http.MethodPost, "/fhir/r4/Observation",
		map[string]any{
			"resourceType": "Observation",
			"code":         map[string]any{"text": "heart rate"},
		})
	if resp.StatusCode != http.StatusCreated {
		body := iJSON(t, resp)
		t.Fatalf("want 201 when base validation disabled, got %d: %v", resp.StatusCode, body)
	}
	resp.Body.Close()

	// $validate must also honor the disable flag: a bare Observation (missing
	// status) is reported valid because base validation is off.
	resp = iDo(t, srv, http.MethodPost, "/fhir/r4/Observation/$validate",
		map[string]any{"resourceType": "Observation"})
	if resp.StatusCode != http.StatusOK {
		body := iJSON(t, resp)
		t.Fatalf("want 200 from $validate when base validation disabled, got %d: %v", resp.StatusCode, body)
	}
	resp.Body.Close()
}

// $validate reports base structural problems without a profile.
func TestIntegration_BaseValidation_ValidateOperation(t *testing.T) {
	srv := baseValidationServer(t)

	resp := iDo(t, srv, http.MethodPost, "/fhir/r4/Observation/$validate",
		map[string]any{"resourceType": "Observation"})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		body := iJSON(t, resp)
		t.Fatalf("want 422 from $validate for invalid Observation, got %d: %v", resp.StatusCode, body)
	}
	resp.Body.Close()
}

func TestIntegration_FHIRPatch_AddByName(t *testing.T) {
	add := func(name string, value map[string]any) map[string]any {
		return map[string]any{"name": "operation", "part": []any{
			map[string]any{"name": "type", "valueCode": "add"},
			map[string]any{"name": "path", "valueString": "Patient"},
			map[string]any{"name": "name", "valueString": name},
			value,
		}}
	}
	phone := func(number string) map[string]any {
		return map[string]any{"name": "value", "valueContactPoint": map[string]any{"value": number}}
	}
	for label, newServer := range map[string]func(*testing.T) *httptest.Server{
		"definitions loaded":     func(t *testing.T) *httptest.Server { return baseValidationServer(t) },
		"definitions not loaded": newRealServer,
	} {
		t.Run(label, func(t *testing.T) {
			srv := newServer(t)
			id, _ := iCreate(t, srv, "Patient", map[string]any{"resourceType": "Patient", "gender": "female"})
			resp := iDo(t, srv, http.MethodPatch, "/fhir/r4/Patient/"+id, map[string]any{
				"resourceType": "Parameters",
				"parameter": []any{
					add("birthDate", map[string]any{"name": "value", "valueDate": "1930-01-01"}),
					add("telecom", phone("555-0100")),
					add("telecom", phone("555-0101")),
				},
			})
			got := iJSON(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("want 200, got %d: %v", resp.StatusCode, got)
			}
			if got["birthDate"] != "1930-01-01" {
				t.Errorf("birthDate: got %v", got["birthDate"])
			}
			if telecom, _ := got["telecom"].([]any); len(telecom) != 2 {
				t.Errorf("telecom: got %v, want a list with two entries", got["telecom"])
			}
		})
	}
}

func TestIntegration_FHIRPatch_LeavesOtherElements(t *testing.T) {
	srv := baseValidationServer(t, handler.Options{DisableBaseValidation: true})
	id, _ := iCreate(t, srv, "Patient", map[string]any{"resourceType": "Patient", "active": "false", "gender": "female"})
	resp := iDo(t, srv, http.MethodPatch, "/fhir/r4/Patient/"+id, map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{"name": "operation", "part": []any{
			map[string]any{"name": "type", "valueCode": "replace"},
			map[string]any{"name": "path", "valueString": "Patient.gender"},
			map[string]any{"name": "value", "valueCode": "male"},
		}}},
	})
	got := iJSON(t, resp)
	if got["gender"] != "male" || got["active"] != "false" {
		t.Errorf("want only gender changed, got gender=%v active=%v (%T)", got["gender"], got["active"], got["active"])
	}
}
