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
	"context"
	"errors"
	"testing"

	"github.com/wso2/fhir-server/internal/searchparam"
)

func patientRegistry() *searchparam.Registry {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{ResourceType: "Patient", ParamName: "identifier", ParamType: "token"})
	return reg
}

// TestConditionalMatch_UnknownParamDoesNotSelect pins that a misspelled
// conditional criterion is an error, not a search that matches every Patient.
// A real criterion plus an unknown one must not be widened by dropping the
// unknown name.
func TestConditionalMatch_UnknownParamDoesNotSelect(t *testing.T) {
	s := New(nil, patientRegistry())
	for _, raw := range []string{
		"identifer=MRN-1",
		"identifier=MRN-1&identifer=MRN-1",
		"identifier:bogus=MRN-1",
	} {
		id, count, err := s.ConditionalMatch(context.Background(), "Patient", raw)
		var unsup *UnsupportedParamError
		if !errors.As(err, &unsup) {
			t.Fatalf("%s: err = %v, want *UnsupportedParamError", raw, err)
		}
		if id != "" || count != 0 {
			t.Fatalf("%s: selected id=%q count=%d; conditional match must not choose a resource", raw, id, count)
		}
	}
}

func TestPlanOps_ConditionalUnknownParamNotSupported(t *testing.T) {
	s := New(nil, patientRegistry())
	body := map[string]any{"resourceType": "Patient"}
	cases := []BundleEntryRequest{
		{Method: "POST", URL: "Patient", IfNoneExist: "identifer=MRN-1", Resource: body},
		{Method: "PUT", URL: "Patient?identifer=MRN-1", Resource: body},
		{Method: "DELETE", URL: "Patient?identifer=MRN-1"},
		{Method: "PUT", URL: "Patient?identifier:bogus=MRN-1", Resource: body},
	}
	for _, e := range cases {
		_, _, err := s.planOps(context.Background(), "", []BundleEntryRequest{e})
		var be *BundleError
		if !errors.As(err, &be) {
			t.Fatalf("%s %s ifNoneExist=%s: err = %v, want *BundleError", e.Method, e.URL, e.IfNoneExist, err)
		}
		if be.HTTPStatus != 400 || be.Code != "not-supported" {
			t.Fatalf("%s %s ifNoneExist=%s: status=%d code=%q diag=%q, want 400 not-supported", e.Method, e.URL, e.IfNoneExist, be.HTTPStatus, be.Code, be.Diagnostics)
		}
	}
}
