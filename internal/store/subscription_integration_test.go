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
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/testutil"
)

func newSubscription(status, criteria string) map[string]any {
	return map[string]any{
		"resourceType": "Subscription",
		"status":       status,
		"reason":       "test",
		"criteria":     criteria,
		"channel":      map[string]any{"type": "rest-hook", "endpoint": "https://example.org/hook"},
	}
}

// treeSubs returns the subscription ids stored in the tree of one tenant and
// resource type, or nil when there is no row.
func treeSubs(t *testing.T, pool *pgxpool.Pool, tenantID, resourceType string) []string {
	t.Helper()
	var raw []byte
	err := pool.QueryRow(context.Background(),
		`SELECT tree FROM subscription_trees WHERE tenant_id = $1 AND resource_type = $2`,
		tenantID, resourceType).Scan(&raw)
	if err != nil {
		return nil
	}
	tr, err := subscription.UnmarshalProto(resourceType, raw)
	if err != nil {
		t.Fatalf("decode stored tree: %v", err)
	}
	ids := make([]string, 0, len(tr.Subs))
	for id := range tr.Subs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func treeRowExists(t *testing.T, pool *pgxpool.Pool, tenantID, resourceType string) bool {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM subscription_trees WHERE tenant_id = $1 AND resource_type = $2`,
		tenantID, resourceType).Scan(&n); err != nil {
		t.Fatalf("count tree rows: %v", err)
	}
	return n > 0
}

func TestSubscriptionTreeLifecycle(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")

	created, err := s.Create(ctx, "Subscription", newSubscription("requested", "Observation?code=http://loinc.org|1975-2&status=final"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created["id"].(string)
	if created["status"] != "active" {
		t.Errorf("status = %v, want active", created["status"])
	}
	if got, _ := s.Read(ctx, "Subscription", id); got["status"] != "active" {
		t.Errorf("stored status = %v, want active", got["status"])
	}
	if got := treeSubs(t, pool, "tenant-a", "Observation"); len(got) != 1 || got[0] != id {
		t.Fatalf("Observation tree = %v, want [%s]", got, id)
	}

	// Moving the criteria to another resource type moves it between trees.
	if _, err := s.Update(ctx, "Subscription", id, newSubscription("active", "Condition?clinical-status=active"), -1); err != nil {
		t.Fatalf("update: %v", err)
	}
	if treeRowExists(t, pool, "tenant-a", "Observation") {
		t.Errorf("Observation tree row should be deleted once its last subscription moves away")
	}
	if got := treeSubs(t, pool, "tenant-a", "Condition"); len(got) != 1 {
		t.Errorf("Condition tree = %v, want [%s]", got, id)
	}

	// The client turns it off: it leaves the tree and keeps status off.
	off, err := s.Patch(ctx, "Subscription", id, map[string]any{"status": "off"})
	if err != nil {
		t.Fatalf("patch off: %v", err)
	}
	if off["status"] != "off" {
		t.Errorf("status = %v, want off", off["status"])
	}
	if got := treeSubs(t, pool, "tenant-a", "Condition"); len(got) != 0 {
		t.Errorf("Condition tree after off = %v, want empty", got)
	}

	// Requested again: back in, then deleted: out.
	if _, err := s.Patch(ctx, "Subscription", id, map[string]any{"status": "requested"}); err != nil {
		t.Fatalf("patch requested: %v", err)
	}
	if got := treeSubs(t, pool, "tenant-a", "Condition"); len(got) != 1 {
		t.Errorf("Condition tree after re-request = %v", got)
	}
	if err := s.Delete(ctx, "Subscription", id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if treeRowExists(t, pool, "tenant-a", "Condition") {
		t.Errorf("Condition tree row should be deleted after its last subscription is deleted")
	}

	// An off subscription is stored but never enters a tree.
	if _, err := s.Create(ctx, "Subscription", newSubscription("off", "Patient?gender=male")); err != nil {
		t.Fatalf("create off: %v", err)
	}
	if treeRowExists(t, pool, "tenant-a", "Patient") {
		t.Errorf("an off subscription should not create a tree row")
	}
}

func TestSubscriptionTreeRejectsBadCriteria(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	for _, c := range []string{"", "NotAType?x=1", "Observation?no-such-param=1"} {
		_, err := s.Create(ctx, "Subscription", newSubscription("requested", c))
		var ce store.SubscriptionInvalidError
		if !errors.As(err, &ce) {
			t.Errorf("criteria %q: err = %v, want SubscriptionInvalidError", c, err)
		}
	}
}

func TestSubscriptionTreePerTenant(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	for _, tn := range []string{"tenant-a", "tenant-b"} {
		ctx := tenant.WithTenant(context.Background(), tn)
		if _, err := s.Create(ctx, "Subscription", newSubscription("requested", "Observation?status=final")); err != nil {
			t.Fatalf("create in %s: %v", tn, err)
		}
	}
	if a, b := treeSubs(t, pool, "tenant-a", "Observation"), treeSubs(t, pool, "tenant-b", "Observation"); len(a) != 1 || len(b) != 1 || a[0] == b[0] {
		t.Fatalf("each tenant should hold its own tree: a=%v b=%v", a, b)
	}
}

// TestSubscriptionTreeConcurrentWrites checks the row lock: parallel creates
// on one tenant and type must all land in the tree.
func TestSubscriptionTreeConcurrentWrites(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code := []string{"final", "amended", "preliminary", "registered"}[i%4]
			_, err := s.Create(ctx, "Subscription", newSubscription("requested", "Observation?status="+code))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	if got := treeSubs(t, pool, "tenant-a", "Observation"); len(got) != n {
		t.Fatalf("tree holds %d subscriptions, want %d", len(got), n)
	}
}

// TestSubscriptionTreeLastRemovalRace removes the only subscription of a type
// (which deletes the tree row) while another write adds one to that type.
func TestSubscriptionTreeLastRemovalRace(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	for i := 0; i < 40; i++ {
		first, err := s.Create(ctx, "Subscription", newSubscription("requested", "Patient?gender=male"))
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		var wg sync.WaitGroup
		var delErr, createErr error
		var created map[string]any
		wg.Add(2)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				delErr = s.Delete(ctx, "Subscription", first["id"].(string))
			} else {
				_, delErr = s.Patch(ctx, "Subscription", first["id"].(string), map[string]any{"status": "off"})
			}
		}()
		go func() {
			defer wg.Done()
			created, createErr = s.Create(ctx, "Subscription", newSubscription("requested", "Patient?gender=female"))
		}()
		wg.Wait()
		if delErr != nil || createErr != nil {
			t.Fatalf("round %d: remove err = %v, create err = %v", i, delErr, createErr)
		}
		if got := treeSubs(t, pool, "tenant-a", "Patient"); len(got) != 1 || got[0] != created["id"] {
			t.Fatalf("round %d: Patient tree = %v, want only %v", i, got, created["id"])
		}
		if err := s.Delete(ctx, "Subscription", created["id"].(string)); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
	}
}

// TestSubscriptionTreeCrossMoveNoDeadlock moves two subscriptions between the
// same two types in opposite directions at the same time.
func TestSubscriptionTreeCrossMoveNoDeadlock(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	obs := "Observation?status=final"
	cond := "Condition?clinical-status=active"
	a, err := s.Create(ctx, "Subscription", newSubscription("requested", obs))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create(ctx, "Subscription", newSubscription("requested", cond))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		ca, cb := cond, obs
		if i%2 == 1 {
			ca, cb = obs, cond
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errs[0] = s.Update(ctx, "Subscription", a["id"].(string), newSubscription("active", ca), -1)
		}()
		go func() {
			defer wg.Done()
			_, errs[1] = s.Update(ctx, "Subscription", b["id"].(string), newSubscription("active", cb), -1)
		}()
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: %v / %v", i, errs[0], errs[1])
		}
	}
	if o, c := treeSubs(t, pool, "tenant-a", "Observation"), treeSubs(t, pool, "tenant-a", "Condition"); len(o) != 1 || len(c) != 1 {
		t.Fatalf("trees after moves: Observation=%v Condition=%v", o, c)
	}
}

// TestSubscriptionTreeBackfill covers Subscriptions that were active before
// trees existed: the first write that puts one into a type builds that type's
// tree from every stored active Subscription.
func TestSubscriptionTreeBackfill(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	insert := func(id, status, criteria string) {
		t.Helper()
		body := `{"resourceType":"Subscription","id":"` + id + `","status":"` + status + `","reason":"old","criteria":"` + criteria + `","channel":{"type":"rest-hook"}}`
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO resources (tenant_id, fhir_id, resource_type, resource_json) VALUES ('tenant-a', $1, 'Subscription', $2)`,
			id, body); err != nil {
			t.Fatalf("insert legacy row: %v", err)
		}
	}
	insert("old-1", "active", "Observation?status=final")
	insert("old-2", "active", "Observation?code=http://loinc.org|1975-2")
	insert("old-off", "off", "Observation?status=final")
	insert("old-bad", "active", "Observation?no-such-param=1")
	insert("old-long", "active", "X"+strings.Repeat("y", 150)+"?a=b")

	// Turning off a legacy row whose type the server does not know works and
	// creates no tree. Deleting one with criteria that no longer parse works;
	// it locks its type's tree, which builds it from the valid active rows.
	if _, err := s.Patch(ctx, "Subscription", "old-long", map[string]any{"status": "off"}); err != nil {
		t.Fatalf("patch legacy long criteria: %v", err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM subscription_trees WHERE tenant_id = 'tenant-a'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("off of an unknown-type row created %d tree rows (err %v)", n, err)
	}
	if err := s.Delete(ctx, "Subscription", "old-bad"); err != nil {
		t.Fatalf("delete legacy bad criteria: %v", err)
	}
	if got := treeSubs(t, pool, "tenant-a", "Observation"); strings.Join(got, ",") != "old-1,old-2" {
		t.Fatalf("Observation tree after delete = %v, want [old-1 old-2]", got)
	}

	created, err := s.Create(ctx, "Subscription", newSubscription("requested", "Observation?category=vital-signs"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	want := []string{created["id"].(string), "old-1", "old-2"}
	sort.Strings(want)
	if got := treeSubs(t, pool, "tenant-a", "Observation"); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Observation tree = %v, want %v", got, want)
	}
}

// TestSubscriptionTreeLazyBuildVsRemoval turns off or deletes a legacy active
// Subscription while another write lazily builds the same type's tree. The
// removal must wait for the build and take the Subscription out of it.
func TestSubscriptionTreeLazyBuildVsRemoval(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	for i := 0; i < 30; i++ {
		legacy := fmt.Sprintf("legacy-%d", i)
		body := `{"resourceType":"Subscription","id":"` + legacy + `","status":"active","reason":"old","criteria":"Observation?code=old","channel":{"type":"rest-hook"}}`
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO resources (tenant_id, fhir_id, resource_type, resource_json) VALUES ('tenant-a', $1, 'Subscription', $2)`,
			legacy, body); err != nil {
			t.Fatalf("insert legacy row: %v", err)
		}
		var wg sync.WaitGroup
		var remErr, createErr error
		var created map[string]any
		wg.Add(2)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_, remErr = s.Patch(ctx, "Subscription", legacy, map[string]any{"status": "off"})
			} else {
				remErr = s.Delete(ctx, "Subscription", legacy)
			}
		}()
		go func() {
			defer wg.Done()
			created, createErr = s.Create(ctx, "Subscription", newSubscription("requested", "Observation?code=new"))
		}()
		wg.Wait()
		if remErr != nil || createErr != nil {
			t.Fatalf("round %d: remove err = %v, create err = %v", i, remErr, createErr)
		}
		if got := treeSubs(t, pool, "tenant-a", "Observation"); len(got) != 1 || got[0] != created["id"] {
			t.Fatalf("round %d: Observation tree = %v, want only %v", i, got, created["id"])
		}
		if err := s.Delete(ctx, "Subscription", created["id"].(string)); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		if treeRowExists(t, pool, "tenant-a", "Observation") {
			t.Fatalf("round %d: tree row should be gone after cleanup", i)
		}
	}
}

// TestSubscriptionTreeBundleNoDeadlock runs transaction Bundles whose entries
// touch the same types in opposite orders at the same time.
func TestSubscriptionTreeBundleNoDeadlock(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	types := []string{"Observation?status=final", "Condition?clinical-status=active", "Encounter?status=finished"}
	for _, c := range types {
		if _, err := s.Create(ctx, "Subscription", newSubscription("requested", c)); err != nil {
			t.Fatal(err)
		}
	}
	bundle := func(order []int) []store.BundleEntryRequest {
		var entries []store.BundleEntryRequest
		for _, i := range order {
			entries = append(entries, store.BundleEntryRequest{Method: "POST", URL: "Subscription", Resource: newSubscription("requested", types[i])})
		}
		return entries
	}
	orders := [][]int{{0, 1, 2}, {2, 1, 0}, {1, 2, 0}, {0, 2, 1}}
	for round := 0; round < 30; round++ {
		var wg sync.WaitGroup
		errs := make([]error, len(orders))
		for i, o := range orders {
			wg.Add(1)
			go func(i int, o []int) {
				defer wg.Done()
				_, errs[i] = s.ExecuteBundle(ctx, "transaction", "http://test/fhir/r4", bundle(o))
			}(i, o)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d bundle %d: %v", round, i, err)
			}
		}
	}
	for _, rt := range []string{"Observation", "Condition", "Encounter"} {
		if got := treeSubs(t, pool, "tenant-a", rt); len(got) != 1+30*len(orders) {
			t.Fatalf("%s tree holds %d, want %d", rt, len(got), 1+30*len(orders))
		}
	}
}

// TestSubscriptionTreeSingleVsBundleNoDeadlock writes the same Subscription
// with a single update and a transaction Bundle at the same time. Both paths
// must lock the Subscription row before the tree rows.
func TestSubscriptionTreeSingleVsBundleNoDeadlock(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	created, err := s.Create(ctx, "Subscription", newSubscription("requested", "Observation?code=seed"))
	if err != nil {
		t.Fatal(err)
	}
	id := created["id"].(string)
	for i := 0; i < 60; i++ {
		var wg sync.WaitGroup
		var singleErr, txErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			switch i % 3 {
			case 0:
				_, singleErr = s.Update(ctx, "Subscription", id, newSubscription("active", fmt.Sprintf("Observation?code=single-%d", i)), -1)
			case 1:
				_, singleErr = s.Patch(ctx, "Subscription", id, map[string]any{"criteria": fmt.Sprintf("Condition?code=single-%d", i)})
			default:
				_, singleErr = s.Update(ctx, "Subscription", id, newSubscription("off", "Observation?code=off"), -1)
			}
		}()
		go func() {
			defer wg.Done()
			body := newSubscription("active", fmt.Sprintf("Observation?code=tx-%d", i))
			body["id"] = id
			_, txErr = s.ExecuteBundle(ctx, "transaction", "http://test/fhir/r4",
				[]store.BundleEntryRequest{{Method: "PUT", URL: "Subscription/" + id, Resource: body}})
		}()
		wg.Wait()
		if singleErr != nil || txErr != nil {
			t.Fatalf("round %d: single err = %v, tx err = %v", i, singleErr, txErr)
		}
	}
}

// With subscriptions disabled, a Subscription is stored exactly as sent.
func TestSubscriptionDisabledStoresOnly(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool))
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	body := newSubscription("requested", "Observation?no-such-param=1")
	body["channel"] = map[string]any{"type": "email"}
	created, err := s.Create(ctx, "Subscription", body)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created["status"] != "requested" {
		t.Errorf("status = %v, want requested", created["status"])
	}
	if _, err := s.ExecuteBundle(ctx, "transaction", "", []store.BundleEntryRequest{
		{Method: "POST", URL: "Subscription", Resource: newSubscription("active", "Observation?status=final")},
	}); err != nil {
		t.Fatalf("bundle: %v", err)
	}
	if treeRowExists(t, pool, "tenant-a", "Observation") {
		t.Error("a disabled server must not write subscription trees")
	}
}

func TestSubscriptionRejectsUndeliverableChannel(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), subscriptionsEnabled)
	ctx := tenant.WithTenant(context.Background(), "tenant-a")
	body := newSubscription("requested", "Observation?status=final")
	body["channel"] = map[string]any{"type": "email", "endpoint": "mailto:a@example.org"}
	var invalid store.SubscriptionInvalidError
	if _, err := s.Create(ctx, "Subscription", body); !errors.As(err, &invalid) {
		t.Errorf("err = %v, want SubscriptionInvalidError", err)
	}
	body["status"] = "off"
	if _, err := s.Create(ctx, "Subscription", body); err != nil {
		t.Errorf("an off Subscription must still be stored: %v", err)
	}
}
