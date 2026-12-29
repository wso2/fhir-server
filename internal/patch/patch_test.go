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

import (
	"reflect"
	"testing"
)

func doc() map[string]any {
	return map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"active":       true,
		"gender":       "female",
		"name":         []any{map[string]any{"family": "Smith", "given": []any{"Alice"}}},
	}
}

func TestJSONPatch_Replace(t *testing.T) {
	out, err := ApplyJSONPatch(doc(), []map[string]any{
		{"op": "replace", "path": "/gender", "value": "male"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out["gender"] != "male" {
		t.Errorf("gender: got %v", out["gender"])
	}
	if doc()["gender"] != "female" {
		t.Error("original must not be mutated")
	}
}

func TestJSONPatch_Add_Map(t *testing.T) {
	out, err := ApplyJSONPatch(doc(), []map[string]any{
		{"op": "add", "path": "/birthDate", "value": "1990-01-01"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out["birthDate"] != "1990-01-01" {
		t.Errorf("birthDate: got %v", out["birthDate"])
	}
}

func TestJSONPatch_Add_Array_Append(t *testing.T) {
	out, err := ApplyJSONPatch(doc(), []map[string]any{
		{"op": "add", "path": "/name/-", "value": map[string]any{"family": "Jones"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	names, _ := out["name"].([]any)
	if len(names) != 2 {
		t.Fatalf("expected 2 names, got %d", len(names))
	}
}

func TestJSONPatch_Remove(t *testing.T) {
	out, err := ApplyJSONPatch(doc(), []map[string]any{
		{"op": "remove", "path": "/gender"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["gender"]; ok {
		t.Error("gender should be removed")
	}
}

func TestJSONPatch_Move(t *testing.T) {
	out, err := ApplyJSONPatch(doc(), []map[string]any{
		{"op": "move", "from": "/gender", "path": "/sex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out["sex"] != "female" {
		t.Errorf("sex: got %v", out["sex"])
	}
	if _, ok := out["gender"]; ok {
		t.Error("gender should be gone after move")
	}
}

func TestJSONPatch_Test_Pass(t *testing.T) {
	_, err := ApplyJSONPatch(doc(), []map[string]any{
		{"op": "test", "path": "/gender", "value": "female"},
	})
	if err != nil {
		t.Errorf("test should pass: %v", err)
	}
}

func TestJSONPatch_Test_Fail(t *testing.T) {
	_, err := ApplyJSONPatch(doc(), []map[string]any{
		{"op": "test", "path": "/gender", "value": "male"},
	})
	if err == nil {
		t.Error("test should fail when value doesn't match")
	}
}

func TestFHIRPatch_Replace(t *testing.T) {
	params := map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{
			"name": "operation",
			"part": []any{
				map[string]any{"name": "type", "valueCode": "replace"},
				map[string]any{"name": "path", "valueString": "Patient.gender"},
				map[string]any{"name": "value", "valueString": "male"},
			},
		}},
	}
	out, err := ApplyFHIRPatch(doc(), params, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out["gender"] != "male" {
		t.Errorf("gender: got %v", out["gender"])
	}
}

func TestJSONPatch_RemoveOutOfRange(t *testing.T) {
	// Removing at index == len must error (not panic / out-of-range), while
	// adding at index == len appends. Regression for the parseIndex split.
	d := map[string]any{"resourceType": "Patient", "name": []any{map[string]any{"family": "Smith"}}}

	// remove at index 1 of a length-1 array → out of range error.
	if _, err := ApplyJSONPatch(d, []map[string]any{{"op": "remove", "path": "/name/1"}}); err == nil {
		t.Error("remove at index==len should error")
	}
	// get/test at index 1 → error.
	if _, err := ApplyJSONPatch(d, []map[string]any{{"op": "test", "path": "/name/1", "value": "x"}}); err == nil {
		t.Error("test at index==len should error")
	}
	// add at index 1 (==len) → append, succeeds.
	out, err := ApplyJSONPatch(d, []map[string]any{{"op": "add", "path": "/name/1", "value": map[string]any{"family": "Jones"}}})
	if err != nil {
		t.Fatalf("add at index==len should append, got %v", err)
	}
	if names, _ := out["name"].([]any); len(names) != 2 {
		t.Errorf("expected 2 names after append, got %d", len(names))
	}
}

func TestFHIRPatch_Move(t *testing.T) {
	params := map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{
			"name": "operation",
			"part": []any{
				map[string]any{"name": "type", "valueCode": "move"},
				map[string]any{"name": "path", "valueString": "Patient.name"},
				map[string]any{"name": "source", "valueInteger": float64(0)},
				map[string]any{"name": "index", "valueInteger": float64(1)},
			},
		}},
	}
	d := map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"name": []any{
			map[string]any{"family": "Smith"},
			map[string]any{"family": "Jones"},
		},
	}
	out, err := ApplyFHIRPatch(d, params, nil)
	if err != nil {
		t.Fatal(err)
	}
	names, _ := out["name"].([]any)
	if len(names) != 2 {
		t.Fatalf("expected 2 names after move, got %d", len(names))
	}
	// After moving index 0 to index 1: [Jones, Smith]
	if n0, _ := names[0].(map[string]any); n0["family"] != "Jones" {
		t.Errorf("after move: names[0] should be Jones, got %v", n0["family"])
	}
}

func TestFHIRPatch_Insert(t *testing.T) {
	params := map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{
			"name": "operation",
			"part": []any{
				map[string]any{"name": "type", "valueCode": "insert"},
				map[string]any{"name": "path", "valueString": "Patient.name"},
				map[string]any{"name": "index", "valueInteger": float64(0)},
				map[string]any{"name": "value", "valueHumanName": map[string]any{"family": "New"}},
			},
		}},
	}
	d := map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"name":         []any{map[string]any{"family": "Smith"}},
	}
	out, err := ApplyFHIRPatch(d, params, nil)
	if err != nil {
		t.Fatal(err)
	}
	names, _ := out["name"].([]any)
	if len(names) != 2 {
		t.Fatalf("expected 2 names after insert, got %d", len(names))
	}
	if n0, _ := names[0].(map[string]any); n0["family"] != "New" {
		t.Errorf("after insert at 0: names[0] should be New, got %v", n0["family"])
	}
}

func TestFHIRPatch_Delete(t *testing.T) {
	params := map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{
			"name": "operation",
			"part": []any{
				map[string]any{"name": "type", "valueCode": "delete"},
				map[string]any{"name": "path", "valueString": "Patient.gender"},
			},
		}},
	}
	out, err := ApplyFHIRPatch(doc(), params, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["gender"]; ok {
		t.Error("gender should be deleted")
	}
}

func TestJSONPatch_MissingValueMemberRejected(t *testing.T) {
	for _, name := range []string{"add", "replace", "test"} {
		op := map[string]any{"op": name, "path": "/gender"}
		if _, err := ApplyJSONPatch(doc(), []map[string]any{op}); err == nil {
			t.Errorf("%s without value member: expected error", name)
		}
	}
}

func TestJSONPatch_ExplicitNullValueAllowed(t *testing.T) {
	op := map[string]any{"op": "add", "path": "/sex", "value": nil}
	out, err := ApplyJSONPatch(doc(), []map[string]any{op})
	if err != nil {
		t.Fatalf("explicit null value: %v", err)
	}
	if v, ok := out["sex"]; !ok || v != nil {
		t.Fatalf("sex = %#v (present=%v), want explicit null", v, ok)
	}
}

func TestFHIRPatch_ReplaceRelativePath(t *testing.T) {
	// A FHIRPath without the resource-type prefix is valid in FHIR Patch.
	// Its first segment must not be dropped (#99).
	params := map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{
			"name": "operation",
			"part": []any{
				map[string]any{"name": "type", "valueCode": "replace"},
				map[string]any{"name": "path", "valueString": "name[0].family"},
				map[string]any{"name": "value", "valueString": "Jones"},
			},
		}},
	}
	out, err := ApplyFHIRPatch(doc(), params, nil)
	if err != nil {
		t.Fatal(err)
	}
	names, _ := out["name"].([]any)
	if len(names) != 1 {
		t.Fatalf("expected 1 name, got %d", len(names))
	}
	if n0, _ := names[0].(map[string]any); n0["family"] != "Jones" {
		t.Errorf("name[0].family: got %v, want Jones", n0["family"])
	}
}

func TestFhirPathToPointer(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"Patient.name[0].family", "/name/0/family"},
		{"name[0].family", "/name/0/family"},
		{"name.family", "/name/family"},
		{"extension[0].url", "/extension/0/url"},
		{"active", "/active"},
		{"Patient.active", "/active"},
		{"Patient", ""},
	}
	for _, c := range cases {
		if got := fhirPathToPointer(c.path, "Patient"); got != c.want {
			t.Errorf("fhirPathToPointer(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestFHIRPatch_DeleteNestedArrayElement(t *testing.T) {
	// Deleting from an array that sits inside another array must store the
	// shortened slice, not leave a duplicated last element behind.
	params := map[string]any{
		"resourceType": "Parameters",
		"parameter": []any{map[string]any{
			"name": "operation",
			"part": []any{
				map[string]any{"name": "type", "valueCode": "delete"},
				map[string]any{"name": "path", "valueString": "name[0].given[0]"},
			},
		}},
	}
	d := map[string]any{
		"resourceType": "Patient",
		"name":         []any{map[string]any{"given": []any{"Alice", "Beth"}}},
	}
	out, err := ApplyFHIRPatch(d, params, nil)
	if err != nil {
		t.Fatal(err)
	}
	names, _ := out["name"].([]any)
	if len(names) != 1 {
		t.Fatalf("expected 1 name, got %d", len(names))
	}
	n0, _ := names[0].(map[string]any)
	given, _ := n0["given"].([]any)
	if len(given) != 1 || given[0] != "Beth" {
		t.Errorf("name[0].given: got %v, want [Beth]", given)
	}
}

func TestJSONPatch_MissingPath(t *testing.T) {
	// RFC 6902: test, copy and move must fail when the path does not exist,
	// instead of reading the missing member as null (#91).
	if _, err := jsonPatchGet(doc(), "/missing"); err == nil {
		t.Error("get /missing: expected error")
	}
	ops := []map[string]any{
		{"op": "test", "path": "/missing", "value": nil},
		{"op": "copy", "from": "/missing", "path": "/b"},
		{"op": "move", "from": "/missing", "path": "/b"},
	}
	for _, op := range ops {
		if out, err := ApplyJSONPatch(doc(), []map[string]any{op}); err == nil {
			t.Errorf("%s from /missing: expected error, got %#v", op["op"], out)
		}
	}
}

func TestJSONPatch_Test_PresentNull(t *testing.T) {
	d := doc()
	d["deceasedBoolean"] = nil
	_, err := ApplyJSONPatch(d, []map[string]any{
		{"op": "test", "path": "/deceasedBoolean", "value": nil},
	})
	if err != nil {
		t.Errorf("test on a present null should pass: %v", err)
	}
}

func fhirOp(parts ...any) map[string]any {
	return map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{map[string]any{"name": "operation", "part": parts}},
	}
}

func TestFHIRPatch_AddByName(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"resourceType": "Patient",
			"gender":       "female",
			"name":         []any{map[string]any{"family": "Smith"}},
		}
	}
	cases := []struct {
		label, path, name string
		value             map[string]any
		want              map[string]any // nil when the patch must fail
	}{
		{"new element", "Patient", "birthDate", map[string]any{"name": "value", "valueDate": "1930-01-01"},
			map[string]any{"resourceType": "Patient", "gender": "female", "birthDate": "1930-01-01",
				"name": []any{map[string]any{"family": "Smith"}}}},
		{"nested element", "Patient.name[0]", "text", map[string]any{"name": "value", "valueString": "Ann Smith"},
			map[string]any{"resourceType": "Patient", "gender": "female",
				"name": []any{map[string]any{"family": "Smith", "text": "Ann Smith"}}}},
		{"append to a list", "Patient", "name", map[string]any{"name": "value", "valueHumanName": map[string]any{"family": "Jones"}},
			map[string]any{"resourceType": "Patient", "gender": "female",
				"name": []any{map[string]any{"family": "Smith"}, map[string]any{"family": "Jones"}}}},
		{"existing single element", "Patient", "gender", map[string]any{"name": "value", "valueCode": "male"}, nil},
		{"missing value", "Patient", "contact", map[string]any{"name": "value"}, nil},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			out, err := ApplyFHIRPatch(base(), fhirOp(
				map[string]any{"name": "type", "valueCode": "add"},
				map[string]any{"name": "path", "valueString": c.path},
				map[string]any{"name": "name", "valueString": c.name},
				c.value,
			), nil)
			if c.want == nil {
				if err == nil {
					t.Fatalf("want an error, got %v", out)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(out, c.want) {
				t.Errorf("got %v, want %v", out, c.want)
			}
		})
	}
}

func TestFHIRPatch_AddRepeatingTwice(t *testing.T) {
	add := func(name, value string) any {
		return map[string]any{"name": "operation", "part": []any{
			map[string]any{"name": "type", "valueCode": "add"},
			map[string]any{"name": "path", "valueString": "Patient.name[0]"},
			map[string]any{"name": "name", "valueString": name},
			map[string]any{"name": "value", "valueString": value},
		}}
	}
	repeats := func(_ map[string]any, path []string) bool {
		return reflect.DeepEqual(path, []string{"name", "0", "given"})
	}
	d := map[string]any{"resourceType": "Patient", "name": []any{map[string]any{}}}
	params := map[string]any{"resourceType": "Parameters", "parameter": []any{
		add("given", "Ann"), add("given", "Marie"), add("family", "Smith"),
	}}
	out, err := ApplyFHIRPatch(d, params, repeats)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{map[string]any{"given": []any{"Ann", "Marie"}, "family": "Smith"}}
	if !reflect.DeepEqual(out["name"], want) {
		t.Errorf("name: got %v, want %v", out["name"], want)
	}
}

func TestFHIRPatch_MoveDestination(t *testing.T) {
	cases := []struct {
		label, path         string
		source, destination any
		want                []any // nil when the patch must fail
	}{
		{"positions", "Patient.name", float64(2), float64(0), []any{"C", "A", "B"}},
		{"positions from XML", "Patient.name", "2", "0", []any{"C", "A", "B"}},
		{"path source", "Patient.name", "Patient.name[2]", "0", []any{"C", "A", "B"}},
		{"path source, indexed path", "Patient.name[0]", "Patient.name[2]", nil, []any{"C", "A", "B"}},
		{"no destination", "Patient.name", float64(2), nil, nil},
		{"path source, no destination", "Patient.name", "Patient.name[2]", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			parts := []any{
				map[string]any{"name": "type", "valueCode": "move"},
				map[string]any{"name": "path", "valueString": c.path},
				map[string]any{"name": "source", "valueInteger": c.source},
			}
			if c.destination != nil {
				parts = append(parts, map[string]any{"name": "destination", "valueInteger": c.destination})
			}
			d := map[string]any{"resourceType": "Patient", "name": []any{"A", "B", "C"}}
			out, err := ApplyFHIRPatch(d, fhirOp(parts...), nil)
			if c.want == nil {
				if err == nil {
					t.Fatalf("want an error, got %v", out["name"])
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(out["name"], c.want) {
				t.Errorf("name: got %v, want %v", out["name"], c.want)
			}
		})
	}
}
