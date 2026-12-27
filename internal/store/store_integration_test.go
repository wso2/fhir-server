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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/terminology"
	"github.com/wso2/fhir-server/internal/testutil"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	return store.New(pool, reg)
}

// TestSearch_InNotIn_EmptyValueSet verifies that an empty ValueSet expansion
// produces valid SQL (the EXISTS(...) wrapper needs a real subquery, not a bare
// boolean): :in matches none, :not-in matches all. Regression for the
// "1=0"/"1=1" → invalid-SQL bug.
func TestSearch_InNotIn_EmptyValueSet(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)

	// Mock terminology server: every $expand returns an empty expansion.
	tx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/fhir+json")
		json.NewEncoder(w).Encode(map[string]any{
			"resourceType": "ValueSet",
			"expansion":    map[string]any{"contains": []any{}},
		})
	}))
	defer tx.Close()

	s := store.New(pool, reg, store.WithTerminology(terminology.New(tx.URL)))
	ctx := context.Background()
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "female"})
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "male"})

	// :in with empty ValueSet → match none.
	in, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"gender:in": {"http://example.org/vs/empty"}},
	})
	if err != nil {
		t.Fatalf("gender:in empty VS: %v", err)
	}
	if in.Total != 0 {
		t.Errorf("gender:in (empty VS): expected 0, got %d", in.Total)
	}

	// :not-in with empty ValueSet → match all.
	notIn, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"gender:not-in": {"http://example.org/vs/empty"}},
	})
	if err != nil {
		t.Fatalf("gender:not-in empty VS: %v", err)
	}
	if notIn.Total != 2 {
		t.Errorf("gender:not-in (empty VS): expected 2 (all), got %d", notIn.Total)
	}
}

// ─── Create ───────────────────────────────────────────────────────────────────

func TestCreate_StoresResource(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	body := map[string]any{
		"resourceType": "Patient",
		"name":         []any{map[string]any{"family": "Smith", "given": []any{"Alice"}}},
		"birthDate":    "1990-05-15",
		"gender":       "female",
	}

	created, err := s.Create(ctx, "Patient", body)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created["id"] == nil || created["id"] == "" {
		t.Fatal("expected id to be assigned")
	}
	meta := created["meta"].(map[string]any)
	if meta["versionId"] != "1" {
		t.Errorf("expected versionId=1, got %v", meta["versionId"])
	}
}

func TestCreate_AssignsUUID_WhenNoIDGiven(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	r1, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	r2, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})

	id1, _ := r1["id"].(string)
	id2, _ := r2["id"].(string)
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("expected unique UUIDs, got %q and %q", id1, id2)
	}
}

func TestCreate_UsesProvidedID(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	body := map[string]any{"resourceType": "Patient", "id": "my-patient-1"}
	created, err := s.Create(ctx, "Patient", body)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created["id"] != "my-patient-1" {
		t.Errorf("expected id='my-patient-1', got %v", created["id"])
	}
}

// ─── Read ─────────────────────────────────────────────────────────────────────

func TestRead_RoundTrip(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"name":         []any{map[string]any{"family": "Jones"}},
	})
	id := created["id"].(string)

	read, err := s.Read(ctx, "Patient", id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	names := read["name"].([]any)
	firstFamily := names[0].(map[string]any)["family"].(string)
	if firstFamily != "Jones" {
		t.Errorf("expected family=Jones, got %q", firstFamily)
	}
}

func TestRead_NotFound(t *testing.T) {
	s := newStore(t)
	_, err := s.Read(context.Background(), "Patient", "does-not-exist")
	var nfe store.NotFoundError
	if !errors.As(err, &nfe) {
		t.Fatalf("expected NotFoundError, got %T: %v", err, err)
	}
}

func TestRead_WrongResourceType_NotFound(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	id := created["id"].(string)

	_, err := s.Read(ctx, "Observation", id) // right ID, wrong type
	var nfe store.NotFoundError
	if !errors.As(err, &nfe) {
		t.Fatalf("expected NotFoundError for wrong type, got %T: %v", err, err)
	}
}

// ─── Update ───────────────────────────────────────────────────────────────────

func TestUpdate_BumpsVersion(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"active":       true,
	})
	id := created["id"].(string)

	updated, err := s.Update(ctx, "Patient", id, map[string]any{
		"resourceType": "Patient",
		"id":           id,
		"active":       false,
	}, -1)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	meta := updated["meta"].(map[string]any)
	if meta["versionId"] != "2" {
		t.Errorf("expected versionId=2, got %v", meta["versionId"])
	}
	if updated["active"] != false {
		t.Errorf("expected active=false, got %v", updated["active"])
	}
}

func TestUpdate_NotFound(t *testing.T) {
	s := newStore(t)
	_, err := s.Update(context.Background(), "Patient", "ghost-id", map[string]any{}, 0)
	var nfe store.NotFoundError
	if !errors.As(err, &nfe) {
		t.Fatalf("expected NotFoundError, got %T: %v", err, err)
	}
}

func TestUpdateOrCreate_CreatesWhenMissing(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	res, created, err := s.UpdateOrCreate(ctx, "Patient", "client-chosen-id", map[string]any{
		"resourceType": "Patient",
		"active":       true,
	}, -1)
	if err != nil {
		t.Fatalf("UpdateOrCreate: %v", err)
	}
	if !created {
		t.Error("expected created=true for a missing id")
	}
	if res["id"] != "client-chosen-id" {
		t.Errorf("expected id=client-chosen-id, got %v", res["id"])
	}
	meta := res["meta"].(map[string]any)
	if meta["versionId"] != "1" {
		t.Errorf("expected versionId=1, got %v", meta["versionId"])
	}

	// The created resource must be readable and searchable like any other.
	got, err := s.Read(ctx, "Patient", "client-chosen-id")
	if err != nil {
		t.Fatalf("Read after update-as-create: %v", err)
	}
	if got["active"] != true {
		t.Errorf("expected active=true, got %v", got["active"])
	}
}

func TestUpdateOrCreate_UpdatesExisting(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"active":       true,
	})
	id := created["id"].(string)

	res, wasCreated, err := s.UpdateOrCreate(ctx, "Patient", id, map[string]any{
		"resourceType": "Patient",
		"id":           id,
		"active":       false,
	}, -1)
	if err != nil {
		t.Fatalf("UpdateOrCreate: %v", err)
	}
	if wasCreated {
		t.Error("expected created=false for an existing id")
	}
	meta := res["meta"].(map[string]any)
	if meta["versionId"] != "2" {
		t.Errorf("expected versionId=2, got %v", meta["versionId"])
	}
}

func TestUpdateOrCreate_IfMatchNeverCreates(t *testing.T) {
	s := newStore(t)
	_, _, err := s.UpdateOrCreate(context.Background(), "Patient", "ghost-id", map[string]any{
		"resourceType": "Patient",
	}, 2)
	var nfe store.NotFoundError
	if !errors.As(err, &nfe) {
		t.Fatalf("expected NotFoundError when If-Match targets a missing resource, got %T: %v", err, err)
	}
}

// ─── Patch ────────────────────────────────────────────────────────────────────

func TestPatch_MergesFields(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"active":       true,
		"gender":       "male",
	})
	id := created["id"].(string)

	patched, err := s.Patch(ctx, "Patient", id, map[string]any{
		"gender": "female", // change only gender
	})
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	if patched["gender"] != "female" {
		t.Errorf("expected gender=female, got %v", patched["gender"])
	}
	if patched["active"] != true {
		t.Errorf("active should survive patch, got %v", patched["active"])
	}
}

func TestPatch_DeleteFieldWithNull(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"gender":       "male",
		"active":       true,
	})
	id := created["id"].(string)

	patched, err := s.Patch(ctx, "Patient", id, map[string]any{
		"gender": nil, // RFC 7396: null removes the field
	})
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	if _, ok := patched["gender"]; ok {
		t.Error("gender should have been deleted by null patch")
	}
}

// ─── Delete ───────────────────────────────────────────────────────────────────

func TestDelete_SoftDeletes(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	id := created["id"].(string)

	if err := s.Delete(ctx, "Patient", id); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Read should now return GoneError (soft-deleted, not absent)
	_, err := s.Read(ctx, "Patient", id)
	var ge store.GoneError
	if !errors.As(err, &ge) {
		t.Fatalf("expected GoneError after delete, got %T: %v", err, err)
	}
}

func TestDelete_NotFound(t *testing.T) {
	s := newStore(t)
	err := s.Delete(context.Background(), "Patient", "no-such-id")
	var nfe store.NotFoundError
	if !errors.As(err, &nfe) {
		t.Fatalf("expected NotFoundError, got %T: %v", err, err)
	}
}

// ─── History ──────────────────────────────────────────────────────────────────

func TestGetHistory_RecordsOperations(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient", "active": true,
	})
	id := created["id"].(string)

	s.Update(ctx, "Patient", id, map[string]any{
		"resourceType": "Patient", "id": id, "active": false,
	}, -1)
	s.Delete(ctx, "Patient", id)

	entries, err := s.GetHistory(ctx, "Patient", id)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 history entries, got %d", len(entries))
	}
	// History is returned newest first
	ops := make([]string, len(entries))
	for i, e := range entries {
		ops[i] = e.Operation
	}
	// newest = DELETE, then PUT, then POST
	if ops[0] != "DELETE" {
		t.Errorf("first entry should be DELETE, got %q", ops[0])
	}
	if ops[2] != "POST" {
		t.Errorf("last entry should be POST, got %q", ops[2])
	}
}

// ─── GetVersion ───────────────────────────────────────────────────────────────

func TestGetVersion_ReturnsSpecificVersion(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient", "active": true,
	})
	id := created["id"].(string)

	s.Update(ctx, "Patient", id, map[string]any{
		"resourceType": "Patient", "id": id, "active": false,
	}, -1)

	// Read version 1 — should have active=true
	v1, err := s.GetVersion(ctx, "Patient", id, 1)
	if err != nil {
		t.Fatalf("GetVersion: %v", err)
	}
	if v1["active"] != true {
		t.Errorf("version 1: expected active=true, got %v", v1["active"])
	}

	// Read version 2 — should have active=false
	v2, err := s.GetVersion(ctx, "Patient", id, 2)
	if err != nil {
		t.Fatalf("GetVersion v2: %v", err)
	}
	if v2["active"] != false {
		t.Errorf("version 2: expected active=false, got %v", v2["active"])
	}
}

func TestGetVersion_NotFound(t *testing.T) {
	s := newStore(t)
	_, err := s.GetVersion(context.Background(), "Patient", "ghost", 99)
	var nfe store.NotFoundError
	if !errors.As(err, &nfe) {
		t.Fatalf("expected NotFoundError, got %T: %v", err, err)
	}
}

// ─── Search ───────────────────────────────────────────────────────────────────

func TestSearch_ByID(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	id := created["id"].(string)

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_id": {id}},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if result.Total != 1 {
		t.Errorf("expected 1 result, got %d", result.Total)
	}
	foundID, _ := result.Entries[0]["id"].(string)
	if foundID != id {
		t.Errorf("expected id=%q, got %q", id, foundID)
	}
}

