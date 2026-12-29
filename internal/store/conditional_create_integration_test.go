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

package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/testutil"
)

func patientWithMRN(system, value string) map[string]any {
	return map[string]any{
		"resourceType": "Patient",
		"identifier": []any{map[string]any{
			"system": system,
			"value":  value,
		}},
	}
}

// TestConditionalCreate_LockBeforeInsert proves the match and the insert share
// the advisory lock. An outside transaction holds the same key. ConditionalCreate
// must block before inserting, and once a row appears and the lock is released
// it returns that row instead of creating a second one.
func TestConditionalCreate_LockBeforeInsert(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := New(pool, reg)
	ctx := context.Background()

	const (
		system = "http://hospital.example"
		value  = "MRN-123"
	)
	// Percent-encoding and the raw "|" must take the same lock. The row inserted
	// below matches this identifier, so the waiter has to return it.
	rawQuery := "identifier=" + system + "|" + value
	key, err := conditionalLockKey(tenant.Default, "Patient", "identifier="+system+"%7C"+value)
	if err != nil {
		t.Fatal(err)
	}

	hold, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	tx, err := hold.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_config('app.current_tenant', $1, true)`, tenant.Default); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		res     map[string]any
		created bool
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		res, created, err := s.ConditionalCreate(ctx, "Patient", rawQuery, patientWithMRN(system, value), nil)
		done <- outcome{res, created, err}
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			// An insert or a search before the lock would already hold a
			// relation lock on resources for the rest of the transaction.
			// The waiter is blocked inside pg_advisory_xact_lock, so that
			// lock is visible here. Committed-row counts would miss an
			// uncommitted insert.
			var resourceLocks int
			if err := pool.QueryRow(ctx, `
				SELECT count(*)
				FROM pg_stat_activity a
				JOIN pg_locks l ON l.pid = a.pid
				JOIN pg_class c ON c.oid = l.relation
				WHERE a.query LIKE '%pg_advisory_xact_lock%'
				  AND c.relname = 'resources'
				  AND a.pid <> pg_backend_pid()`).Scan(&resourceLocks); err != nil {
				t.Fatal(err)
			}
			if resourceLocks != 0 {
				t.Fatalf("conditional create touched resources before pg_advisory_xact_lock was granted (%d locks)", resourceLocks)
			}
			break
		}
		select {
		case got := <-done:
			t.Fatalf("conditional create finished without waiting on the lock: created=%v err=%v id=%v", got.created, got.err, got.res["id"])
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for conditional create to block on pg_advisory_xact_lock")
		}
		time.Sleep(20 * time.Millisecond)
	}

	seeded, err := s.Create(ctx, "Patient", patientWithMRN(system, value))
	if err != nil {
		t.Fatal(err)
	}
	seededID, _ := seeded["id"].(string)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.created {
			t.Fatal("match after the lock returned created=true; the existing row should be returned")
		}
		if id, _ := got.res["id"].(string); id != seededID {
			t.Fatalf("returned id %q, want existing %q", id, seededID)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("conditional create did not return after the lock was released")
	}

	found, err := s.Search(ctx, SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"identifier": {system + "|" + value}},
		Total:        "accurate",
	})
	if err != nil {
		t.Fatal(err)
	}
	if found.Total != 1 {
		t.Fatalf("want exactly 1 Patient, got %d", found.Total)
	}
}

func TestConditionalCreate_ConcurrentSameIfNoneExist(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := New(pool, reg)
	ctx := context.Background()

	const (
		n      = 8
		system = "http://hospital.example"
		value  = "MRN-race"
	)
	query := "identifier=" + system + "|" + value

	var wg sync.WaitGroup
	start := make(chan struct{})
	type result struct {
		id      string
		created bool
		err     error
	}
	results := make([]result, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res, created, err := s.ConditionalCreate(ctx, "Patient", query, patientWithMRN(system, value), nil)
			id, _ := res["id"].(string)
			results[i] = result{id, created, err}
		}(i)
	}
	close(start)
	wg.Wait()

	var createdN int
	var id string
	for _, r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.created {
			createdN++
		}
		if id == "" {
			id = r.id
		} else if r.id != id {
			t.Fatalf("conditional creates returned different ids %q and %q", id, r.id)
		}
	}
	if createdN != 1 {
		t.Fatalf("want exactly one insert, got %d", createdN)
	}
	found, err := s.Search(ctx, SearchParams{
		ResourceType: "Patient",
		Params:       map[string][]string{"identifier": {system + "|" + value}},
		Total:        "accurate",
	})
	if err != nil {
		t.Fatal(err)
	}
	if found.Total != 1 {
		t.Fatalf("want exactly 1 Patient, got %d", found.Total)
	}
}

func TestBundle_ConditionalCreateAndUpdate_Concurrent(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := New(pool, reg)
	ctx := context.Background()

	const n = 6
	run := func(t *testing.T, entry BundleEntryRequest, identifier string) {
		t.Helper()
		var wg sync.WaitGroup
		start := make(chan struct{})
		statuses := make([]string, n)
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				// Copy the entry so concurrent bundles do not share the body map.
				body := map[string]any{}
				for k, v := range entry.Resource {
					body[k] = v
				}
				e := entry
				e.Resource = body
				results, err := s.ExecuteBundle(ctx, "transaction", "", []BundleEntryRequest{e})
				errs[i] = err
				if err == nil && len(results) == 1 {
					statuses[i] = results[0].Status
				}
			}(i)
		}
		close(start)
		wg.Wait()

		var createdN int
		for i := range statuses {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			switch statuses[i] {
			case "201 Created":
				createdN++
			case "200 OK":
			default:
				t.Fatalf("entry status %q, want 201 Created or 200 OK", statuses[i])
			}
		}
		if createdN != 1 {
			t.Fatalf("want exactly one create, got %d (statuses %v)", createdN, statuses)
		}
		found, err := s.Search(ctx, SearchParams{
			ResourceType: "Patient",
			Params:       map[string][]string{"identifier": {identifier}},
			Total:        "accurate",
		})
		if err != nil {
			t.Fatal(err)
		}
		if found.Total != 1 {
			t.Fatalf("want exactly 1 Patient for %s, got %d", identifier, found.Total)
		}
	}
	versionOf := func(t *testing.T, identifier string) string {
		t.Helper()
		found, err := s.Search(ctx, SearchParams{
			ResourceType: "Patient",
			Params:       map[string][]string{"identifier": {identifier}},
			Total:        "accurate",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(found.Entries) != 1 {
			t.Fatalf("want 1 entry, got %d", len(found.Entries))
		}
		meta, _ := found.Entries[0]["meta"].(map[string]any)
		version, _ := meta["versionId"].(string)
		return version
	}

	t.Run("create", func(t *testing.T) {
		run(t, BundleEntryRequest{
			Method:      "POST",
			URL:         "Patient",
			IfNoneExist: "identifier=http://hospital.example|MRN-bundle",
			Resource:    patientWithMRN("http://hospital.example", "MRN-bundle"),
		}, "http://hospital.example|MRN-bundle")
		// The other five requests must return the existing resource, not write
		// a new version of it.
		if got := versionOf(t, "http://hospital.example|MRN-bundle"); got != "1" {
			t.Fatalf("conditional create version = %q, want 1", got)
		}
	})
	t.Run("update-as-create", func(t *testing.T) {
		// The system is a URN. parseEntryURL rejects a request URL that
		// contains "://" anywhere, including inside a query value.
		run(t, BundleEntryRequest{
			Method:   "PUT",
			URL:      "Patient?identifier=urn:hospital:mrn|MRN-upd",
			Resource: patientWithMRN("urn:hospital:mrn", "MRN-upd"),
		}, "urn:hospital:mrn|MRN-upd")
		// One create plus one update per waiter. A skip (the conditional-create
		// outcome) would leave version 1.
		if got := versionOf(t, "urn:hospital:mrn|MRN-upd"); got != "6" {
			t.Fatalf("conditional update version = %q, want 6", got)
		}
	})
}
