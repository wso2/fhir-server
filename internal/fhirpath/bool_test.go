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

func TestEvaluateBool_Exists(t *testing.T) {
	r := map[string]any{"resourceType": "Patient", "id": "p1", "active": true}
	cases := []struct {
		expr string
		want bool
	}{
		{"active.exists()", true},
		{"gender.exists()", false},
		{"active.empty()", false},
		{"gender.empty()", true},
	}
	for _, tc := range cases {
		got, err := EvaluateBool(tc.expr, r)
		if err != nil {
			t.Errorf("%s: %v", tc.expr, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.expr, got, tc.want)
		}
	}
}

func TestEvaluateBool_Implies(t *testing.T) {
	r := map[string]any{"resourceType": "Patient", "id": "p1", "name": []any{map[string]any{"family": "Smith"}}}
	// name.exists() implies name.exists() — true
	ok, err := EvaluateBool("name.exists() implies name.exists()", r)
	if err != nil || !ok {
		t.Errorf("true implies true: got %v %v", ok, err)
	}
	// gender.exists() implies name.exists() — vacuously true (left is false)
	ok, err = EvaluateBool("gender.exists() implies name.exists()", r)
	if err != nil || !ok {
		t.Errorf("false implies true: got %v %v", ok, err)
	}
	// name.exists() implies gender.exists() — false (right is false)
	ok, err = EvaluateBool("name.exists() implies gender.exists()", r)
	if err != nil || ok {
		t.Errorf("true implies false: got %v %v", ok, err)
	}
}

func TestEvaluateBool_AndOr(t *testing.T) {
	r := map[string]any{"resourceType": "Patient", "id": "p1", "active": true, "name": []any{map[string]any{"family": "S"}}}
	ok, _ := EvaluateBool("active.exists() and name.exists()", r)
	if !ok {
		t.Error("true and true should be true")
	}
	ok, _ = EvaluateBool("gender.exists() or name.exists()", r)
	if !ok {
		t.Error("false or true should be true")
	}
	ok, _ = EvaluateBool("gender.exists() or birthDate.exists()", r)
	if ok {
		t.Error("false or false should be false")
	}
}

func TestEvaluateBool_Comparison(t *testing.T) {
	r := map[string]any{"resourceType": "Patient", "id": "p1"}
	// count() comparisons
	ok, _ := EvaluateBool("id.count() = 1", r)
	if !ok {
		t.Error("id.count()=1 should be true")
	}
	ok, _ = EvaluateBool("gender.count() > 0", r)
	if ok {
		t.Error("gender.count()>0 should be false (gender absent)")
	}
}

// Quoted FHIRPath literals must stay one operand. The right-to-left scan used
// to treat the opening quote as another closer, so the operator to its left
// was never split and the whole comparison was evaluated as a path.
// https://hl7.org/fhirpath/N1/#string
// https://hl7.org/fhirpath/N1/#equals
func TestEvaluateBool_QuotedComparison(t *testing.T) {
	male := map[string]any{"resourceType": "Patient", "gender": "male", "family": "Smith"}
	searchset := map[string]any{"resourceType": "Bundle", "type": "searchset", "total": float64(2)}
	history := map[string]any{"resourceType": "Bundle", "type": "history", "total": float64(2)}
	message := map[string]any{"resourceType": "Bundle", "type": "message", "total": float64(1)}
	documentNoTime := map[string]any{"resourceType": "Bundle", "type": "document"}
	document := map[string]any{"resourceType": "Bundle", "type": "document", "timestamp": "2020-01-01T00:00:00Z"}
	collection := map[string]any{"resourceType": "Bundle", "type": "collection"}
	changes := map[string]any{
		"resourceType": "List",
		"mode":         "changes",
		"entry":        []any{map[string]any{"deleted": true}},
	}
	workingDeleted := map[string]any{
		"resourceType": "List",
		"mode":         "working",
		"entry":        []any{map[string]any{"deleted": true}},
	}
	working := map[string]any{"resourceType": "List", "mode": "working"}
	instance := map[string]any{"resourceType": "CapabilityStatement", "kind": "instance"}
	capability := map[string]any{"resourceType": "CapabilityStatement", "kind": "capability"}

	// R4 Bundle bdl-1, bdl-9; List lst-2; CapabilityStatement cpb-14.
	bdl1 := "total.empty() or (type = 'searchset') or (type = 'history')"
	bdl9 := "type = 'document' implies timestamp.exists()"
	lst2 := "mode = 'changes' or entry.deleted.empty()"
	cpb14 := "(kind != 'instance') or implementation.exists()"

	cases := []struct {
		name string
		expr string
		res  map[string]any
		want bool
	}{
		{"gender equals male", "gender = 'male'", male, true},
		{"gender equals female", "gender = 'female'", male, false},
		{"double quoted literal", `gender = "male"`, male, true},
		{"no space around equals", "gender='male'", male, true},
		{"ordering against a literal", "family > 'A'", male, true},
		{"literal contains or", "family = 'Smith and Jones'", map[string]any{"family": "Smith and Jones"}, true},
		{"literal contains equals", "note = 'a = b'", map[string]any{"note": "a = b"}, true},
		{"equals inside matches pattern", "id.matches('a=b')", map[string]any{"id": "a=b"}, true},
		{"bdl-1 searchset with total", bdl1, searchset, true},
		{"bdl-1 history with total", bdl1, history, true},
		{"bdl-1 message with total", bdl1, message, false},
		{"bdl-9 document without timestamp", bdl9, documentNoTime, false},
		{"bdl-9 document with timestamp", bdl9, document, true},
		{"bdl-9 collection implies vacuously", bdl9, collection, true},
		{"lst-2 changes list may delete", lst2, changes, true},
		{"lst-2 working list must not delete", lst2, workingDeleted, false},
		{"lst-2 working list without deletes", lst2, working, true},
		{"cpb-14 instance requires implementation", cpb14, instance, false},
		{"cpb-14 capability does not", cpb14, capability, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvaluateBool(tc.expr, tc.res)
			if err != nil {
				t.Fatalf("%s: %v", tc.expr, err)
			}
			if got != tc.want {
				t.Fatalf("%s = %v, want %v", tc.expr, got, tc.want)
			}
		})
	}
}

