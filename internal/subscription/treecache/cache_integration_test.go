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
	"sync"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/testutil"
)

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

func TestLifecycleAndReconnect(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := New(pool)
	go func() { _ = c.Run(ctx) }()
	eventually(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.listening })
	tenantCtx := tenant.WithTenant(ctx, "tenant-a")
	if ok, err := c.HasTree(ctx, "tenant-a", "Observation"); err != nil || ok {
		t.Fatalf("initial tree: %v %v", ok, err)
	}
	body := func(criteria string) map[string]any {
		return map[string]any{"resourceType": "Subscription", "status": "active", "reason": "test", "criteria": criteria, "channel": map[string]any{"type": "rest-hook", "endpoint": "https://example.org/hook"}}
	}
	created, err := s.Create(tenantCtx, "Subscription", body("Observation?status=final"))
	if err != nil {
		t.Fatal(err)
	}
	id := created["id"].(string)
	var version int64
	eventually(t, func() bool {
		_, v, ok, err := c.Get(ctx, "tenant-a", "Observation")
		version = v
		return err == nil && ok
	})
	if ok, err := c.HasTree(ctx, "tenant-b", "Observation"); err != nil || ok {
		t.Fatalf("other tenant tree: %v %v", ok, err)
	}
	if _, err := s.Update(tenantCtx, "Subscription", id, body("Observation?status=preliminary"), -1); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		_, v, ok, err := c.Get(ctx, "tenant-a", "Observation")
		return err == nil && ok && v > version
	})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, _, _, err := c.Get(ctx, "tenant-a", "Observation"); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND query = 'LISTEN subscription_trees'`); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return !c.listening && len(c.entries) == 0 })
	eventually(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.listening })
	if _, _, ok, err := c.Get(ctx, "tenant-a", "Observation"); err != nil || !ok {
		t.Fatalf("after reconnect: %v %v", ok, err)
	}
	if err := s.Delete(tenantCtx, "Subscription", id); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { ok, err := c.HasTree(ctx, "tenant-a", "Observation"); return err == nil && !ok })
}