func TestSearch_Sort(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Distinct family names; create out of order to prove the sort is real.
	for _, fam := range []string{"Charlie", "Alice", "Bob"} {
		s.Create(ctx, "Patient", map[string]any{
			"resourceType": "Patient",
			"name":         []any{map[string]any{"family": fam}},
		})
	}

	familiesInOrder := func(params map[string][]string) []string {
		result, err := s.Search(ctx, store.SearchParams{ResourceType: "Patient", Params: params})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		var fams []string
		for _, e := range result.Entries {
			names, _ := e["name"].([]any)
			if len(names) == 0 {
				continue
			}
			n, _ := names[0].(map[string]any)
			fams = append(fams, n["family"].(string))
		}
		return fams
	}

	asc := familiesInOrder(map[string][]string{"family": {"a,b,c"}, "_sort": {"family"}})
	// The family search filter matches all three (prefix a/b/c); assert order.
	if len(asc) != 3 || asc[0] != "Alice" || asc[1] != "Bob" || asc[2] != "Charlie" {
		t.Fatalf("ascending _sort=family: got %v, want [Alice Bob Charlie]", asc)
	}

	desc := familiesInOrder(map[string][]string{"family": {"a,b,c"}, "_sort": {"-family"}})
	if len(desc) != 3 || desc[0] != "Charlie" || desc[1] != "Bob" || desc[2] != "Alice" {
		t.Fatalf("descending _sort=-family: got %v, want [Charlie Bob Alice]", desc)
	}
}

func TestSearch_CountOnly(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	}

	result, err := s.Search(ctx, store.SearchParams{ResourceType: "Patient", CountOnly: true})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if result.Total != 3 {
		t.Errorf("_summary=count: expected total=3, got %d", result.Total)
	}
	if len(result.Entries) != 0 {
		t.Errorf("_summary=count: expected no entries, got %d", len(result.Entries))
	}
}

func TestSearch_TotalNone_SkipsCount(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	}

	result, err := s.Search(ctx, store.SearchParams{ResourceType: "Patient", Total: "none"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if result.Total != -1 {
		t.Errorf("_total=none: expected total=-1 (not computed), got %d", result.Total)
	}
	if len(result.Entries) != 3 {
		t.Errorf("_total=none: expected entries still returned, got %d", len(result.Entries))
	}
}

func TestSearch_NotModifier(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "female"})
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "male"})

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"gender:not": {"male"}},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if result.Total != 1 {
		t.Fatalf("gender:not=male: expected 1 (the female), got %d", result.Total)
	}
	if g, _ := result.Entries[0]["gender"].(string); g != "female" {
		t.Errorf("expected female, got %q", g)
	}
}

func TestSearch_TextModifier(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// clinical-status (token, CodeableConcept with display) is indexed, so its
	// display text is available for the :text modifier.
	s.Create(ctx, "Condition", map[string]any{
		"resourceType": "Condition",
		"clinicalStatus": map[string]any{"coding": []any{map[string]any{
			"system": "http://terminology.hl7.org/CodeSystem/condition-clinical", "code": "active", "display": "Active and ongoing",
		}}},
	})
	s.Create(ctx, "Condition", map[string]any{
		"resourceType": "Condition",
		"clinicalStatus": map[string]any{"coding": []any{map[string]any{
			"system": "http://terminology.hl7.org/CodeSystem/condition-clinical", "code": "resolved", "display": "Resolved",
		}}},
	})

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Condition",
		Params:       map[string][]string{"clinical-status:text": {"ongoing"}},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if result.Total != 1 {
		t.Fatalf("clinical-status:text=ongoing: expected 1, got %d", result.Total)
	}
}

func TestSearch_URIModifiers(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	for _, u := range []string{"http://acme.org/cs", "http://acme.org/cs/child", "http://other.org/cs"} {
		s.Create(ctx, "CodeSystem", map[string]any{
			"resourceType": "CodeSystem", "url": u, "status": "active", "content": "complete",
		})
	}

	below, err := s.Search(ctx, store.SearchParams{
		ResourceType: "CodeSystem",
		Params:       map[string][]string{"url:below": {"http://acme.org/cs"}},
	})
	if err != nil {
		t.Fatalf("below: %v", err)
	}
	if below.Total != 2 {
		t.Errorf("url:below=http://acme.org/cs: expected 2, got %d", below.Total)
	}

	above, err := s.Search(ctx, store.SearchParams{
		ResourceType: "CodeSystem",
		Params:       map[string][]string{"url:above": {"http://acme.org/cs/child"}},
	})
	if err != nil {
		t.Fatalf("above: %v", err)
	}
	// Stored URIs that are prefixes of the search value: the cs and cs/child.
	if above.Total != 2 {
		t.Errorf("url:above=http://acme.org/cs/child: expected 2, got %d", above.Total)
	}
}

func TestSearch_OfTypeModifier(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Patient with an MR-typed identifier.
	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"identifier": []any{map[string]any{
			"type": map[string]any{"coding": []any{map[string]any{
				"system": "http://terminology.hl7.org/CodeSystem/v2-0203", "code": "MR",
			}}},
			"system": "urn:oid:1.2.3", "value": "mrn-555",
		}},
	})
	// Patient with a different identifier type.
	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"identifier": []any{map[string]any{
			"type": map[string]any{"coding": []any{map[string]any{
				"system": "http://terminology.hl7.org/CodeSystem/v2-0203", "code": "DL",
			}}},
			"value": "DL-999",
		}},
	})

	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"identifier:of-type": {"http://terminology.hl7.org/CodeSystem/v2-0203|MR|mrn-555"}},
	})
	if err != nil {
		t.Fatalf("of-type search: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("identifier:of-type MR|mrn-555: expected 1, got %d", res.Total)
	}
}

func TestSearch_UnsupportedTokenModifier(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "female"})

	_, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"gender:above": {"x"}},
	})
	var unsup *store.UnsupportedParamError
	if !errors.As(err, &unsup) {
		t.Fatalf("expected UnsupportedParamError for token :above, got %v", err)
	}
}

func TestSearch_SeededBinaryAndObservationDefinition(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Binary", map[string]any{"resourceType": "Binary", "contentType": "application/pdf"})
	s.Create(ctx, "Binary", map[string]any{"resourceType": "Binary", "contentType": "image/png"})

	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Binary",
		Params:       map[string][]string{"contenttype": {"application/pdf"}},
	})
	if err != nil {
		t.Fatalf("Binary contenttype search: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("Binary?contenttype=application/pdf: expected 1, got %d", res.Total)
	}

	s.Create(ctx, "ObservationDefinition", map[string]any{
		"resourceType": "ObservationDefinition",
		"code":         map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "1234-5"}}},
	})
	res, err = s.Search(ctx, store.SearchParams{
		ResourceType: "ObservationDefinition",
		Params:       map[string][]string{"code": {"http://loinc.org|1234-5"}},
	})
	if err != nil {
		t.Fatalf("ObservationDefinition code search: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("ObservationDefinition?code=...: expected 1, got %d", res.Total)
	}
}

func TestSearch_MetaParams(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"language":     "en-US",
		"meta": map[string]any{
			"profile":  []any{"http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient"},
			"source":   "http://example.org/feed",
			"tag":      []any{map[string]any{"system": "http://example.org/tags", "code": "vip"}},
			"security": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-Confidentiality", "code": "R"}},
		},
	})
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "language": "fr"})

	cases := []struct {
		name   string
		params map[string][]string
		want   int
	}{
		{"_tag", map[string][]string{"_tag": {"http://example.org/tags|vip"}}, 1},
		{"_tag code-only", map[string][]string{"_tag": {"vip"}}, 1},
		{"_profile", map[string][]string{"_profile": {"http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient"}}, 1},
		{"_source", map[string][]string{"_source": {"http://example.org/feed"}}, 1},
		{"_security", map[string][]string{"_security": {"R"}}, 1},
		{"_language", map[string][]string{"_language": {"en-US"}}, 1},
		{"_language fr", map[string][]string{"_language": {"fr"}}, 1},
		{"_profile:below", map[string][]string{"_profile:below": {"http://hl7.org/fhir/us/core"}}, 1},
	}
	for _, tc := range cases {
		res, err := s.Search(ctx, store.SearchParams{ResourceType: "Patient", Params: tc.params})
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if res.Total != tc.want {
			t.Errorf("%s: expected %d, got %d", tc.name, tc.want, res.Total)
		}
	}
}

func TestSearch_CompositeParam(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Observation with code 8480-6 and a quantity value of 120 mm[Hg]
	s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation", "status": "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6"}}},
		"valueQuantity": map[string]any{"value": float64(120), "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
	})
	// Observation with same code but different value
	s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation", "status": "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6"}}},
		"valueQuantity": map[string]any{"value": float64(80), "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
	})
	// Observation with a different code
	s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation", "status": "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "9999-9"}}},
		"valueQuantity": map[string]any{"value": float64(120), "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
	})

	// code-value-quantity=http://loinc.org|8480-6$120 should match only the first.
	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"code-value-quantity": {"http://loinc.org|8480-6$120"}},
	})
	if err != nil {
		t.Fatalf("composite search: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("code-value-quantity=...8480-6$120: expected 1, got %d", res.Total)
	}
}

// searchCompositeTotal runs a component-code-value-quantity / code-value-quantity
// composite search and returns the match count.
func searchCompositeTotal(t *testing.T, s *store.Store, ctx context.Context, param, value string) int {
	t.Helper()
	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{param: {value}},
	})
	if err != nil {
		t.Fatalf("composite search %s=%s: %v", param, value, err)
	}
	return res.Total
}

// mustCreateObs creates an Observation and fails the test if the write errors.
func mustCreateObs(t *testing.T, s *store.Store, ctx context.Context, obs map[string]any) {
	t.Helper()
	if _, err := s.Create(ctx, "Observation", obs); err != nil {
		t.Fatalf("create Observation: %v", err)
	}
}

// TestSearch_CompositeTokenQuantity_SameElement is the spec-conformance
// (false-positive) regression for token+quantity composites. A blood-pressure
// Observation carries two components — systolic (8480-6, 120 mm[Hg]) and heart
// rate (8867-4, 55 /min). component-code-value-quantity must pair code and value
// WITHIN the same component:
//   - 8867-4$lt60 matches: the heart-rate component's value (55) is < 60.
//   - 8480-6$lt60 must NOT match: the systolic component's value is 120; the only
//     sub-60 value belongs to a different component. The new single-table path
//     (per-element rows) gets this right where a resource-level correlation would
//     cross-match. The legacy path is exercised below to show the routing changes
//     the answer.
func TestSearch_CompositeTokenQuantity_SameElement(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg) // composite path on (default)
	ctx := context.Background()

	mustCreateObs(t, s, ctx, map[string]any{
		"resourceType": "Observation", "status": "final",
		"code": map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "85354-9"}}},
		"component": []any{
			map[string]any{
				"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6"}}},
				"valueQuantity": map[string]any{"value": float64(120), "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
			},
			map[string]any{
				"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8867-4"}}},
				"valueQuantity": map[string]any{"value": float64(55), "system": "http://unitsofmeasure.org", "code": "/min"},
			},
		},
	})

	const param = "component-code-value-quantity"
	if got := searchCompositeTotal(t, s, ctx, param, "8867-4$lt60"); got != 1 {
		t.Errorf("8867-4$lt60 (heart rate 55 < 60): expected 1, got %d", got)
	}
	if got := searchCompositeTotal(t, s, ctx, param, "8480-6$lt60"); got != 0 {
		t.Errorf("8480-6$lt60 (systolic value is 120, not < 60): expected 0 same-element match, got %d", got)
	}
	// The systolic component matches at its own value.
	if got := searchCompositeTotal(t, s, ctx, param, "8480-6$gt100"); got != 1 {
		t.Errorf("8480-6$gt100 (systolic 120 > 100): expected 1, got %d", got)
	}
}

