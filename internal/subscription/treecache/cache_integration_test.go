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

package treecache

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/db"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/testutil"
)

const treeTenant = "tenant-a"

func eventually(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition did not become true")
}

func runtimePool(t *testing.T, admin *pgxpool.Pool, pauseListener *atomic.Bool) *pgxpool.Pool {
	t.Helper()
	for _, stmt := range []string{
		`CREATE ROLE fhir_app LOGIN PASSWORD 'app' NOSUPERUSER NOBYPASSRLS`,
		`GRANT USAGE ON SCHEMA public TO fhir_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO fhir_app`,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO fhir_app`,
	} {
		if _, err := admin.Exec(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := admin.Config()
	cfg.ConnConfig.User = "fhir_app"
	cfg.ConnConfig.Password = "app"
	cfg.ConnConfig.RuntimeParams["application_name"] = "treecache-test"

	// Pool dials stay available while the dedicated listener cannot reconnect.
	dial := cfg.ConnConfig.DialFunc
	cfg.BeforeConnect = func(_ context.Context, cfg *pgx.ConnConfig) error {
		cfg.DialFunc = dial
		return nil
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if pauseListener.Load() {
			return nil, errors.New("listener dial paused by test")
		}
		return dial(ctx, network, addr)
	}

	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func startListener(t *testing.T, c *Cache) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("listener exit: %v", err)
		}
	})
	eventually(t, func() bool { return cacheListening(c) })
}

func cacheListening(c *Cache) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.listening
}

func observationSubscription(status string) map[string]any {
	return map[string]any{
		"resourceType": "Subscription",
		"status":       "active",
		"reason":       "test",
		"criteria":     "Observation?status=" + status,
		"channel":      map[string]any{"type": "rest-hook", "endpoint": "https://example.org/hook"},
	}
}

func hasObservation(ctx context.Context, c *Cache, id, status string, version int64) bool {
	tree, got, ok, err := c.Get(ctx, treeTenant, "Observation")
	if err != nil || !ok || got != version {
		return false
	}
	sub := tree.Subs[id]
	if sub == nil {
		return false
	}
	return reflect.DeepEqual(sub.Preds["status"].Terms, []subscription.Term{{Clauses: [][]string{{status}}}})
}

func TestRuntimeRoleLifecycleAndReconnect(t *testing.T) {
	admin := testutil.MustSeededDB(t)
	var pauseListener atomic.Bool
	pool := runtimePool(t, admin, &pauseListener)
	s := store.New(pool, testutil.MustRegistry(t, pool), store.WithSubscriptionPublisher(discardPublisher{}, "matching", false))
	ctx := tenant.WithTenant(t.Context(), treeTenant)

	created, err := s.Create(ctx, "Subscription", observationSubscription("final"))
	if err != nil {
		t.Fatal(err)
	}
	id := created["id"].(string)
	for _, sql := range []string{
		`ALTER TABLE subscription_trees DROP COLUMN version`,
		`CREATE SEQUENCE subscription_tree_version_seq`,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateTables(ctx, admin); err != nil {
		t.Fatal(err)
	}
	var sequenceAccess bool
	err = admin.QueryRow(ctx, `SELECT has_sequence_privilege('fhir_app', 'subscription_tree_version_seq', 'USAGE')`).Scan(&sequenceAccess)
	if err != nil || sequenceAccess {
		t.Fatalf("app role legacy sequence access: %v, err=%v", sequenceAccess, err)
	}

	c := New(pool)
	startListener(t, c)
	if !hasObservation(ctx, c, id, "final", 0) {
		t.Fatal("migrated tree did not have version 0 and final status")
	}
	if ok, err := hasTree(ctx, c, "tenant-b"); err != nil || ok {
		t.Fatalf("other tenant tree: exists=%v, err=%v", ok, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := c.Run(runCtx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent Run did not fail immediately: %v", err)
	}

	if _, err := s.Update(ctx, "Subscription", id, observationSubscription("preliminary"), -1); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return hasObservation(ctx, c, id, "preliminary", 1) })

	c.invalidate(treeTenant + "/Observation/1")
	var readers sync.WaitGroup
	for range 20 {
		readers.Go(func() {
			for range 20 {
				if _, _, ok, err := c.Get(ctx, treeTenant, "Observation"); err != nil || !ok {
					t.Errorf("concurrent read: exists=%v, err=%v", ok, err)
					return
				}
			}
		})
	}
	_, updateErr := s.Update(ctx, "Subscription", id, observationSubscription("amended"), -1)
	readers.Wait()
	if updateErr != nil {
		t.Fatal(updateErr)
	}
	eventually(t, func() bool { return hasObservation(ctx, c, id, "amended", 2) })

	pauseListener.Store(true)
	var terminated bool
	err = admin.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE usename = 'fhir_app' AND application_name = 'treecache-test' AND query = 'LISTEN subscription_trees'`,
	).Scan(&terminated)
	if err != nil || !terminated {
		t.Fatalf("terminate app-role listener: %v, err=%v", terminated, err)
	}
	eventually(t, func() bool { return !cacheListening(c) })
	if !hasObservation(ctx, c, id, "amended", 2) {
		t.Fatal("old persisted tree was unavailable while disconnected")
	}
	if _, err := s.Update(ctx, "Subscription", id, observationSubscription("corrected"), -1); err != nil {
		t.Fatal(err)
	}
	if !hasObservation(ctx, c, id, "corrected", 3) {
		t.Fatal("disconnected read did not see the committed update")
	}
	c.mu.Lock()
	n := c.entries.Len()
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("cache retained %d entries while disconnected", n)
	}

	pauseListener.Store(false)
	eventually(t, func() bool { return cacheListening(c) })
	if !hasObservation(ctx, c, id, "corrected", 3) {
		t.Fatal("reconnected cache did not see the update committed during the outage")
	}

	if err := s.Delete(ctx, "Subscription", id); err != nil {
		t.Fatal(err)
	}
	created, err = s.Create(ctx, "Subscription", observationSubscription("final"))
	if err != nil {
		t.Fatal(err)
	}
	id = created["id"].(string)
	eventually(t, func() bool { return hasObservation(ctx, c, id, "final", 1) })
	if err := s.Delete(ctx, "Subscription", id); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		ok, err := hasTree(ctx, c, treeTenant)
		return err == nil && !ok
	})
}

