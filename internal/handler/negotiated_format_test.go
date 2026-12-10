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

package handler

import (
	"net/http/httptest"
	"testing"
)

func TestNegotiatedFormatAcceptCaseInsensitive(t *testing.T) {
	cases := map[string]string{
		"Application/FHIR+XML":  "xml",
		"APPLICATION/XML":       "xml",
		"Text/Turtle":           "turtle",
		"Application/FHIR+JSON": "json",
	}
	for accept, want := range cases {
		r := httptest.NewRequest("GET", "/fhir/r4/Patient/1", nil)
		r.Header.Set("Accept", accept)
		if got := negotiatedFormat(r); got != want {
			t.Errorf("Accept=%q -> %q, want %q", accept, got, want)
		}
	}
}