// TestSearch_CompositeTokenQuantity_Comparators exercises every quantity
// comparator (eq/ne/gt/lt/ge/le) plus the inclusive/exclusive range boundaries
// against code-value-quantity.
func TestSearch_CompositeTokenQuantity_Comparators(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	for _, v := range []float64{55, 60, 65} {
		mustCreateObs(t, s, ctx, map[string]any{
			"resourceType": "Observation", "status": "final",
			"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8867-4"}}},
			"valueQuantity": map[string]any{"value": v, "system": "http://unitsofmeasure.org", "code": "/min"},
		})
	}

	const param = "code-value-quantity"
	cases := []struct {
		value string
		want  int
	}{
		{"8867-4$60", 1},   // eq: precision range around 60 → only the 60
		{"8867-4$ne60", 2}, // ne: 55 and 65
		{"8867-4$gt60", 1}, // gt: 65 (60 excluded)
		{"8867-4$lt60", 1}, // lt: 55 (60 excluded)
		{"8867-4$ge60", 2}, // ge: 60 and 65
		{"8867-4$le60", 2}, // le: 55 and 60
		{"8867-4$gt65", 0}, // boundary: 65 not > 65
		{"8867-4$ge65", 1}, // boundary: 65 >= 65
	}
	for _, c := range cases {
		if got := searchCompositeTotal(t, s, ctx, param, c.value); got != c.want {
			t.Errorf("%s=%s: expected %d, got %d", param, c.value, c.want, got)
		}
	}
}

// TestSearch_CompositeTokenQuantity_TokenAndUnitForms covers the token
// system|code / bare-code forms and the unit-scoped quantity form
// (value|system|unit).
func TestSearch_CompositeTokenQuantity_TokenAndUnitForms(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	mustCreateObs(t, s, ctx, map[string]any{
		"resourceType": "Observation", "status": "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8867-4"}}},
		"valueQuantity": map[string]any{"value": float64(55), "system": "http://unitsofmeasure.org", "code": "/min"},
	})

	const param = "code-value-quantity"
	cases := []struct {
		name  string
		value string
		want  int
	}{
		{"bare code", "8867-4$55", 1},
		{"system|code", "http://loinc.org|8867-4$55", 1},
		{"wrong system", "http://wrong.org|8867-4$55", 0},
		{"bare code after pipe", "|8867-4$55", 1},
		{"unit-scoped match", "8867-4$55|http://unitsofmeasure.org|/min", 1},
		{"unit-scoped wrong unit", "8867-4$55|http://unitsofmeasure.org|mm[Hg]", 0},
	}
	for _, c := range cases {
		if got := searchCompositeTotal(t, s, ctx, param, c.value); got != c.want {
			t.Errorf("%s (%s=%s): expected %d, got %d", c.name, param, c.value, c.want, got)
		}
	}

	// A non-numeric quantity component fails closed rather than centring the range
	// on zero and matching value≈0 rows.
	if _, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{param: {"8867-4$abc"}},
	}); err == nil {
		t.Error("expected an error for a non-numeric quantity component, got nil")
	}
}

