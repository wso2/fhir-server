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

func TestNegotiatedFormatAcceptQValues(t *testing.T) {
	cases := map[string]string{
		"application/fhir+json;q=1.0, application/fhir+xml;q=0.5": "json",
		"application/fhir+xml;q=0, application/fhir+json":         "json",
		"application/fhir+xml;q=0":                                "json",
		"text/turtle;q=0.2, */*;q=0.8":                            "json",
		"application/fhir+json;q=0.4, text/turtle;q=0.9":          "turtle",
		"application/fhir+json;q=0.5, application/fhir+xml":       "xml",
		"application/fhir+json, application/fhir+xml":             "xml",
		"application/xml;q=0.9, */*;q=0.8":                        "xml",

		"application/fhir+xml;q=-0.1, application/fhir+json;q=0.5":                                  "xml",
		"application/fhir+xml;q=1e-1, application/fhir+json;q=0.5":                                  "xml",
		"application/fhir+json;q=0, application/fhir+xml;q=0.5, */*;q=1":                            "xml",
		"application/*;q=0.1, */*;q=1, text/turtle;q=0.5":                                           "turtle",
		`application/fhir+xml;profile="https://example.org/a,b";q=0.1, application/fhir+json;q=0.5`: "json",
		`application/fhir+xml;profile="a;q=0;b", application/fhir+json;q=0.5`:                       "xml",
	}
	for accept, want := range cases {
		r := httptest.NewRequest("GET", "/fhir/r4/Patient/1", nil)
		r.Header.Set("Accept", accept)
		if got := negotiatedFormat(r); got != want {
			t.Errorf("Accept=%q -> %q, want %q", accept, got, want)
		}
	}
}

func TestNegotiatedFormatReadsEveryAcceptLine(t *testing.T) {
	r := httptest.NewRequest("GET", "/fhir/r4/Patient/1", nil)
	r.Header.Add("Accept", "application/fhir+json;q=0.5")
	r.Header.Add("Accept", "application/fhir+xml")
	if got := negotiatedFormat(r); got != "xml" {
		t.Errorf("negotiatedFormat = %q, want xml", got)
	}
}