func TestRolledBackSubscriptionDoesNotNotify(t *testing.T) {
	admin := testutil.MustSeededDB(t)
	ctx := tenant.WithTenant(t.Context(), treeTenant)
	s := store.New(admin, testutil.MustRegistry(t, admin), store.WithSubscriptionPublisher(discardPublisher{}, "matching", false))
	created, err := s.Create(ctx, "Subscription", observationSubscription("final"))
	if err != nil {
		t.Fatal(err)
	}
	id := created["id"].(string)
	_, err = admin.Exec(ctx, `
		CREATE FUNCTION reject_tree_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'reject tree commit'; END;
		$$;
		CREATE CONSTRAINT TRIGGER reject_tree_commit AFTER UPDATE ON subscription_trees
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_tree_commit();
	`)
	if err != nil {
		t.Fatal(err)
	}

	listener, err := pgx.ConnectConfig(ctx, admin.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close(context.Background())
	if _, err := listener.Exec(ctx, `LISTEN subscription_trees`); err != nil {
		t.Fatal(err)
	}
	_, err = s.Update(ctx, "Subscription", id, observationSubscription("preliminary"), -1)
	if err == nil || !strings.Contains(err.Error(), "reject tree commit") {
		t.Fatalf("update should fail at commit: %v", err)
	}
	const barrier = "tenant-b/Observation/1"
	if _, err := admin.Exec(ctx, `SELECT pg_notify('subscription_trees', $1)`, barrier); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	notification, err := listener.WaitForNotification(waitCtx)
	if err != nil || notification.Payload != barrier {
		t.Fatalf("expected only the barrier notification, got %v, err=%v", notification, err)
	}
	if !hasObservation(ctx, New(admin), id, "final", 1) {
		t.Fatal("rolled-back update changed the stored tree")
	}
}

func TestListenerPingsDuringIdle(t *testing.T) {
	pool := testutil.MustDB(t)
	c := New(pool)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, `LISTEN subscription_trees`); err != nil {
		t.Fatal(err)
	}
	pid := conn.PgConn().PID()
	done := make(chan error, 1)
	go func() { done <- c.wait(ctx, conn, 20*time.Millisecond) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("listener exit: %v", err)
		}
	}()

	eventually(t, func() bool {
		var pinged bool
		err := pool.QueryRow(ctx, `SELECT query = '-- ping' FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&pinged)
		return err == nil && pinged
	})
	if _, err := pool.Exec(ctx, `SELECT pg_notify('subscription_trees', 'tenant-a/Observation/1')`); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.state.generation == 1
	})
}

type discardPublisher struct{}

func (discardPublisher) Publish(context.Context, string, string, []byte, map[string]string) error {
	return nil
}

func hasTree(ctx context.Context, c *Cache, tenantID string) (bool, error) {
	_, _, ok, err := c.Get(ctx, tenantID, "Observation")
	return ok, err
}