// TestSearch_CompositeTokenQuantity_UpdateDelete verifies the reindex flow keeps
// the composite table in sync: an update replaces the old composite rows with the
// new value, and a delete removes them.
func TestSearch_CompositeTokenQuantity_UpdateDelete(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	countRows := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM sp_composite_token_quantity WHERE param_name = 'code-value-quantity' AND code = '8867-4'`,
		).Scan(&n); err != nil {
			t.Fatalf("count composite rows: %v", err)
		}
		return n
	}

	created, err := s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation", "status": "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8867-4"}}},
		"valueQuantity": map[string]any{"value": float64(55), "system": "http://unitsofmeasure.org", "code": "/min"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id, _ := created["id"].(string)

	if got := countRows(); got != 1 {
		t.Fatalf("after create: expected 1 composite row, got %d", got)
	}
	const param = "code-value-quantity"
	if got := searchCompositeTotal(t, s, ctx, param, "8867-4$55"); got != 1 {
		t.Errorf("after create 8867-4$55: expected 1, got %d", got)
	}

	// Update the value; old composite rows must be deleted and new ones inserted.
	if _, err := s.Update(ctx, "Observation", id, map[string]any{
		"resourceType": "Observation", "status": "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8867-4"}}},
		"valueQuantity": map[string]any{"value": float64(99), "system": "http://unitsofmeasure.org", "code": "/min"},
	}, -1); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := searchCompositeTotal(t, s, ctx, param, "8867-4$55"); got != 0 {
		t.Errorf("after update 8867-4$55 (old value gone): expected 0, got %d", got)
	}
	if got := searchCompositeTotal(t, s, ctx, param, "8867-4$99"); got != 1 {
		t.Errorf("after update 8867-4$99 (new value): expected 1, got %d", got)
	}

	// Delete removes the composite rows (reindex DELETE covers the new table).
	if err := s.Delete(ctx, "Observation", id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := countRows(); got != 0 {
		t.Errorf("after delete: expected 0 composite rows, got %d", got)
	}
}

func TestSearch_PreviouslyBlankExpressions(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Observation.code — its CSV expression was blank, so this returned nothing.
	s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation", "status": "final",
		"code": map[string]any{"coding": []any{map[string]any{
			"system": "http://loinc.org", "code": "85354-9",
		}}},
		"valueQuantity": map[string]any{"value": 120, "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
	})
	// Patient.death-date — polymorphic deceased[x] via ofType(dateTime).
	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient", "deceasedDateTime": "2020-03-15T00:00:00Z",
	})

	cases := []struct {
		rt     string
		params map[string][]string
		want   int
		label  string
	}{
		{"Observation", map[string][]string{"code": {"http://loinc.org|85354-9"}}, 1, "Observation?code"},
		{"Observation", map[string][]string{"value-quantity": {"120"}}, 1, "Observation?value-quantity"},
		{"Patient", map[string][]string{"death-date": {"2020-03-15"}}, 1, "Patient?death-date"},
	}
	for _, tc := range cases {
		res, err := s.Search(ctx, store.SearchParams{ResourceType: tc.rt, Params: tc.params})
		if err != nil {
			t.Errorf("%s: %v", tc.label, err)
			continue
		}
		if res.Total != tc.want {
			t.Errorf("%s: expected %d, got %d", tc.label, tc.want, res.Total)
		}
	}
}

// TestSearch_ShiftedClinicalExpressions covers the identifier and code rows
// that held the next resource's expression (e.g. Encounter's identifier row
// read DocumentReference.masterIdentifier), so these searches found nothing.
func TestSearch_ShiftedClinicalExpressions(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	ident := func(v string) map[string]any { return map[string]any{"system": "urn:test", "value": v} }
	snomed := func(c string) map[string]any {
		return map[string]any{"coding": []any{map[string]any{"system": "http://snomed.info/sct", "code": c}}}
	}

	s.Create(ctx, "Encounter", map[string]any{
		"resourceType": "Encounter", "status": "finished", "identifier": []any{ident("enc-1")},
	})
	s.Create(ctx, "DocumentReference", map[string]any{
		"resourceType": "DocumentReference", "status": "current",
		"masterIdentifier": ident("doc-master"), "identifier": []any{ident("doc-1")},
	})
	s.Create(ctx, "Condition", map[string]any{"resourceType": "Condition", "code": snomed("38341003")})
	s.Create(ctx, "AllergyIntolerance", map[string]any{
		"resourceType": "AllergyIntolerance", "code": snomed("91936005"),
		"reaction": []any{map[string]any{"substance": snomed("372687004")}},
	})
	s.Create(ctx, "FamilyMemberHistory", map[string]any{
		"resourceType": "FamilyMemberHistory", "status": "completed",
		"condition": []any{map[string]any{"code": snomed("22298006")}},
	})
	s.Create(ctx, "List", map[string]any{
		"resourceType": "List", "status": "current", "mode": "working", "code": snomed("182836005"),
	})
	s.Create(ctx, "MedicationAdministration", map[string]any{
		"resourceType": "MedicationAdministration", "status": "completed",
		"medicationCodeableConcept": snomed("387517004"), "effectiveDateTime": "2024-01-10",
	})

	cases := []struct {
		rt     string
		params map[string][]string
		want   int
		label  string
	}{
		{"Encounter", map[string][]string{"identifier": {"urn:test|enc-1"}}, 1, "Encounter?identifier"},
		{"DocumentReference", map[string][]string{"identifier": {"urn:test|doc-master"}}, 1, "DocumentReference?identifier (masterIdentifier)"},
		{"DocumentReference", map[string][]string{"identifier": {"urn:test|doc-1"}}, 1, "DocumentReference?identifier"},
		{"Condition", map[string][]string{"code": {"http://snomed.info/sct|38341003"}}, 1, "Condition?code"},
		{"AllergyIntolerance", map[string][]string{"code": {"http://snomed.info/sct|372687004"}}, 1, "AllergyIntolerance?code (reaction.substance)"},
		{"FamilyMemberHistory", map[string][]string{"code": {"http://snomed.info/sct|22298006"}}, 1, "FamilyMemberHistory?code"},
		{"List", map[string][]string{"code": {"http://snomed.info/sct|182836005"}}, 1, "List?code"},
		{"MedicationAdministration", map[string][]string{"code": {"http://snomed.info/sct|387517004"}}, 1, "MedicationAdministration?code"},
	}
	for _, tc := range cases {
		res, err := s.Search(ctx, store.SearchParams{ResourceType: tc.rt, Params: tc.params})
		if err != nil {
			t.Errorf("%s: %v", tc.label, err)
			continue
		}
		if res.Total != tc.want {
			t.Errorf("%s: expected %d, got %d", tc.label, tc.want, res.Total)
		}
	}
}

// TestSearch_ConditionOnsetAbatement covers the Condition onset-* and
// abatement-* rows, which were cut off at ".as" and matched nothing.
func TestSearch_ConditionOnsetAbatement(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Condition", map[string]any{
		"resourceType": "Condition", "code": map[string]any{"text": "Hypertension"},
		"onsetDateTime": "2023-11-14", "abatementDateTime": "2024-01-10",
	})
	s.Create(ctx, "Condition", map[string]any{
		"resourceType": "Condition", "code": map[string]any{"text": "Asthma"},
		"onsetPeriod":     map[string]any{"start": "2020-01-01", "end": "2020-06-30"},
		"abatementString": "outgrew it",
	})
	s.Create(ctx, "Condition", map[string]any{
		"resourceType": "Condition", "code": map[string]any{"text": "Migraine"},
		"onsetString":  "early adulthood",
		"abatementAge": map[string]any{"value": 40, "system": "http://unitsofmeasure.org", "code": "a"},
	})

	cases := []struct {
		params map[string][]string
		want   int
		label  string
	}{
		{map[string][]string{"onset-date": {"2023-11-14"}}, 1, "onset-date=2023-11-14"},
		{map[string][]string{"onset-date": {"ge1900-01-01"}}, 2, "onset-date=ge1900-01-01"},
		{map[string][]string{"onset-date": {"2020"}}, 1, "onset-date=2020 (onsetPeriod)"},
		{map[string][]string{"abatement-date": {"2024-01-10"}}, 1, "abatement-date=2024-01-10"},
		{map[string][]string{"onset-info": {"early"}}, 1, "onset-info=early"},
		{map[string][]string{"abatement-string": {"outgrew"}}, 1, "abatement-string=outgrew"},
		{map[string][]string{"abatement-age": {"40"}}, 1, "abatement-age=40"},
	}
	for _, tc := range cases {
		res, err := s.Search(ctx, store.SearchParams{ResourceType: "Condition", Params: tc.params})
		if err != nil {
			t.Errorf("Condition?%s: %v", tc.label, err)
			continue
		}
		if res.Total != tc.want {
			t.Errorf("Condition?%s: expected %d, got %d", tc.label, tc.want, res.Total)
		}
	}
}

func TestSearch_Has(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	pat, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "name": []any{map[string]any{"family": "Has-Target"}}})
	patID := pat["id"].(string)

	// An Encounter with status=finished referencing the patient.
	s.Create(ctx, "Encounter", map[string]any{
		"resourceType": "Encounter", "status": "finished",
		"subject": map[string]any{"reference": "Patient/" + patID},
	})
	// A second Encounter with status=planned referencing the same patient.
	s.Create(ctx, "Encounter", map[string]any{
		"resourceType": "Encounter", "status": "planned",
		"subject": map[string]any{"reference": "Patient/" + patID},
	})
	// An unrelated patient with no encounters.
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})

	// Find Patients that have a finished Encounter referencing them via subject.
	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_has:Encounter:subject:status": {"finished"}},
	})
	if err != nil {
		t.Fatalf("_has search: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("_has:Encounter:subject:status=finished: expected 1, got %d", res.Total)
	} else if id, _ := res.Entries[0]["id"].(string); id != patID {
		t.Errorf("expected patient %s, got %s", patID, id)
	}

	// Bad modifier (missing segment) → error.
	_, err = s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_has:Encounter:subject": {"x"}},
	})
	var unsup *store.UnsupportedParamError
	if !errors.As(err, &unsup) {
		t.Errorf("malformed _has: expected UnsupportedParamError, got %v", err)
	}
}

func TestSearch_MultiHopChain(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Hierarchy: Patient → org1 (partOf) → org2 "TopOrg"
	org2, _ := s.Create(ctx, "Organization", map[string]any{"resourceType": "Organization", "name": "TopOrg"})
	org1, _ := s.Create(ctx, "Organization", map[string]any{
		"resourceType": "Organization", "name": "SubOrg",
		"partOf": map[string]any{"reference": "Organization/" + org2["id"].(string)},
	})
	s.Create(ctx, "Patient", map[string]any{
		"resourceType":         "Patient",
		"name":                 []any{map[string]any{"family": "TargetPatient"}},
		"managingOrganization": map[string]any{"reference": "Organization/" + org1["id"].(string)},
	})
	// Unrelated patient with no org link.
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})

	// Two-hop: Patient?organization.partof.name=TopOrg
	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"organization.partof.name": {"TopOrg"}},
	})
	if err != nil {
		t.Fatalf("2-hop chain: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("organization.partof.name=TopOrg: expected 1, got %d", res.Total)
	}
}

func TestSearch_Chained(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Organization "Acme" referenced by a Patient via managingOrganization.
	org, _ := s.Create(ctx, "Organization", map[string]any{"resourceType": "Organization", "name": "Acme"})
	orgID := org["id"].(string)
	s.Create(ctx, "Patient", map[string]any{
		"resourceType":         "Patient",
		"name":                 []any{map[string]any{"family": "Smith"}},
		"managingOrganization": map[string]any{"reference": "Organization/" + orgID},
	})
	// A second Patient pointing at a different org, to prove the chain filters.
	org2, _ := s.Create(ctx, "Organization", map[string]any{"resourceType": "Organization", "name": "Globex"})
	s.Create(ctx, "Patient", map[string]any{
		"resourceType":         "Patient",
		"name":                 []any{map[string]any{"family": "Jones"}},
		"managingOrganization": map[string]any{"reference": "Organization/" + org2["id"].(string)},
	})

	// Untyped chain, ref name == target type: organization.name=Acme.
	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"organization.name": {"Acme"}},
	})
	if err != nil {
		t.Fatalf("organization.name: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("Patient?organization.name=Acme: expected 1, got %d", res.Total)
	} else if fam := res.Entries[0]["name"].([]any)[0].(map[string]any)["family"]; fam != "Smith" {
		t.Errorf("expected Smith, got %v", fam)
	}

	// Encounter.subject typed chain to Patient.
	pat, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient", "name": []any{map[string]any{"family": "Targaryen"}},
	})
	s.Create(ctx, "Encounter", map[string]any{
		"resourceType": "Encounter", "status": "finished",
		"subject": map[string]any{"reference": "Patient/" + pat["id"].(string)},
	})

	typed, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Encounter",
		Params:       map[string][]string{"subject:Patient.family": {"Targaryen"}},
	})
	if err != nil {
		t.Fatalf("subject:Patient.family: %v", err)
	}
	if typed.Total != 1 {
		t.Errorf("Encounter?subject:Patient.family=Targaryen: expected 1, got %d", typed.Total)
	}

	// Untyped chain inferred from ref name "patient" → Patient.
	inferred, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Encounter",
		Params:       map[string][]string{"patient.family": {"Targaryen"}},
	})
	if err != nil {
		t.Fatalf("patient.family: %v", err)
	}
	if inferred.Total != 1 {
		t.Errorf("Encounter?patient.family=Targaryen: expected 1, got %d", inferred.Total)
	}

	// Multi-hop now works (see TestSearch_MultiHopChain for the full test).
	// Just confirm it doesn't error on a 2-hop chain — TestSearch_MultiHopChain
	// tests correctness.
	_, err = s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"organization.partof.name": {"x"}},
	})
	if err != nil {
		t.Errorf("multi-hop chain should not error (returns 0 results), got %v", err)
	}
}

func TestSearch_List(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	p1, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	p2, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	p3, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"}) // not in list

	list, _ := s.Create(ctx, "List", map[string]any{
		"resourceType": "List", "status": "current", "mode": "working",
		"entry": []any{
			map[string]any{"item": map[string]any{"reference": "Patient/" + p1["id"].(string)}},
			map[string]any{"item": map[string]any{"reference": "Patient/" + p2["id"].(string)}},
		},
	})
	listID := list["id"].(string)

	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_list": {listID}},
	})
	if err != nil {
		t.Fatalf("_list search: %v", err)
	}
	if res.Total != 2 {
		t.Errorf("_list: expected 2, got %d", res.Total)
	}

	// _list combined with _id must intersect, not let _list overwrite _id.
	p1ID, p2ID, p3ID := p1["id"].(string), p2["id"].(string), p3["id"].(string)
	cases := []struct {
		name string
		ids  []string
		want int
	}{
		{"id in list", []string{p1ID}, 1},
		{"id not in list", []string{p3ID}, 0},
		{"or-list partly in list", []string{p2ID + "," + p3ID}, 1},
	}
	for _, tc := range cases {
		res, err := s.Search(ctx, store.SearchParams{
			ResourceType: "Patient",
			Params:       map[string][]string{"_list": {listID}, "_id": tc.ids},
		})
		if err != nil {
			t.Fatalf("_list+_id (%s): %v", tc.name, err)
		}
		if res.Total != tc.want {
			t.Errorf("_list+_id (%s): expected %d, got %d", tc.name, tc.want, res.Total)
		}
	}
}

func TestSearch_Filter(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "female", "active": true})
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "male", "active": true})
	s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient", "gender": "female", "active": false})

	// eq filter: gender eq female → 2 results.
	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_filter": {"gender eq female"}},
	})
	if err != nil {
		t.Fatalf("_filter gender eq female: %v", err)
	}
	if res.Total != 2 {
		t.Errorf("gender eq female: expected 2, got %d", res.Total)
	}

	// and combiner: gender eq female and active eq true → 1 result.
	res, err = s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_filter": {"gender eq female and active eq true"}},
	})
	if err != nil {
		t.Fatalf("_filter and: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("gender eq female and active eq true: expected 1, got %d", res.Total)
	}

	// ne: gender ne female → 1 result (the male).
	res, err = s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_filter": {"gender ne female"}},
	})
	if err != nil {
		t.Fatalf("_filter ne: %v", err)
	}
	if res.Total != 1 {
		t.Errorf("gender ne female: expected 1 (male), got %d", res.Total)
	}

	// 'and' binds tighter than 'or', and parentheses group.
	for _, tc := range []struct {
		filter string
		want   int
	}{
		{"gender eq male or gender eq female and active eq false", 2},
		{"gender eq female and active eq false or gender eq male", 2},
		{"gender eq male or (gender eq female and active eq false)", 2},
		{"(gender eq male or gender eq female) and active eq true", 2},
		{"(gender eq male)", 1},
		{"((gender eq male))", 1},
	} {
		res, err = s.Search(ctx, store.SearchParams{
			ResourceType: "Patient",
			Params:       map[string][]string{"_filter": {tc.filter}},
		})
		if err != nil {
			t.Fatalf("_filter %q: %v", tc.filter, err)
		}
		if res.Total != tc.want {
			t.Errorf("_filter %q: expected %d, got %d", tc.filter, tc.want, res.Total)
		}
	}

	// Malformed expressions fail instead of dropping part of the filter.
	for _, filter := range []string{
		"gender eq male or",
		"(gender eq male",
		"gender eq male)",
		"gender xx male",
		"gender eq male and and active eq true",
	} {
		_, err = s.Search(ctx, store.SearchParams{
			ResourceType: "Patient",
			Params:       map[string][]string{"_filter": {filter}},
		})
		var unsup *store.UnsupportedParamError
		if !errors.As(err, &unsup) {
			t.Errorf("_filter %q: expected UnsupportedParamError, got %v", filter, err)
		}
	}
}

func TestSearch_Pagination(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Create 5 patients
	for i := 0; i < 5; i++ {
		s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	}

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Page:         1,
		PageSize:     2,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(result.Entries) > 2 {
		t.Errorf("expected ≤2 entries on page, got %d", len(result.Entries))
	}
	if result.Total < 5 {
		t.Errorf("expected total≥5, got %d", result.Total)
	}
}

func TestSearch_ByStringParam(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"name":         []any{map[string]any{"family": "Dragonborn", "use": "official"}},
	})
	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"name":         []any{map[string]any{"family": "Generic"}},
	})

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"family": {"dragon"}},
	})
	if err != nil {
		t.Fatalf("Search by family: %v", err)
	}
	if result.Total < 1 {
		t.Errorf("expected ≥1 result for family=dragon, got %d", result.Total)
	}
}

func TestSearch_ByTokenParam(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"gender":       "female",
	})
	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"gender":       "male",
	})

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"gender": {"female"}},
	})
	if err != nil {
		t.Fatalf("Search by gender: %v", err)
	}
	if result.Total < 1 {
		t.Errorf("expected ≥1 female patient, got %d", result.Total)
	}
	for _, entry := range result.Entries {
		if entry["gender"] != "female" {
			t.Errorf("non-female patient returned: gender=%v", entry["gender"])
		}
	}
}

func TestSearch_ByDateParam(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"birthDate":    "1990-01-01",
	})

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"birthdate": {"ge1980"}},
	})
	if err != nil {
		t.Fatalf("Search by birthdate: %v", err)
	}
	if result.Total < 1 {
		t.Errorf("expected ≥1 patient born after 1980, got %d", result.Total)
	}
}

// TestSearch_DatePeriodStraddle is the design-addendum Phase-1 correctness check.
// Encounter.date indexes Encounter.period, a true range, so a straddling period
// must be matched via the correct bound column: [2021-01-01, 2021-06-01] satisfies
// gt2021-02-16 (value_high) and lt2021-02-16 (value_low) but not sa2021-06-02 or
// eb2020-12-31. Before the fix gt read value_low (sa semantics) and lt read
// value_high (eb), wrongly excluding the straddling period. Membership by id keeps
// the assertions independent of other seeded rows and of the plan the probe picks.
func TestSearch_DatePeriodStraddle(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	enc, err := s.Create(ctx, "Encounter", map[string]any{
		"resourceType": "Encounter", "status": "finished",
		"class":  map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB"},
		"period": map[string]any{"start": "2021-01-01", "end": "2021-06-01"},
	})
	if err != nil {
		t.Fatalf("create encounter: %v", err)
	}
	id, _ := enc["id"].(string)
	if id == "" {
		t.Fatal("encounter has no id")
	}

	has := func(value string) bool {
		res, err := s.Search(ctx, store.SearchParams{
			ResourceType: "Encounter",
			Params:       map[string][]string{"date": {value}},
		})
		if err != nil {
			t.Fatalf("search date=%s: %v", value, err)
		}
		for _, e := range res.Entries {
			if eid, _ := e["id"].(string); eid == id {
				return true
			}
		}
		return false
	}

	// period [2021-01-01, 2021-06-01]
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"gt2021-02-16", true},  // value_high 2021-06-01 > 2021-02-16
		{"ge2021-02-16", true},  // value_high >= searchLow
		{"lt2021-02-16", true},  // value_low 2021-01-01 < 2021-02-16
		{"le2021-02-16", true},  // value_low <= searchHigh
		{"eb2021-06-02", true},  // value_high < 2021-06-02 — ends before
		{"eb2020-12-31", false}, // value_high < 2020-12-31 is false
		{"sa2020-12-31", true},  // value_low > 2020-12-31 — starts after
		{"sa2021-06-02", false}, // value_low > 2021-06-02 is false
	} {
		if got := has(tc.value); got != tc.want {
			t.Errorf("date=%s: got match=%v, want %v", tc.value, got, tc.want)
		}
	}
}

// TestSearch_DateEqContainment verifies R4 eq/ne semantics (search.html#prefix):
// eq matches only when the search range fully contains the stored range, never
// on mere overlap. With birthDates 2000, 2000-03 and 2000-03-13, a search for
// the day must return only the day-precision patient — the year- and
// month-precision bands overlap the day but are not contained in it. ne matches
// when the search range does not fully contain the stored value. Membership by
// id keeps the assertions independent of other seeded rows and of the plan the
// density probe picks.
func TestSearch_DateEqContainment(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	ids := map[string]string{}
	for _, bd := range []string{"2000", "2000-03", "2000-03-13"} {
		pat, err := s.Create(ctx, "Patient", map[string]any{
			"resourceType": "Patient",
			"birthDate":    bd,
		})
		if err != nil {
			t.Fatalf("create patient birthDate=%s: %v", bd, err)
		}
		ids[bd], _ = pat["id"].(string)
	}

	matches := func(value, birthDate string) bool {
		res, err := s.Search(ctx, store.SearchParams{
			ResourceType: "Patient",
			Params:       map[string][]string{"birthdate": {value}},
		})
		if err != nil {
			t.Fatalf("search birthdate=%s: %v", value, err)
		}
		for _, e := range res.Entries {
			if eid, _ := e["id"].(string); eid == ids[birthDate] {
				return true
			}
		}
		return false
	}

	for _, tc := range []struct {
		value     string
		birthDate string
		want      bool
	}{
		// day-precision query contains only the day-precision band
		{"2000-03-13", "2000", false},
		{"2000-03-13", "2000-03", false},
		{"2000-03-13", "2000-03-13", true},
		// explicit eq is identical to the bare form
		{"eq2000-03-13", "2000", false},
		{"eq2000-03-13", "2000-03", false},
		{"eq2000-03-13", "2000-03-13", true},
		// month-precision query contains the month and the day, not the year
		{"2000-03", "2000", false},
		{"2000-03", "2000-03", true},
		{"2000-03", "2000-03-13", true},
		// year-precision query contains all three
		{"2000", "2000", true},
		{"2000", "2000-03", true},
		{"2000", "2000-03-13", true},
		// ne is the complement of eq's containment
		{"ne2000-03-13", "2000", true},
		{"ne2000-03-13", "2000-03", true},
		{"ne2000-03-13", "2000-03-13", false},
		{"ne2000", "2000", false},
		{"ne2000", "2000-03-13", false},
	} {
		if got := matches(tc.value, tc.birthDate); got != tc.want {
			t.Errorf("birthdate=%s vs stored %s: got match=%v, want %v",
				tc.value, tc.birthDate, got, tc.want)
		}
	}
}

// TestSearch_DateEqPeriodContainment pins eq/ne containment for Period-valued
// dates. The search band is half-open at the next precision boundary, so a
// period ending in the day's final fractional second is still contained; a
// period straddling the band is not; an open-ended period (indexed with a
// sentinel high) is never contained in a bounded band.
func TestSearch_DateEqPeriodContainment(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	create := func(period map[string]any) string {
		enc, err := s.Create(ctx, "Encounter", map[string]any{
			"resourceType": "Encounter", "status": "finished",
			"class":  map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB"},
			"period": period,
		})
		if err != nil {
			t.Fatalf("create encounter %v: %v", period, err)
		}
		id, _ := enc["id"].(string)
		return id
	}
	fracID := create(map[string]any{"start": "2020-06-15T08:00:00Z", "end": "2020-06-15T23:59:59.900Z"})
	spanID := create(map[string]any{"start": "2026-07-10T00:00:00Z", "end": "2026-07-12T00:00:00Z"})
	openID := create(map[string]any{"start": "2026-08-01T00:00:00Z"})

	matches := func(value, id string) bool {
		res, err := s.Search(ctx, store.SearchParams{
			ResourceType: "Encounter",
			Params:       map[string][]string{"date": {value}},
		})
		if err != nil {
			t.Fatalf("search date=%s: %v", value, err)
		}
		for _, e := range res.Entries {
			if eid, _ := e["id"].(string); eid == id {
				return true
			}
		}
		return false
	}

	for _, tc := range []struct {
		value string
		id    string
		want  bool
	}{
		// contained within the day, including its final fractional second
		{"2020-06-15", fracID, true},
		{"ne2020-06-15", fracID, false},
		// half-bounded comparators agree with the band: inside the day is
		// below its exclusive end, not above it, and after the prior day
		{"le2020-06-15", fracID, true},
		{"gt2020-06-15", fracID, false},
		{"sa2020-06-14", fracID, true},
		// ap keeps overlap: a day inside the period matches ap but not eq
		{"ap2026-07-11", spanID, true},
		// a day inside the period overlaps but does not contain it
		{"2026-07-11", spanID, false},
		{"2026-07", spanID, true},
		{"ne2026-07-11", spanID, true},
		// open-ended period: sentinel high is never inside a bounded band
		{"2026-08-01", openID, false},
		{"2026", openID, false},
		{"ne2026-08-01", openID, true},
	} {
		if got := matches(tc.value, tc.id); got != tc.want {
			t.Errorf("date=%s vs %s: got match=%v, want %v", tc.value, tc.id, got, tc.want)
		}
	}
}

func TestSearch_ByReferenceParam(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	pat, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	patID := pat["id"].(string)

	obs, _ := s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"subject":      map[string]any{"reference": "Patient/" + patID},
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8310-5"}},
		},
	})
	obsID := obs["id"].(string)

	// An Observation for a different patient that must NOT match.
	s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"subject":      map[string]any{"reference": "Patient/someone-else"},
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8310-5"}},
		},
	})

	// Type/id form: Observation?subject=Patient/<id>
	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"subject": {"Patient/" + patID}},
	})
	if err != nil {
		t.Fatalf("Search by subject=Patient/id: %v", err)
	}
	if result.Total != 1 {
		t.Fatalf("expected exactly 1 Observation for subject=Patient/%s, got %d", patID, result.Total)
	}
	if result.Entries[0]["id"] != obsID {
		t.Errorf("wrong Observation returned: got %v, want %v", result.Entries[0]["id"], obsID)
	}

	// Bare id form: Observation?subject=<id>
	bare, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"subject": {patID}},
	})
	if err != nil {
		t.Fatalf("Search by subject=<bare id>: %v", err)
	}
	if bare.Total != 1 {
		t.Errorf("expected 1 Observation for subject=%s (bare id), got %d", patID, bare.Total)
	}
}

func TestSearch_NumericEqualityPrecision(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const ucum = "http://unitsofmeasure.org"
	for _, fixture := range []struct {
		id    string
		value float64
	}{
		{"lower", 5.35}, {"inside", 5.42}, {"upper", 5.45},
	} {
		mustCreateObs(t, s, ctx, map[string]any{
			"resourceType": "Observation", "status": "final", "id": fixture.id,
			"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "1234-5"}}},
			"valueQuantity": map[string]any{"value": fixture.value, "system": ucum, "code": "mg"},
		})
	}
	mustCreateObs(t, s, ctx, map[string]any{
		"resourceType": "Observation", "status": "final",
		"valueQuantity": map[string]any{"value": 5.42, "system": ucum, "code": "g"},
	})
	for _, fixture := range []struct {
		id    string
		value float64
	}{
		{"lower", 0.425}, {"inside", 0.434}, {"upper", 0.435},
	} {
		if _, err := s.Create(ctx, "RiskAssessment", map[string]any{
			"resourceType": "RiskAssessment", "status": "final", "id": fixture.id,
			"prediction": []any{map[string]any{"probabilityDecimal": fixture.value}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		resourceType, param, value string
		want                       []string
	}{
		{"RiskAssessment", "probability", "0.43", []string{"inside", "lower"}},
		{"RiskAssessment", "probability", "eq4.3e-1", []string{"inside", "lower"}},
		{"RiskAssessment", "probability", "0.430", nil},
		{"RiskAssessment", "probability", "ne0.43", []string{"upper"}},
		{"Observation", "value-quantity", "5.4|" + ucum + "|mg", []string{"inside", "lower"}},
		{"Observation", "value-quantity", "5.40|" + ucum + "|mg", nil},
		{"Observation", "value-quantity", "ne5.4|" + ucum + "|mg", []string{"upper"}},
		{"Observation", "code-value-quantity", "1234-5$5.4|" + ucum + "|mg", []string{"inside", "lower"}},
		{"Observation", "code-value-quantity", "1234-5$5.40|" + ucum + "|mg", nil},
		{"Observation", "code-value-quantity", "1234-5$ne5.4|" + ucum + "|mg", []string{"upper"}},
	} {
		t.Run(tc.param+"="+tc.value, func(t *testing.T) {
			result, err := s.Search(ctx, store.SearchParams{
				ResourceType: tc.resourceType,
				Params:       map[string][]string{tc.param: {tc.value}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, entry := range result.Entries {
				id, _ := entry["id"].(string)
				got = append(got, id)
			}
			slices.Sort(got)
			if result.Total != len(tc.want) || !slices.Equal(got, tc.want) {
				t.Errorf("got total %d and IDs %v, want total %d and IDs %v", result.Total, got, len(tc.want), tc.want)
			}
		})
	}
}

// Queries written with more than 6 fractional digits cannot distinguish values
// finer than DECIMAL(20,6), so they must match the rounded 6-dp grid point
// instead of producing an empty interval.
func TestSearch_NumericEqualitySubStoragePrecision(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const ucum = "http://unitsofmeasure.org"
	for _, fixture := range []struct {
		id    string
		value float64
	}{
		{"near-one", 1.0000001},
		{"half-up", 1.0000005},
		{"near-zero", 0.0000001},
		{"large", 123456789.0000001},
	} {
		mustCreateObs(t, s, ctx, map[string]any{
			"resourceType": "Observation", "status": "final", "id": fixture.id,
			"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "9999-1"}}},
			"valueQuantity": map[string]any{"value": fixture.value, "system": ucum, "code": "mg"},
		})
		if _, err := s.Create(ctx, "RiskAssessment", map[string]any{
			"resourceType": "RiskAssessment", "status": "final", "id": fixture.id,
			"prediction": []any{map[string]any{"probabilityDecimal": fixture.value}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		resourceType, param, value string
		want                       []string
	}{
		{"RiskAssessment", "probability", "1.0000001", []string{"near-one"}},
		{"RiskAssessment", "probability", "ne1.0000001", []string{"half-up", "large", "near-zero"}},
		{"RiskAssessment", "probability", "1.0000005", []string{"half-up"}},
		{"RiskAssessment", "probability", "0.0000001", []string{"near-zero"}},
		{"RiskAssessment", "probability", "123456789.0000001", []string{"large"}},
		{"Observation", "value-quantity", "1.0000001|" + ucum + "|mg", []string{"near-one"}},
		{"Observation", "value-quantity", "ne1.0000001|" + ucum + "|mg", []string{"half-up", "large", "near-zero"}},
		{"Observation", "value-quantity", "0.0000001|" + ucum + "|mg", []string{"near-zero"}},
		{"Observation", "value-quantity", "123456789.0000001|" + ucum + "|mg", []string{"large"}},
		{"Observation", "code-value-quantity", "9999-1$1.0000001|" + ucum + "|mg", []string{"near-one"}},
		{"Observation", "code-value-quantity", "9999-1$ne1.0000001|" + ucum + "|mg", []string{"half-up", "large", "near-zero"}},
	} {
		t.Run(tc.param+"="+tc.value, func(t *testing.T) {
			result, err := s.Search(ctx, store.SearchParams{
				ResourceType: tc.resourceType,
				Params:       map[string][]string{tc.param: {tc.value}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, entry := range result.Entries {
				id, _ := entry["id"].(string)
				got = append(got, id)
			}
			slices.Sort(got)
			if result.Total != len(tc.want) || !slices.Equal(got, tc.want) {
				t.Errorf("got total %d and IDs %v, want total %d and IDs %v", result.Total, got, len(tc.want), tc.want)
			}
		})
	}
}

func TestSearch_ByQuantityParam(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Encounter.length is a quantity search param (Encounter.length).
	s.Create(ctx, "Encounter", map[string]any{
		"resourceType": "Encounter",
		"status":       "finished",
		"class":        map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB"},
		"length": map[string]any{
			"value":  float64(120),
			"unit":   "min",
			"system": "http://unitsofmeasure.org",
			"code":   "min",
		},
	})

	// Exact value with system|code.
	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Encounter",
		Params:       map[string][]string{"length": {"120|http://unitsofmeasure.org|min"}},
	})
	if err != nil {
		t.Fatalf("Search by length=120|...|min: %v", err)
	}
	if result.Total < 1 {
		t.Errorf("expected ≥1 Encounter for length=120|...|min, got %d", result.Total)
	}

	// gt prefix.
	gt, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Encounter",
		Params:       map[string][]string{"length": {"gt100"}},
	})
	if err != nil {
		t.Fatalf("Search by length=gt100: %v", err)
	}
	if gt.Total < 1 {
		t.Errorf("expected ≥1 Encounter for length=gt100, got %d", gt.Total)
	}

	// Non-matching upper bound: lt100 should exclude the 120-min encounter.
	lt, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Encounter",
		Params:       map[string][]string{"length": {"lt100"}},
	})
	if err != nil {
		t.Fatalf("Search by length=lt100: %v", err)
	}
	if lt.Total != 0 {
		t.Errorf("expected 0 Encounters for length=lt100, got %d", lt.Total)
	}

	// Boundary: gt120 must NOT match the encounter whose length is exactly 120.
	gtBoundary, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Encounter",
		Params:       map[string][]string{"length": {"gt120"}},
	})
	if err != nil {
		t.Fatalf("Search by length=gt120: %v", err)
	}
	if gtBoundary.Total != 0 {
		t.Errorf("expected 0 Encounters for length=gt120 (boundary), got %d", gtBoundary.Total)
	}
}

// TestSearch_HalfBoundedQuantity_Straddle is the design's straddling-range
// correctness check (§5). Half-bounded prefixes collapse the interval overlap to a
// scalar on one bound column — value_high for ge/gt/eb, value_low for le/lt/sa — so
// a stored band [tl, th] that straddles the search bound is matched via the correct
// column: [50, 100050] satisfies ge99999 (value_high) and lt100 (value_low) but not
// sa100051 or eb49. The store's ingest only writes narrow precision bands, so the
// wide straddling band is injected directly. Matches are asserted by resource-id
// membership, not Total, so the check is independent of any other seeded rows.
func TestSearch_HalfBoundedQuantity_Straddle(t *testing.T) {
	ctx := context.Background()
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)

	created, err := s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation", "status": "final",
		"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "777-3"}}},
		"valueQuantity": map[string]any{"value": float64(500), "system": "http://unitsofmeasure.org", "code": "10*9/L"},
	})
	if err != nil {
		t.Fatalf("create observation: %v", err)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatal("created observation has no id")
	}

	// Widen the stored precision band to straddle the search bounds: [50, 100050].
	// The public ingest path only writes narrow ±precision bands, so inject the
	// wide band directly on the row backing this resource's value-quantity index.
	if _, err := pool.Exec(ctx,
		"UPDATE sp_quantity SET value_low = 50, value_high = 100050 WHERE resource_id = $1", id); err != nil {
		t.Fatalf("widen band: %v", err)
	}

	has := func(value string) bool {
		t.Helper()
		res, err := s.Search(ctx, store.SearchParams{
			ResourceType: "Observation",
			Params:       map[string][]string{"value-quantity": {value}},
		})
		if err != nil {
			t.Fatalf("search value-quantity=%s: %v", value, err)
		}
		for _, e := range res.Entries {
			if eid, _ := e["id"].(string); eid == id {
				return true
			}
		}
		return false
	}

	// tl=50, th=100050.
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"ge99999", true},   // value_high 100050 >= 99999
		{"gt99999", true},   // value_high 100050 > 99999
		{"eb100051", true},  // value_high 100050 < 100051 — target ends before search
		{"eb49", false},     // value_high 100050 < 49 is false
		{"lt100", true},     // value_low 50 < 100
		{"le100", true},     // value_low 50 <= 100
		{"sa49", true},      // value_low 50 > 49 — target starts after search
		{"sa100051", false}, // value_low 50 > 100051 is false
	} {
		if got := has(tc.value); got != tc.want {
			t.Errorf("value-quantity=%s: got match=%v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestSearch_ObservationDateChoice(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	dateTimeObservation, err := s.Create(ctx, "Observation", map[string]any{
		"resourceType":      "Observation",
		"status":            "final",
		"code":              map[string]any{"text": "dateTime observation"},
		"effectiveDateTime": "2026-06-30T06:45:00Z",
	})
	if err != nil {
		t.Fatalf("Create dateTime Observation: %v", err)
	}
	periodObservation, err := s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"code":         map[string]any{"text": "period observation"},
		"effectivePeriod": map[string]any{
			"start": "2026-07-10T00:00:00Z",
			"end":   "2026-07-12T00:00:00Z",
		},
	})
	if err != nil {
		t.Fatalf("Create Period Observation: %v", err)
	}

	exact, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"date": {"2026-06-30"}},
	})
	if err != nil {
		t.Fatalf("Search exact Observation date: %v", err)
	}
	if exact.Total != 1 || exact.Entries[0]["id"] != dateTimeObservation["id"] {
		t.Fatalf("exact date: got entries %v, want only %v", exact.Entries, dateTimeObservation["id"])
	}

	// A day inside the period merely overlaps it: eq containment must not match.
	inside, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"date": {"2026-07-11"}},
	})
	if err != nil {
		t.Fatalf("Search Observation period date: %v", err)
	}
	if inside.Total != 0 {
		t.Fatalf("day inside period: got entries %v, want none", inside.Entries)
	}

	// The month band fully contains the period, so eq matches it.
	period, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"date": {"2026-07"}},
	})
	if err != nil {
		t.Fatalf("Search Observation period month: %v", err)
	}
	if period.Total != 1 || period.Entries[0]["id"] != periodObservation["id"] {
		t.Fatalf("period month: got entries %v, want only %v", period.Entries, periodObservation["id"])
	}

	since, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"date": {"ge2026-07-01"}},
	})
	if err != nil {
		t.Fatalf("Search prefixed Observation date: %v", err)
	}
	if since.Total != 1 || since.Entries[0]["id"] != periodObservation["id"] {
		t.Fatalf("prefixed date: got entries %v, want only %v", since.Entries, periodObservation["id"])
	}
}

func TestSearch_MissingModifier(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Observation.subject is a reference param, indexed into sp_reference — the
	// table :missing previously failed to consult.
	pat, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	patID := pat["id"].(string)

	withSubject, _ := s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"subject":      map[string]any{"reference": "Patient/" + patID},
		"code":         map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8310-5"}}},
	})
	withID := withSubject["id"].(string)

	noSubject, _ := s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"code":         map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8310-5"}}},
	})
	noID := noSubject["id"].(string)

	// subject:missing=true → only the Observation without a subject.
	missing, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"subject:missing": {"true"}},
	})
	if err != nil {
		t.Fatalf("Search subject:missing=true: %v", err)
	}
	if missing.Total != 1 || missing.Entries[0]["id"] != noID {
		t.Errorf("subject:missing=true expected only %s, got total=%d", noID, missing.Total)
	}

	// subject:missing=false → only the Observation with a subject.
	present, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Observation",
		Params:       map[string][]string{"subject:missing": {"false"}},
	})
	if err != nil {
		t.Fatalf("Search subject:missing=false: %v", err)
	}
	if present.Total != 1 || present.Entries[0]["id"] != withID {
		t.Errorf("subject:missing=false expected only %s, got total=%d", withID, present.Total)
	}
}

func TestSearch_DeletedResourcesExcluded(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	created, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	id := created["id"].(string)
	s.Delete(ctx, "Patient", id)

	result, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_id": {id}},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if result.Total != 0 {
		t.Errorf("deleted resource should not appear in search, got total=%d", result.Total)
	}
}

// ─── FetchReferences ──────────────────────────────────────────────────────────

func TestFetchReferences_Forward(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	org, _ := s.Create(ctx, "Organization", map[string]any{
		"resourceType": "Organization",
		"name":         "General Hospital",
	})
	orgID := org["id"].(string)

	pat, _ := s.Create(ctx, "Patient", map[string]any{
		"resourceType":         "Patient",
		"managingOrganization": map[string]any{"reference": "Organization/" + orgID},
	})
	patID := pat["id"].(string)

	refs, err := s.FetchReferences(ctx, "Patient", patID, false)
	if err != nil {
		t.Fatalf("FetchReferences (forward): %v", err)
	}
	if len(refs) == 0 {
		t.Fatal("expected ≥1 forward reference (Organization)")
	}
	found := false
	for _, r := range refs {
		if r["id"] == orgID {
			found = true
		}
	}
	if !found {
		t.Errorf("expected orgID %q in forward refs, got: %v", orgID, refs)
	}
}

func TestFetchReferences_Reverse(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	pat, _ := s.Create(ctx, "Patient", map[string]any{"resourceType": "Patient"})
	patID := pat["id"].(string)

	obs, _ := s.Create(ctx, "Observation", map[string]any{
		"resourceType": "Observation",
		"status":       "final",
		"subject":      map[string]any{"reference": "Patient/" + patID},
		"code": map[string]any{
			"coding": []any{
				map[string]any{"system": "http://loinc.org", "code": "8310-5"},
			},
		},
	})
	obsID := obs["id"].(string)

	refs, err := s.FetchReferences(ctx, "Patient", patID, true)
	if err != nil {
		t.Fatalf("FetchReferences (reverse): %v", err)
	}
	found := false
	for _, r := range refs {
		if r["id"] == obsID {
			found = true
		}
	}
	if !found {
		t.Errorf("expected obsID %q in reverse refs, got: %v", obsID, refs)
	}
}

func TestSearch_IncludeAndRevIncludeAcrossEntries(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	var orgIDs, patIDs []string
	for i := 0; i < 2; i++ {
		org, err := s.Create(ctx, "Organization", map[string]any{"resourceType": "Organization", "name": fmt.Sprint("Org ", i)})
		if err != nil {
			t.Fatal(err)
		}
		orgIDs = append(orgIDs, org["id"].(string))
	}
	for _, orgID := range []string{orgIDs[0], orgIDs[0], orgIDs[1]} {
		pat, err := s.Create(ctx, "Patient", map[string]any{
			"resourceType":         "Patient",
			"managingOrganization": map[string]any{"reference": "Organization/" + orgID},
		})
		if err != nil {
			t.Fatal(err)
		}
		patIDs = append(patIDs, pat["id"].(string))
	}

	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"_id": {strings.Join(patIDs, ",")}, "_include": {"Patient:organization"}},
		Total:        "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, e := range res.Entries {
		ref := e["managingOrganization"].(map[string]any)["reference"].(string)
		if id := strings.TrimPrefix(ref, "Organization/"); !slices.Contains(want, id) {
			want = append(want, id)
		}
	}
	var got []string
	for _, inc := range res.Included {
		got = append(got, inc["id"].(string))
	}
	if len(res.Entries) != 3 || !slices.Equal(got, want) {
		t.Fatalf("_include: %d entries, included %v, want %v", len(res.Entries), got, want)
	}

	res, err = s.Search(ctx, store.SearchParams{
		ResourceType: "Organization",
		Params:       map[string][]string{"_id": {strings.Join(orgIDs, ",")}, "_revinclude": {"Patient:organization"}},
		Total:        "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	got = got[:0]
	for _, inc := range res.Included {
		got = append(got, inc["id"].(string))
	}
	slices.Sort(got)
	want = slices.Clone(patIDs)
	slices.Sort(want)
	if len(res.Entries) != 2 || !slices.Equal(got, want) {
		t.Fatalf("_revinclude: %d entries, included %v, want %v", len(res.Entries), got, want)
	}
}

// TestSearch_IncludeHonoursParamValue checks that _include and _revinclude
// follow only the reference the value names, not every reference of the
// matched resources.
func TestSearch_IncludeHonoursParamValue(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	mustCreate := func(rt string, body map[string]any) string {
		t.Helper()
		body["resourceType"] = rt
		res, err := s.Create(ctx, rt, body)
		if err != nil {
			t.Fatalf("create %s: %v", rt, err)
		}
		return res["id"].(string)
	}
	ref := func(rt, id string) map[string]any { return map[string]any{"reference": rt + "/" + id} }

	patID := mustCreate("Patient", map[string]any{})
	pracID := mustCreate("Practitioner", map[string]any{})
	obsID := mustCreate("Observation", map[string]any{
		"status":    "final",
		"code":      map[string]any{"text": "x"},
		"subject":   ref("Patient", patID),
		"performer": []any{ref("Practitioner", pracID)},
	})
	encID := mustCreate("Encounter", map[string]any{
		"status":  "finished",
		"class":   map[string]any{"code": "AMB"},
		"subject": ref("Patient", patID),
	})

	search := func(rt, name string, values ...string) []string {
		t.Helper()
		res, err := s.Search(ctx, store.SearchParams{
			ResourceType: rt,
			Params:       map[string][]string{"_id": {map[string]string{"Observation": obsID, "Patient": patID}[rt]}, name: values},
			Total:        "none",
		})
		if err != nil {
			t.Fatalf("%s %s=%v: %v", rt, name, values, err)
		}
		var got []string
		for _, inc := range res.Included {
			got = append(got, inc["resourceType"].(string)+"/"+inc["id"].(string))
		}
		slices.Sort(got)
		return got
	}
	check := func(got []string, want ...string) {
		t.Helper()
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("included %v, want %v", got, want)
		}
	}

	pat, prac, obs, enc := "Patient/"+patID, "Practitioner/"+pracID, "Observation/"+obsID, "Encounter/"+encID

	check(search("Observation", "_include", "Observation:subject"), pat)
	check(search("Observation", "_include", "Observation:performer"), prac)
	check(search("Observation", "_include", "Observation:performer:Practitioner"), prac)
	check(search("Observation", "_include", "Observation:performer:Organization"))
	check(search("Observation", "_include", "Observation:subject", "Observation:performer"), pat, prac)
	check(search("Observation", "_include", "Observation:*"), pat, prac)
	check(search("Observation", "_include", "*"), pat, prac)
	check(search("Observation", "_include", "Encounter:subject"))

	check(search("Patient", "_revinclude", "Observation:subject"), obs)
	check(search("Patient", "_revinclude", "Encounter:subject"), enc)
	check(search("Patient", "_revinclude", "Encounter:*"), enc)
	check(search("Patient", "_revinclude", "*"), obs, enc)
	check(search("Patient", "_revinclude", "Observation:subject:Group"))

	for _, bad := range []string{"Observation", "Observation:code", "Observation:nosuch"} {
		_, err := s.Search(ctx, store.SearchParams{
			ResourceType: "Observation",
			Params:       map[string][]string{"_include": {bad}},
			Total:        "none",
		})
		var invalid *store.InvalidParamError
		if !errors.As(err, &invalid) {
			t.Fatalf("_include=%s: want InvalidParamError, got %v", bad, err)
		}
	}
}

// TestSearch_IncludeIterate checks that :iterate includes also follow the
// references of included resources, repeating until nothing new is found,
// while _include and _revinclude without :iterate apply to the matches only.
// The data is a group Task, two item Tasks that are part of it and focus on a
// ServiceRequest each, and a Consent about the first ServiceRequest.
func TestSearch_IncludeIterate(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	mustCreate := func(rt string, body map[string]any) string {
		t.Helper()
		body["resourceType"] = rt
		res, err := s.Create(ctx, rt, body)
		if err != nil {
			t.Fatalf("create %s: %v", rt, err)
		}
		return rt + "/" + res["id"].(string)
	}
	ref := func(key string) map[string]any { return map[string]any{"reference": key} }
	task := func(code string, extra map[string]any) map[string]any {
		body := map[string]any{"status": "requested", "intent": "order",
			"code": map[string]any{"coding": []any{map[string]any{"system": "urn:test:iterate", "code": code}}}}
		maps.Copy(body, extra)
		return body
	}

	pat := mustCreate("Patient", map[string]any{})
	sr1 := mustCreate("ServiceRequest", map[string]any{"status": "active", "intent": "order", "subject": ref(pat)})
	sr2 := mustCreate("ServiceRequest", map[string]any{"status": "active", "intent": "order", "subject": ref(pat)})
	group := mustCreate("Task", task("group", nil))
	item1 := mustCreate("Task", task("item", map[string]any{"partOf": []any{ref(group)}, "focus": ref(sr1)}))
	item2 := mustCreate("Task", task("item", map[string]any{"partOf": []any{ref(group)}, "focus": ref(sr2)}))
	consent := mustCreate("Consent", map[string]any{"status": "active", "patient": ref(pat),
		"provision": map[string]any{"data": []any{map[string]any{"meaning": "related", "reference": ref(sr1)}}}})

	search := func(params map[string][]string) (matches, included []string) {
		t.Helper()
		res, err := s.Search(ctx, store.SearchParams{ResourceType: "Task", Params: params, Total: "none"})
		if err != nil {
			t.Fatalf("search %v: %v", params, err)
		}
		key := func(r map[string]any) string { return r["resourceType"].(string) + "/" + r["id"].(string) }
		for _, r := range res.Entries {
			matches = append(matches, key(r))
		}
		for _, r := range res.Included {
			included = append(included, key(r))
		}
		slices.Sort(matches)
		slices.Sort(included)
		return matches, included
	}
	check := func(name string, params map[string][]string, wantMatches, wantIncluded []string) {
		t.Helper()
		slices.Sort(wantMatches)
		slices.Sort(wantIncluded)
		m, inc := search(params)
		if !slices.Equal(m, wantMatches) || !slices.Equal(inc, wantIncluded) {
			t.Errorf("%s: matches %v included %v, want matches %v included %v", name, m, inc, wantMatches, wantIncluded)
		}
	}
	groupCode := []string{"urn:test:iterate|group"}

	check("plain include, iterate revinclude on its results",
		map[string][]string{"part-of": {group}, "_include": {"Task:part-of", "Task:focus"},
			"_revinclude:iterate": {"Consent:data:ServiceRequest"}},
		[]string{item1, item2}, []string{group, sr1, sr2, consent})
	check("include without iterate applies to matches only",
		map[string][]string{"code": groupCode, "_revinclude": {"Task:part-of"}, "_include": {"Task:focus"},
			"_revinclude:iterate": {"Consent:data:ServiceRequest"}},
		[]string{group}, []string{item1, item2})
	check("revinclude without iterate applies to matches only",
		map[string][]string{"code": groupCode, "_revinclude": {"Task:part-of", "Consent:data:ServiceRequest"},
			"_include:iterate": {"Task:focus"}},
		[]string{group}, []string{item1, item2, sr1, sr2})
	check("iterate repeats until nothing new",
		map[string][]string{"code": groupCode, "_revinclude": {"Task:part-of"}, "_include:iterate": {"Task:focus"},
			"_revinclude:iterate": {"Consent:data:ServiceRequest"}},
		[]string{group}, []string{item1, item2, sr1, sr2, consent})
	check("iterate include from another source type",
		map[string][]string{"code": groupCode, "_revinclude": {"Task:part-of"},
			"_include:iterate": {"Task:focus", "Consent:patient"}, "_revinclude:iterate": {"Consent:data:ServiceRequest"}},
		[]string{group}, []string{item1, item2, sr1, sr2, consent, pat})
	check(":recurse works like :iterate",
		map[string][]string{"code": groupCode, "_revinclude": {"Task:part-of"}, "_include:recurse": {"Task:focus"}},
		[]string{group}, []string{item1, item2, sr1, sr2})
	check("an included resource that is also a match appears once",
		map[string][]string{"code": {"urn:test:iterate|group,urn:test:iterate|item"}, "_include": {"Task:part-of"}},
		[]string{group, item1, item2}, nil)

	_, err := s.Search(ctx, store.SearchParams{ResourceType: "Task",
		Params: map[string][]string{"_include:iterate": {"Task:nosuch"}}, Total: "none"})
	var invalid *store.InvalidParamError
	if !errors.As(err, &invalid) {
		t.Fatalf("_include:iterate=Task:nosuch: want InvalidParamError, got %v", err)
	}
}

// ─── SearchParameter sync ─────────────────────────────────────────────────────

func TestSyncSearchParameter_UpsertAndLookup(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	// Create a custom SearchParameter resource
	spBody := map[string]any{
		"resourceType": "SearchParameter",
		"code":         "my-custom-param",
		"type":         "string",
		"base":         []any{"Patient"},
		"expression":   "Patient.extension('http://example.com/custom')",
	}
	if err := s.SyncSearchParameter(ctx, spBody); err != nil {
		t.Fatalf("SyncSearchParameter: %v", err)
	}

	// Should now be in the registry
	def, ok := reg.Lookup("Patient", "my-custom-param")
	if !ok {
		t.Fatal("expected custom param to be in registry after sync")
	}
	if !def.IsCustom {
		t.Error("expected IsCustom=true")
	}
	if def.ParamType != "string" {
		t.Errorf("expected type=string, got %q", def.ParamType)
	}
}

func TestSyncSearchParameter_NotifiesChange(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN search_param_definitions_changed"); err != nil {
		t.Fatalf("listen: %v", err)
	}

	spBody := map[string]any{
		"resourceType": "SearchParameter",
		"code":         "notify-param",
		"type":         "string",
		"base":         []any{"Patient"},
		"expression":   "Patient.extension('http://example.com/notify')",
	}
	if err := s.SyncSearchParameter(ctx, spBody); err != nil {
		t.Fatalf("SyncSearchParameter: %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if _, err := conn.WaitForNotification(waitCtx); err != nil {
		t.Fatalf("wait for notification: %v", err)
	}
}

func TestDeleteSearchParameter_RemovesFromRegistry(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	// Create and sync a SearchParameter resource
	spBody := map[string]any{
		"resourceType": "SearchParameter",
		"code":         "delete-me-param",
		"type":         "token",
		"base":         []any{"Observation"},
		"expression":   "Observation.extension('http://example.com/dm')",
	}
	s.SyncSearchParameter(ctx, spBody)

	// Persist it as a resource so DeleteSearchParameter can find it
	created, _ := s.Create(ctx, "SearchParameter", spBody)
	resourceID := created["id"].(string)

	if err := s.DeleteSearchParameter(ctx, resourceID); err != nil {
		t.Fatalf("DeleteSearchParameter: %v", err)
	}

	_, stillExists := reg.Lookup("Observation", "delete-me-param")
	if stillExists {
		t.Error("expected param to be removed from registry after delete")
	}
}

// A SearchParameter whose code matches a base definition must not replace it in
// the registry, which every tenant shares: the database keeps the base row, so
// the registry must too.
func TestSyncSearchParameter_LeavesBuiltInDefinition(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	before, ok := reg.Lookup("Patient", "identifier")
	if !ok || before.IsCustom {
		t.Fatalf("seeded registry: Patient.identifier = %+v, %v; want a base definition", before, ok)
	}
	for _, typ := range []string{"token", "string"} {
		if err := s.SyncSearchParameter(ctx, map[string]any{
			"resourceType": "SearchParameter",
			"code":         "identifier",
			"type":         typ,
			"base":         []any{"Patient"},
			"expression":   "Patient.gender",
		}); err != nil {
			t.Fatalf("SyncSearchParameter (%s): %v", typ, err)
		}
		after, ok := reg.Lookup("Patient", "identifier")
		if !ok || after.FHIRPath != before.FHIRPath || after.ParamType != before.ParamType || after.IsCustom {
			t.Errorf("type %s: Patient.identifier = %+v, %v; want unchanged %+v", typ, after, ok, before)
		}
	}
}

// With several bases, the ones without a built-in definition are still added.
func TestSyncSearchParameter_AddsOnlyBasesWithoutBuiltIn(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	if err := s.SyncSearchParameter(ctx, map[string]any{
		"resourceType": "SearchParameter",
		"code":         "gender",
		"type":         "token",
		"base":         []any{"Patient", "Observation"},
		"expression":   "Patient.gender | Observation.extension('http://example.com/gender')",
	}); err != nil {
		t.Fatalf("SyncSearchParameter: %v", err)
	}
	if def, _ := reg.Lookup("Patient", "gender"); def.IsCustom {
		t.Errorf("Patient.gender replaced by the custom definition: %+v", def)
	}
	if def, ok := reg.Lookup("Observation", "gender"); !ok || !def.IsCustom {
		t.Errorf("Observation.gender = %+v, %v; want the custom definition", def, ok)
	}
}

// Narrowing a custom SearchParameter's base still removes the dropped type.
func TestSyncSearchParameter_NarrowingBaseRemovesDroppedType(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	sp := func(bases ...any) map[string]any {
		return map[string]any{
			"resourceType": "SearchParameter",
			"code":         "narrow-me",
			"type":         "string",
			"base":         bases,
			"expression":   "Patient.extension('http://example.com/n') | Observation.extension('http://example.com/n')",
		}
	}
	if err := s.SyncSearchParameter(ctx, sp("Patient", "Observation")); err != nil {
		t.Fatalf("SyncSearchParameter: %v", err)
	}
	if err := s.SyncSearchParameter(ctx, sp("Patient")); err != nil {
		t.Fatalf("SyncSearchParameter (narrowed): %v", err)
	}
	if _, ok := reg.Lookup("Patient", "narrow-me"); !ok {
		t.Error("Patient.narrow-me removed; want it kept")
	}
	if _, ok := reg.Lookup("Observation", "narrow-me"); ok {
		t.Error("Observation.narrow-me kept; want it removed after narrowing")
	}
}

func customSP(code, expr string, bases ...any) map[string]any {
	return map[string]any{
		"resourceType": "SearchParameter",
		"code":         code,
		"type":         "string",
		"base":         bases,
		"expression":   expr,
	}
}

// A custom search parameter belongs to the tenant that created it: another
// tenant's SearchParameter with the same code must not replace, narrow or
// delete it.
func TestSyncSearchParameter_OtherTenantCannotChangeCustomDefinition(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctxA := tenant.WithTenant(context.Background(), "tenant-a")
	ctxB := tenant.WithTenant(context.Background(), "tenant-b")
	const exprA = "Patient.name.given | Practitioner.name.given"

	if err := s.SyncSearchParameter(ctxA, customSP("nickname", exprA, "Patient", "Practitioner")); err != nil {
		t.Fatalf("tenant-a SyncSearchParameter: %v", err)
	}
	want := func(step string) {
		t.Helper()
		for _, rt := range []string{"Patient", "Practitioner"} {
			def, ok := reg.Lookup(rt, "nickname")
			if !ok || def.FHIRPath != exprA {
				t.Errorf("%s: %s.nickname = %+v (found %v); want tenant-a's definition", step, rt, def, ok)
			}
		}
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM search_param_definitions
			 WHERE param_name = 'nickname' AND fhirpath_expr = $1 AND owner_tenant = 'tenant-a'`, exprA).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 2 {
			t.Errorf("%s: %d stored tenant-a definitions; want 2", step, n)
		}
	}

	// Replace: same code and bases, different expression.
	if err := s.SyncSearchParameter(ctxB, customSP("nickname", "Patient.name.family | Practitioner.name.family", "Patient", "Practitioner")); err != nil {
		t.Fatalf("tenant-b SyncSearchParameter: %v", err)
	}
	want("after tenant-b replace")

	// Narrow: tenant-b re-posts with only Patient, which would drop Practitioner.
	if err := s.SyncSearchParameter(ctxB, customSP("nickname", "Patient.name.family", "Patient")); err != nil {
		t.Fatalf("tenant-b SyncSearchParameter (narrow): %v", err)
	}
	want("after tenant-b narrow")

	// Delete: tenant-b deletes its own SearchParameter with the same code.
	created, err := s.Create(ctxB, "SearchParameter", customSP("nickname", "Patient.name.family", "Patient", "Practitioner"))
	if err != nil {
		t.Fatalf("tenant-b Create: %v", err)
	}
	if err := s.DeleteSearchParameter(ctxB, created["id"].(string)); err != nil {
		t.Fatalf("tenant-b DeleteSearchParameter: %v", err)
	}
	want("after tenant-b delete")

	// The owner can still change and delete it.
	if err := s.SyncSearchParameter(ctxA, customSP("nickname", "Patient.name.given", "Patient")); err != nil {
		t.Fatalf("tenant-a SyncSearchParameter (update): %v", err)
	}
	if def, ok := reg.Lookup("Patient", "nickname"); !ok || def.FHIRPath != "Patient.name.given" {
		t.Errorf("tenant-a update: Patient.nickname = %+v (found %v); want the new expression", def, ok)
	}
	if _, ok := reg.Lookup("Practitioner", "nickname"); ok {
		t.Error("tenant-a narrow: Practitioner.nickname kept; want it removed")
	}
	ownSP, err := s.Create(ctxA, "SearchParameter", customSP("nickname", "Patient.name.given", "Patient"))
	if err != nil {
		t.Fatalf("tenant-a Create: %v", err)
	}
	if err := s.DeleteSearchParameter(ctxA, ownSP["id"].(string)); err != nil {
		t.Fatalf("tenant-a DeleteSearchParameter: %v", err)
	}
	if _, ok := reg.Lookup("Patient", "nickname"); ok {
		t.Error("tenant-a delete: Patient.nickname kept; want it removed")
	}
}

