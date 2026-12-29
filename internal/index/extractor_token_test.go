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

package index

import (
	"strings"
	"testing"
	"time"
)

// tokenTextMatch is the match token :text applies to sp_token.display:
// case-insensitive substring, independent of system and code.
func tokenTextMatch(display, query string) bool {
	return strings.Contains(strings.ToLower(display), strings.ToLower(query))
}

type indexedToken struct {
	param   string
	system  string
	code    string
	display string
}

func indexedTokens(rs *RowSet) []indexedToken {
	out := make([]indexedToken, 0, len(rs.spToken))
	for _, r := range rs.spToken {
		out = append(out, indexedToken{
			param:   r[3].(string),
			system:  r[4].(string),
			code:    r[5].(string),
			display: r[6].(string),
		})
	}
	return out
}

func displaysMatching(rows []indexedToken, query string) []indexedToken {
	var hit []indexedToken
	for _, row := range rows {
		if tokenTextMatch(row.display, query) {
			hit = append(hit, row)
		}
	}
	return hit
}

func TestAppendTokenValues_CodeableConceptText(t *testing.T) {
	when := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)

	t.Run("text only", func(t *testing.T) {
		rs := NewRowSet("tenant", 0)
		appendTokenValues(rs, "Condition", "c1", "code", []any{
			map[string]any{"text": "Left arm"},
		}, when)

		rows := indexedTokens(rs)
		if len(rows) != 1 {
			t.Fatalf("rows = %+v, want one display row", rows)
		}
		got := rows[0]
		if got.code != "" || got.system != "" {
			t.Fatalf("text was stored as a code: %+v", got)
		}
		if got.display != "Left arm" {
			t.Fatalf("display = %q, want %q", got.display, "Left arm")
		}
		if len(displaysMatching(rows, "left")) != 1 {
			t.Fatalf("rows = %+v, :text=left should match the concept text", rows)
		}
	})

	t.Run("empty coding array and text", func(t *testing.T) {
		rs := NewRowSet("tenant", 0)
		appendTokenValues(rs, "Condition", "c1", "code", []any{
			map[string]any{"coding": []any{}, "text": "  Left arm  "},
		}, when)

		rows := indexedTokens(rs)
		if len(rows) != 1 || rows[0].display != "Left arm" || rows[0].code != "" {
			t.Fatalf("rows = %+v, want one trimmed display row and no code", rows)
		}
		if len(displaysMatching(rows, "ARM")) != 1 {
			t.Fatalf("rows = %+v, :text is case-insensitive", rows)
		}
	})

	t.Run("coding display and different text", func(t *testing.T) {
		rs := NewRowSet("tenant", 0)
		appendTokenValues(rs, "Observation", "o1", "code", []any{
			map[string]any{
				"coding": []any{
					map[string]any{
						"system":  "http://snomed.info/sct",
						"code":    "386661006",
						"display": "Pyrexia",
					},
				},
				"text": "Felt feverish",
			},
		}, when)

		rows := indexedTokens(rs)
		if len(rows) != 2 {
			t.Fatalf("rows = %+v, want the coding row and a text row", rows)
		}
		var coding, text indexedToken
		for _, row := range rows {
			switch row.code {
			case "386661006":
				coding = row
			case "":
				text = row
			default:
				t.Fatalf("invented code %q from concept text", row.code)
			}
		}
		if coding.system != "http://snomed.info/sct" || coding.display != "Pyrexia" {
			t.Fatalf("coding row = %+v", coding)
		}
		if text.system != "" || text.display != "Felt feverish" {
			t.Fatalf("text row = %+v", text)
		}
		if len(displaysMatching(rows, "pyrexia")) != 1 {
			t.Fatalf("rows = %+v, :text=pyrexia should match Coding.display", rows)
		}
		if len(displaysMatching(rows, "feverish")) != 1 {
			t.Fatalf("rows = %+v, :text=feverish should match CodeableConcept.text", rows)
		}
	})

	t.Run("text equal to coding display", func(t *testing.T) {
		rs := NewRowSet("tenant", 0)
		appendTokenValues(rs, "Observation", "o1", "code", []any{
			map[string]any{
				"coding": []any{
					map[string]any{"system": "http://loinc.org", "code": "8310-5", "display": "Body temperature"},
				},
				"text": "body temperature",
			},
		}, when)

		rows := indexedTokens(rs)
		if len(rows) != 1 {
			t.Fatalf("rows = %+v, want a single coding row when text repeats its display", rows)
		}
		if rows[0].code != "8310-5" || rows[0].display != "Body temperature" {
			t.Fatalf("coding row = %+v", rows[0])
		}
		if len(displaysMatching(rows, "TEMPERATURE")) != 1 {
			t.Fatalf("rows = %+v, :text should still match the shared display", rows)
		}
	})

	t.Run("coding without a code does not hide text", func(t *testing.T) {
		rs := NewRowSet("tenant", 0)
		appendTokenValues(rs, "Condition", "c1", "code", []any{
			map[string]any{
				"coding": []any{map[string]any{"display": "Fever"}},
				"text":   "Fever",
			},
		}, when)

		rows := indexedTokens(rs)
		if len(rows) != 1 || rows[0].code != "" || rows[0].display != "Fever" {
			t.Fatalf("rows = %+v, want the concept text; the code-less coding is not stored", rows)
		}
	})
}

// Identifier :of-type stays on appendToken. type.text is not a second display
// row, and the identifier value remains in the :of-type display column.
func TestAppendTokenValues_IdentifierOfTypeUnchanged(t *testing.T) {
	rs := NewRowSet("tenant", 0)
	appendTokenValues(rs, "Patient", "p1", "identifier", []any{
		map[string]any{
			"system": "http://hospital.example.org",
			"value":  "mrn-555",
			"type": map[string]any{
				"text": "Medical record number",
				"coding": []any{
					map[string]any{
						"system": "http://terminology.hl7.org/CodeSystem/v2-0203",
						"code":   "MR",
					},
				},
			},
		},
	}, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))

	rows := indexedTokens(rs)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want the identifier row and one :of-type row", rows)
	}
	want := []indexedToken{
		{param: "identifier", system: "http://hospital.example.org", code: "mrn-555", display: ""},
		{param: "identifier" + OfTypeSuffix, system: "http://terminology.hl7.org/CodeSystem/v2-0203", code: "MR", display: "mrn-555"},
	}
	for i, row := range rows {
		if row != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, row, want[i])
		}
	}
	if len(displaysMatching(rows, "Medical record")) != 0 {
		t.Fatalf("rows = %+v, Identifier.type.text must not become a token display", rows)
	}
}

func TestAppendTokenValues_PlainCodingUnchanged(t *testing.T) {
	rs := NewRowSet("tenant", 0)
	appendTokenValues(rs, "Observation", "o1", "code", []any{
		map[string]any{"system": "http://loinc.org", "code": "8310-5", "display": "Body temperature"},
	}, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))

	rows := indexedTokens(rs)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one coding row", rows)
	}
	want := indexedToken{param: "code", system: "http://loinc.org", code: "8310-5", display: "Body temperature"}
	if rows[0] != want {
		t.Fatalf("row = %+v, want %+v", rows[0], want)
	}
	if len(displaysMatching(rows, "temperature")) != 1 {
		t.Fatalf("rows = %+v, :text should match Coding.display", rows)
	}
}
