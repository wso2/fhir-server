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
	"strings"
	"testing"
)

func sampleResource() map[string]any {
	return map[string]any{
		"resourceType": "Patient",
		"id":           "p1",
		"meta":         map[string]any{"versionId": "1"},
		"text":         map[string]any{"status": "generated", "div": "<div/>"},
		"contained":    []any{map[string]any{"resourceType": "Observation"}},
		"name":         []any{map[string]any{"family": "Smith"}},
		"gender":       "female",
	}
}

func hasSubsettedTag(res map[string]any) bool {
	meta, _ := res["meta"].(map[string]any)
	tags, _ := meta["tag"].([]any)
	for _, t := range tags {
		if tm, ok := t.(map[string]any); ok && tm["code"] == "SUBSETTED" {
			return true
		}
	}
	return false
}

func TestApplyProjection_Elements(t *testing.T) {
	out := applyProjection(sampleResource(), "", []string{"name"})
	for _, k := range []string{"resourceType", "id", "meta", "name"} {
		if _, ok := out[k]; !ok {
			t.Errorf("expected element %q to be kept", k)
		}
	}
	if _, ok := out["gender"]; ok {
		t.Error("gender should be projected out")
	}
	if !hasSubsettedTag(out) {
		t.Error("projected resource must carry SUBSETTED tag")
	}
}

func TestApplyProjection_SummaryText(t *testing.T) {
	out := applyProjection(sampleResource(), "text", nil)
	for _, k := range []string{"resourceType", "id", "meta", "text"} {
		if _, ok := out[k]; !ok {
			t.Errorf("_summary=text must keep %q", k)
		}
	}
	if _, ok := out["name"]; ok {
		t.Error("_summary=text must drop non-narrative elements like name")
	}
}

func TestApplyProjection_SummaryData(t *testing.T) {
	out := applyProjection(sampleResource(), "data", nil)
	if _, ok := out["text"]; ok {
		t.Error("_summary=data must drop the narrative text")
	}
	if _, ok := out["name"]; !ok {
		t.Error("_summary=data must keep data elements like name")
	}
}

func TestApplyProjection_SummaryTrue_UsesR4SummaryElements(t *testing.T) {
	// Patient with both summary (name, gender) and non-summary (birthDate) fields.
	res := map[string]any{
		"resourceType":  "Patient",
		"id":            "p1",
		"meta":          map[string]any{"versionId": "1"},
		"name":          []any{map[string]any{"family": "Smith"}},
		"gender":        "female",
		"maritalStatus": map[string]any{"text": "Single"}, // NOT in Patient summary
		"text":          map[string]any{"status": "generated", "div": "<div/>"},
	}
	out := applyProjection(res, "true", nil)
	// maritalStatus is not a Patient summary element — must be excluded.
	if _, ok := out["maritalStatus"]; ok {
		t.Error("_summary=true should exclude non-summary maritalStatus")
	}
	// name IS a Patient summary element — must be present.
	if _, ok := out["name"]; !ok {
		t.Error("_summary=true should include summary element name")
	}
	// text is NOT in summary elements for Patient — excluded.
	if _, ok := out["text"]; ok {
		t.Error("_summary=true should exclude text (not in summary elements)")
	}
	if !hasSubsettedTag(out) {
		t.Error("_summary=true must carry SUBSETTED tag")
	}
}

func TestApplyProjection_FalseIsUntouched(t *testing.T) {
	in := sampleResource()
	out := applyProjection(in, "false", nil)
	if hasSubsettedTag(out) {
		t.Error("_summary=false must not tag SUBSETTED")
	}
	if _, ok := out["text"]; !ok {
		t.Error("_summary=false must keep everything")
	}
}

func TestProjectionFromParams(t *testing.T) {
	s, e := projectionFromParams(map[string][]string{
		"_summary":  {"data"},
		"_elements": {"name, gender ,"},
	})
	if s != "data" {
		t.Errorf("summary: got %q", s)
	}
	if len(e) != 2 || e[0] != "name" || e[1] != "gender" {
		t.Errorf("elements: got %v, want [name gender]", e)
	}
}

// The R4 codes are lower case, but clients send _summary=Data / TRUE / Count.
func TestProjectionFromParams_SummaryCaseInsensitive(t *testing.T) {
	for _, in := range []string{"data", "Data", "DATA", "text", "Text", "true", "TRUE", "count", "Count", "false", "FALSE"} {
		s, _ := projectionFromParams(map[string][]string{"_summary": {in}})
		if want := strings.ToLower(in); s != want {
			t.Errorf("_summary=%q: got %q, want %q", in, s, want)
		}
	}
}