// Custom definitions stored before ownership was recorded have no owner; the
// first tenant to update one takes it over.
func TestSyncSearchParameter_ClaimsDefinitionWithoutOwner(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctxA := tenant.WithTenant(context.Background(), "tenant-a")
	ctxB := tenant.WithTenant(context.Background(), "tenant-b")

	if _, err := pool.Exec(context.Background(),
		`INSERT INTO search_param_definitions (resource_type, param_name, param_type, fhirpath_expr, is_custom)
		 VALUES ('Patient', 'legacy-code', 'string', 'Patient.name.text', TRUE)`); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncSearchParameter(ctxA, customSP("legacy-code", "Patient.name.given", "Patient")); err != nil {
		t.Fatalf("tenant-a SyncSearchParameter: %v", err)
	}
	if err := s.SyncSearchParameter(ctxB, customSP("legacy-code", "Patient.name.family", "Patient")); err != nil {
		t.Fatalf("tenant-b SyncSearchParameter: %v", err)
	}
	var owner, expr string
	if err := pool.QueryRow(context.Background(),
		`SELECT owner_tenant, fhirpath_expr FROM search_param_definitions WHERE resource_type = 'Patient' AND param_name = 'legacy-code'`).Scan(&owner, &expr); err != nil {
		t.Fatal(err)
	}
	if owner != "tenant-a" || expr != "Patient.name.given" {
		t.Errorf("owner %q, expression %q; want tenant-a and Patient.name.given", owner, expr)
	}
}

