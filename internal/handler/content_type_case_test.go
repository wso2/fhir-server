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
	"testing"
)

// RFC 2045 §5.1 makes media type and subtype names case-insensitive, so a
// client or proxy that changes the case of Content-Type must still reach the
// JSON path instead of a 415 (#92).
func TestContentTypeCaseIsIgnored(t *testing.T) {
	for _, contentType := range []string{
		"application/fhir+json",
		"Application/FHIR+JSON",
		"APPLICATION/FHIR+JSON; charset=utf-8",
	} {
		t.Run(contentType, func(t *testing.T) {
			created := false
			h := newRouter(&mockStore{createFn: func(_ context.Context, rt string, body map[string]any) (map[string]any, error) {
				created = true
				body["id"] = "p1"
				return body, nil
			}})

			w := doWithCT(t, h, http.MethodPost, "/fhir/r4/Patient",
				map[string]any{"resourceType": "Patient"}, contentType)

			if w.Code == http.StatusUnsupportedMediaType {
				t.Fatalf("Content-Type %q was refused with 415: %s", contentType, w.Body.String())
			}
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, body = %s; want 201", w.Code, w.Body.String())
			}
			if !created {
				t.Error("the store was never asked to create the resource")
			}
		})
	}
}

// A JSON Patch document sent with an upper-case media type must take the
// RFC 6902 path. Read as a merge patch instead, the array body fails to decode
// and the request is refused (#92).
func TestJSONPatchContentTypeCaseIsIgnored(t *testing.T) {
	h := newRouter(&mockStore{
		readFn: func(_ context.Context, rt, id string) (map[string]any, error) {
			return map[string]any{"resourceType": rt, "id": id, "active": false}, nil
		},
		updateFn: func(_ context.Context, rt, id string, body map[string]any, _ int) (map[string]any, error) {
			return body, nil
		},
	})

	w := doWithCT(t, h, http.MethodPatch, "/fhir/r4/Patient/p1",
		[]map[string]any{{"op": "add", "path": "/active", "value": true}},
		"Application/JSON-PATCH+JSON")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s; want 200", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"active":true`) {
		t.Errorf("the JSON Patch was not applied: %s", w.Body.String())
	}
}
