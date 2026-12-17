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
	"errors"
	"reflect"
	"testing"
)

func TestParseIncludes(t *testing.T) {
	s := &Store{registry: paramSweepRegistry()}
	cases := []struct {
		name    string
		rt      string
		reverse bool
		values  []string
		want    []includeSpec
		wantErr bool
	}{
		{"none", "Observation", false, nil, nil, false},
		{"param", "Observation", false, []string{"Observation:subject"}, []includeSpec{{source: "Observation", param: "subject"}}, false},
		{"param and target", "Observation", false, []string{"Observation:subject:Patient"}, []includeSpec{{source: "Observation", param: "subject", target: "Patient"}}, false},
		{"source wildcard", "Observation", false, []string{"Observation:*"}, []includeSpec{{source: "Observation"}}, false},
		{"wildcard", "Observation", false, []string{"Observation:subject", "*"}, []includeSpec{{}}, false},
		{"other source dropped", "Patient", false, []string{"Observation:subject"}, []includeSpec{}, false},
		{"rev param", "Patient", true, []string{"Observation:subject"}, []includeSpec{{source: "Observation", param: "subject"}}, false},
		{"rev other target dropped", "Patient", true, []string{"Observation:subject:Group"}, []includeSpec{}, false},
		{"no param", "Observation", false, []string{"Observation"}, nil, true},
		{"too many parts", "Observation", false, []string{"Observation:subject:Patient:x"}, nil, true},
		{"empty target", "Observation", false, []string{"Observation:subject:"}, nil, true},
		{"unknown param", "Observation", false, []string{"Observation:nosuch"}, nil, true},
		{"not a reference param", "Observation", false, []string{"Observation:code"}, nil, true},
		{"iterate keeps any source", "", false, []string{"Observation:subject"}, []includeSpec{{source: "Observation", param: "subject"}}, false},
		{"iterate keeps other target", "", true, []string{"Observation:subject:Group"}, []includeSpec{{source: "Observation", param: "subject", target: "Group"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.parseIncludes(tc.values, tc.rt, tc.reverse)
			if tc.wantErr {
				var ipe *InvalidParamError
				if !errors.As(err, &ipe) {
					t.Fatalf("want InvalidParamError, got %v (specs %v)", err, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestIncludeFilter(t *testing.T) {
	cases := []struct {
		name     string
		specs    []includeSpec
		reverse  bool
		wantSQL  string
		wantArgs []any
	}{
		{"wildcard", []includeSpec{{}}, false, "", nil},
		{"source wildcard", []includeSpec{{source: "Observation"}}, false, "", nil},
		{"param", []includeSpec{{source: "Observation", param: "subject"}}, false,
			"((sr.param_name = $3))", []any{"subject"}},
		{"param and target", []includeSpec{{source: "Observation", param: "subject", target: "Patient"}}, false,
			"((sr.target_type = $3 AND sr.param_name = $4))", []any{"Patient", "subject"}},
		{"two params", []includeSpec{{source: "Observation", param: "subject"}, {source: "Observation", param: "performer"}}, false,
			"((sr.param_name = $3) OR (sr.param_name = $4))", []any{"subject", "performer"}},
		{"wildcard wins", []includeSpec{{source: "Observation", param: "subject"}, {source: "Observation"}}, false, "", nil},
		{"rev param", []includeSpec{{source: "Observation", param: "subject"}}, true,
			"((sr.resource_type = $3 AND sr.param_name = $4))", []any{"Observation", "subject"}},
		{"rev source wildcard", []includeSpec{{source: "Provenance"}}, true,
			"((sr.resource_type = $3))", []any{"Provenance"}},
		{"rev wildcard", []includeSpec{{}}, true, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql, args := includeFilter(tc.specs, tc.reverse, 3)
			if sql != tc.wantSQL || !reflect.DeepEqual(args, tc.wantArgs) {
				t.Fatalf("got %q %v, want %q %v", sql, args, tc.wantSQL, tc.wantArgs)
			}
		})
	}
}

func TestSpecsForType(t *testing.T) {
	specs := []includeSpec{
		{source: "Task", param: "focus"},
		{source: "Consent", param: "data", target: "ServiceRequest"},
		{source: "Consent", param: "patient"},
		{},
	}
	cases := []struct {
		rt      string
		reverse bool
		want    []includeSpec
	}{
		{"Task", false, []includeSpec{specs[0], specs[3]}},
		{"Consent", false, []includeSpec{specs[1], specs[2], specs[3]}},
		{"Patient", false, []includeSpec{specs[3]}},
		{"ServiceRequest", true, []includeSpec{specs[0], specs[1], specs[2], specs[3]}},
		{"Task", true, []includeSpec{specs[0], specs[2], specs[3]}},
	}
	for _, tc := range cases {
		if got := specsForType(specs, tc.rt, tc.reverse); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("specsForType(%s, reverse=%v) = %v, want %v", tc.rt, tc.reverse, got, tc.want)
		}
	}
}

func TestDropDuplicateIncludes(t *testing.T) {
	r := func(rt, id string) map[string]any { return map[string]any{"resourceType": rt, "id": id} }
	matches := []map[string]any{r("Task", "1")}
	included := []map[string]any{r("Task", "1"), r("Patient", "1"), r("Task", "2"), r("Patient", "1")}
	got := dropDuplicateIncludes(matches, included)
	want := []map[string]any{r("Patient", "1"), r("Task", "2")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