// Deleting a SearchParameter whose code matches a base definition must not
// remove the base definition from the registry.
func TestDeleteSearchParameter_LeavesBuiltInDefinition(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ctx := context.Background()

	spBody := map[string]any{
		"resourceType": "SearchParameter",
		"code":         "identifier",
		"type":         "token",
		"base":         []any{"Patient"},
		"expression":   "Patient.identifier",
	}
	created, err := s.Create(ctx, "SearchParameter", spBody)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SyncSearchParameter(ctx, spBody); err != nil {
		t.Fatalf("SyncSearchParameter: %v", err)
	}
	if err := s.DeleteSearchParameter(ctx, created["id"].(string)); err != nil {
		t.Fatalf("DeleteSearchParameter: %v", err)
	}
	if def, ok := reg.Lookup("Patient", "identifier"); !ok || def.IsCustom {
		t.Errorf("Patient.identifier = %+v, %v; want the base definition kept", def, ok)
	}
}

// ─── Concurrency ──────────────────────────────────────────────────────────────

// TestConcurrent_Updates fires N concurrent PUTs to the same resource and
// verifies that all succeed (due to FOR UPDATE lock serialisation) and that
// the final version equals N+1 (1 from Create + N updates).
func TestConcurrent_Updates(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const workers = 10

	created, err := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"active":       true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created["id"].(string)

	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.Update(ctx, "Patient", id, map[string]any{
				"resourceType": "Patient",
				"id":           id,
				"active":       i%2 == 0,
			}, -1)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("worker %d Update failed: %v", i, err)
		}
	}

	final, err := s.Read(ctx, "Patient", id)
	if err != nil {
		t.Fatalf("Read after concurrent updates: %v", err)
	}
	meta := final["meta"].(map[string]any)
	if meta["versionId"] != fmt.Sprintf("%d", workers+1) {
		t.Errorf("expected versionId=%d after %d concurrent updates, got %v", workers+1, workers, meta["versionId"])
	}
}

