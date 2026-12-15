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

package fhirpath

import "testing"

// Index notation selects a single element. It used to be stripped, so
// Bundle.entry[0].resource returned every entry.
func TestEvaluate_IndexNotation(t *testing.T) {
	b := map[string]any{"resourceType": "Bundle", "id": "b1", "entry": []any{
		map[string]any{"resource": map[string]any{"resourceType": "Composition", "id": "c1"}},
		map[string]any{"resource": map[string]any{"resourceType": "Patient", "id": "p1"}},
	}}
	v, err := Evaluate("Bundle.entry[0].resource", b)
	if err != nil {
		t.Fatalf("entry[0]: %v", err)
	}
	if len(v) != 1 {
		t.Fatalf("entry[0].resource returned %d values, want 1: %v", len(v), v)
	}
	if m, _ := v[0].(map[string]any); m["id"] != "c1" {
		t.Errorf("entry[0].resource = %v, want the Composition c1", v[0])
	}

	v, err = Evaluate("Bundle.entry[1].resource", b)
	if err != nil {
		t.Fatalf("entry[1]: %v", err)
	}
	if len(v) != 1 {
		t.Fatalf("entry[1].resource returned %d values, want 1", len(v))
	}

	v, err = Evaluate("Bundle.entry[5].resource", b)
	if err != nil {
		t.Fatalf("out-of-range index should not error: %v", err)
	}
	if len(v) != 0 {
		t.Errorf("out-of-range index returned %v, want empty", v)
	}
}