func TestEvaluateBool_Matches(t *testing.T) {
	r := map[string]any{"resourceType": "Patient", "id": "P12345"}
	ok, _ := EvaluateBool("id.matches('[A-Z][0-9]+')", r)
	if !ok {
		t.Error("id matching pattern should be true")
	}
}

// Choice-type paths such as value.ofType(Quantity) resolve to the concrete
// key valueQuantity. EvaluatePolymorphic already rewrites them; invariants are
// evaluated through EvaluateBool, which did not, so the lookup used a literal
// "value" key and every polymorphic invariant failed closed.
func TestEvaluateBool_OfTypeOnChoiceType(t *testing.T) {
	obs := map[string]any{
		"resourceType":  "Observation",
		"status":        "final",
		"valueQuantity": map[string]any{"value": 1.5, "unit": "kg"},
	}

	ok, err := EvaluateBool("value.ofType(Quantity).exists()", obs)
	if err != nil {
		t.Fatalf("ofType(Quantity).exists(): %v", err)
	}
	if !ok {
		t.Fatal("value.ofType(Quantity).exists() should be true for valueQuantity")
	}

	// Control: the polymorphic entry point already resolves the same path.
	got, err := EvaluatePolymorphic("value.ofType(Quantity)", obs)
	if err != nil || len(got) == 0 {
		t.Fatalf("control EvaluatePolymorphic: got=%v err=%v", got, err)
	}

	// A choice type that is not present must still be false, not an error.
	ok, err = EvaluateBool("value.ofType(string).exists()", obs)
	if err != nil {
		t.Fatalf("ofType(string).exists(): %v", err)
	}
	if ok {
		t.Fatal("value.ofType(string).exists() should be false when only valueQuantity is present")
	}

	// Non-polymorphic invariants keep working unchanged.
	ok, err = EvaluateBool("status.count() = 1", obs)
	if err != nil || !ok {
		t.Fatalf("status.count() = 1: ok=%v err=%v", ok, err)
	}
	ok, err = EvaluateBool("status.exists()", obs)
	if err != nil || !ok {
		t.Fatalf("status.exists(): ok=%v err=%v", ok, err)
	}
}

// ofType on a field that exists is a type filter, not a choice lookup:
// entry.resource.ofType(Patient) must still select resources by resourceType.
// A boolean choice element carries a value, not just presence: valueBoolean:
// false must evaluate to false, or an invariant over it silently passes.
func TestEvaluateBool_OfTypeBooleanValue(t *testing.T) {
	for _, c := range []struct {
		name string
		val  bool
	}{{"false", false}, {"true", true}} {
		obs := map[string]any{"resourceType": "Observation", "status": "final", "valueBoolean": c.val}
		got, err := EvaluateBool("value.ofType(boolean)", obs)
		if err != nil {
			t.Fatalf("%s: value.ofType(boolean): %v", c.name, err)
		}
		if got != c.val {
			t.Errorf("%s: value.ofType(boolean) = %v, want %v", c.name, got, c.val)
		}
		// Presence is separate from value: exists() is true either way.
		exists, err := EvaluateBool("value.ofType(boolean).exists()", obs)
		if err != nil {
			t.Fatalf("%s: exists(): %v", c.name, err)
		}
		if !exists {
			t.Errorf("%s: value.ofType(boolean).exists() = false, want true", c.name)
		}
	}
}

func TestEvaluateBool_OfTypeFiltersResourceType(t *testing.T) {
	bundle := map[string]any{"resourceType": "Bundle", "id": "b1", "entry": []any{
		map[string]any{"resource": map[string]any{"resourceType": "Composition", "id": "c1"}},
		map[string]any{"resource": map[string]any{"resourceType": "Patient", "id": "p1"}},
	}}
	ok, err := EvaluateBool("entry.resource.ofType(Patient).exists()", bundle)
	if err != nil {
		t.Fatalf("entry.resource.ofType(Patient).exists(): %v", err)
	}
	if !ok {
		t.Fatal("ofType(Patient) should find the Patient entry")
	}
	ok, err = EvaluateBool("entry.resource.ofType(Observation).exists()", bundle)
	if err != nil {
		t.Fatalf("entry.resource.ofType(Observation).exists(): %v", err)
	}
	if ok {
		t.Fatal("ofType(Observation) should not match a Composition or Patient")
	}
}

// A quoted literal that happens to contain ".ofType(" must be evaluated as
// written; the choice lookup must not rewrite text inside string literals.
func TestEvaluateBool_OfTypeMarkerInsideLiteral(t *testing.T) {
	r := map[string]any{"resourceType": "Patient", "id": "a.ofType(b)"}
	ok, err := EvaluateBool("id.startsWith('a.ofType(')", r)
	if err != nil {
		t.Fatalf("startsWith: %v", err)
	}
	if !ok {
		t.Fatal("a literal containing .ofType( must be compared unchanged")
	}
}