// TestConcurrent_Patches fires N concurrent PATCHes each setting a distinct
// field and verifies no lost-update: every field must be present in the result.
func TestConcurrent_Patches(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const workers = 5

	created, err := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
		"active":       true,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created["id"].(string)

	// Each goroutine patches a unique top-level extension field.
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.Patch(ctx, "Patient", id, map[string]any{
				fmt.Sprintf("x-field-%d", i): fmt.Sprintf("value-%d", i),
			})
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("worker %d Patch failed: %v", i, err)
		}
	}

	final, err := s.Read(ctx, "Patient", id)
	if err != nil {
		t.Fatalf("Read after concurrent patches: %v", err)
	}
	// Every distinct field set by each goroutine must survive.
	for i := range workers {
		key := fmt.Sprintf("x-field-%d", i)
		if final[key] != fmt.Sprintf("value-%d", i) {
			t.Errorf("lost update: field %q missing or wrong in final resource", key)
		}
	}
}

// TestConcurrent_DeleteIdempotent verifies that calling Delete from multiple
// goroutines simultaneously on the same resource does not produce errors;
// exactly one goroutine performs the delete, the rest get a clean nil return
// (idempotent 204 semantics).
func TestConcurrent_DeleteIdempotent(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const workers = 5

	created, err := s.Create(ctx, "Patient", map[string]any{
		"resourceType": "Patient",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created["id"].(string)

	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = s.Delete(ctx, "Patient", id)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("worker %d Delete returned unexpected error: %v", i, err)
		}
	}
}
