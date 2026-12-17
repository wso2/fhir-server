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

package index

import (
	"reflect"
	"testing"

	"github.com/wso2/fhir-server/internal/searchparam"
)

// References returns the sp_reference rows Extract would write, limited to the
// named reference parameters.
func TestExtractor_References(t *testing.T) {
	reg := searchparam.NewRegistry()
	for _, d := range []searchparam.Definition{
		{ResourceType: "Observation", ParamName: "subject", ParamType: "reference", FHIRPath: "Observation.subject"},
		{ResourceType: "Observation", ParamName: "performer", ParamType: "reference", FHIRPath: "Observation.performer"},
		{ResourceType: "Observation", ParamName: "status", ParamType: "token", FHIRPath: "Observation.status"},
	} {
		reg.Upsert(d)
	}
	obs := map[string]any{
		"resourceType": "Observation", "status": "final",
		"subject":   map[string]any{"reference": "Patient/a"},
		"performer": []any{map[string]any{"reference": "Practitioner/x"}, map[string]any{"reference": "Patient/b/_history/2"}},
	}
	e := New(reg)

	got := e.References("Observation", obs, []string{"subject", "performer", "status"})
	want := []Reference{
		{Param: "subject", TargetType: "Patient", TargetID: "a"},
		{Param: "performer", TargetType: "Practitioner", TargetID: "x"},
		{Param: "performer", TargetType: "Patient", TargetID: "b"},
	}
	if !reflect.DeepEqual(sortRefs(got), sortRefs(want)) {
		t.Errorf("References = %v, want %v", got, want)
	}
	if got := e.References("Observation", obs, []string{"subject"}); !reflect.DeepEqual(got, want[:1]) {
		t.Errorf("subject only: References = %v, want %v", got, want[:1])
	}
}

func sortRefs(refs []Reference) map[Reference]int {
	m := map[Reference]int{}
	for _, r := range refs {
		m[r]++
	}
	return m
}

// Bundle composition and message are defined on the first entry only
// (Bundle.entry[0].resource). The FHIRPath evaluator used to drop the index
// and return every entry's resource, and an inline resource has no
// "reference" member, so every entry produced an empty sp_reference row and
// Bundle?composition=Composition/c1 could never match.
func TestExtractor_BundleCompositionFirstEntry(t *testing.T) {
	reg := searchparam.NewRegistry()
	reg.Upsert(searchparam.Definition{
		ResourceType: "Bundle", ParamName: "composition", ParamType: "reference",
		FHIRPath: "Bundle.entry[0].resource", Targets: []string{"Composition"},
	})
	b := map[string]any{"resourceType": "Bundle", "id": "b1", "type": "document", "entry": []any{
		map[string]any{"fullUrl": "urn:uuid:c1", "resource": map[string]any{"resourceType": "Composition", "id": "c1"}},
		map[string]any{"fullUrl": "urn:uuid:p1", "resource": map[string]any{"resourceType": "Patient", "id": "p1"}},
	}}

	got := New(reg).References("Bundle", b, []string{"composition"})
	want := []Reference{{Param: "composition", TargetType: "Composition", TargetID: "c1"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("composition references = %v, want %v", got, want)
	}
}
