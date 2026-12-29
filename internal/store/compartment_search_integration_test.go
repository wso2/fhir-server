//go:build integration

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

package store_test

import (
	"context"
	"testing"

	"github.com/wso2/fhir-server/internal/store"
)

// TestSearch_CompartmentReferenceOr_Dedup is one Observation that references
// the patient as both subject and performer. The compartment disjunction
// counts it once, still returns an Observation that matches only performer,
// and leaves another patient's Observation out. A caller status parameter
// is ANDed with that membership.
func TestSearch_CompartmentReferenceOr_Dedup(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	patient := mustCreate(t, s, "Patient", map[string]any{"resourceType": "Patient"})
	other := mustCreate(t, s, "Patient", map[string]any{"resourceType": "Patient"})
	owner := "Patient/" + patient

	both := mustCreate(t, s, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"code":         map[string]any{"text": "both"},
		"subject":      map[string]any{"reference": owner},
		"performer":    []any{map[string]any{"reference": owner}},
	})
	performerOnly := mustCreate(t, s, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"code":         map[string]any{"text": "performer"},
		"performer":    []any{map[string]any{"reference": owner}},
	})
	otherObs := mustCreate(t, s, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"code":         map[string]any{"text": "other"},
		"subject":      map[string]any{"reference": "Patient/" + other},
	})
	preliminary := mustCreate(t, s, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "preliminary",
		"code":         map[string]any{"text": "preliminary"},
		"subject":      map[string]any{"reference": owner},
	})

	got := compartmentSearch(t, s, ctx, store.SearchParams{
		ResourceType:    "Observation",
		Page:            1,
		PageSize:        20,
		ReferenceAny:    []string{"subject", "performer"},
		ReferenceTarget: owner,
	})
	if got.Total != 3 {
		t.Fatalf("total = %d, want 3 (overlap counted once, performer-only included, other patient excluded)", got.Total)
	}
	ids := entryIDs(got.Entries)
	seen := idSet(ids)
	if len(ids) != 3 || !seen[both] || !seen[performerOnly] || !seen[preliminary] || seen[otherObs] {
		t.Fatalf("ids = %v, want %s, %s, and %s", ids, both, performerOnly, preliminary)
	}
	if countID(ids, both) != 1 {
		t.Fatalf("overlapping observation appears %d times", countID(ids, both))
	}

	filtered := compartmentSearch(t, s, ctx, store.SearchParams{
		ResourceType:    "Observation",
		Params:          map[string][]string{"status": {"final"}},
		Page:            1,
		PageSize:        20,
		ReferenceAny:    []string{"subject", "performer"},
		ReferenceTarget: owner,
	})
	if filtered.Total != 2 {
		t.Fatalf("status=final total = %d, want 2 (preliminary excluded, overlap still once)", filtered.Total)
	}
	filteredIDs := entryIDs(filtered.Entries)
	filteredSeen := idSet(filteredIDs)
	if countID(filteredIDs, both) != 1 || !filteredSeen[performerOnly] || filteredSeen[preliminary] {
		t.Fatalf("filtered ids = %v, want %s and %s", filteredIDs, both, performerOnly)
	}
}

// TestSearch_CompartmentReferenceOr_PagePast1000 is a chart of 1001
// Observations. Page size 20, page 51 must still return the last row, and
// the total must be 1001. Ordinary subject search of the same chart is the
// control: compartment search has to agree with it.
func TestSearch_CompartmentReferenceOr_PagePast1000(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	patient := mustCreate(t, s, "Patient", map[string]any{"resourceType": "Patient"})
	owner := "Patient/" + patient
	const n = 1001
	for i := 1; i <= n; i++ {
		mustCreate(t, s, "Observation", map[string]any{
			"resourceType": "Observation",
			"status":       "final",
			"code":         map[string]any{"text": "vitals"},
			"subject":      map[string]any{"reference": owner},
		})
	}

	compartment := compartmentSearch(t, s, ctx, store.SearchParams{
		ResourceType:    "Observation",
		Page:            51,
		PageSize:        20,
		ReferenceAny:    []string{"subject", "performer"},
		ReferenceTarget: owner,
	})
	if compartment.Total != n {
		t.Errorf("compartment total = %d, want %d", compartment.Total, n)
	}
	if len(compartment.Entries) != 1 {
		t.Fatalf("compartment page 51 returned %d rows, want 1", len(compartment.Entries))
	}

	plain := compartmentSearch(t, s, ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"subject": {owner}},
		Page:         51,
		PageSize:     20,
	})
	if plain.Total != n {
		t.Errorf("subject search total = %d, want %d", plain.Total, n)
	}
	if len(plain.Entries) != 1 {
		t.Fatalf("subject search page 51 returned %d rows, want 1", len(plain.Entries))
	}
}

func compartmentSearch(t *testing.T, s *store.Store, ctx context.Context, sp store.SearchParams) store.SearchResult {
	t.Helper()
	got, err := s.Search(ctx, sp)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	return got
}

func mustCreate(t *testing.T, s *store.Store, rt string, body map[string]any) string {
	t.Helper()
	created, err := s.Create(context.Background(), rt, body)
	if err != nil {
		t.Fatalf("create %s: %v", rt, err)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("create %s: empty id", rt)
	}
	return id
}

func entryIDs(entries []map[string]any) []string {
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		id, _ := e["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func idSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func countID(ids []string, want string) int {
	n := 0
	for _, id := range ids {
		if id == want {
			n++
		}
	}
	return n
}
