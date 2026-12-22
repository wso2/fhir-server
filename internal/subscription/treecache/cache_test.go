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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"

	"github.com/wso2/fhir-server/internal/subscription"
)

func TestInvalidation(t *testing.T) {
	k := key{"tenant", "Observation"}
	for _, tt := range []struct {
		name, payload string
		version       int64
		remains       bool
	}{
		{"old version", "tenant/Observation/9", 10, true},
		{"new version", "tenant/Observation/11", 10, false},
		{"same version", "tenant/Observation/10", 10, false},
		{"migrated version", "tenant/Observation/0", 0, false},
		{"delete", "tenant/Observation/-1", 10, false},
		{"missing parts", "invalid", 10, true},
		{"invalid tenant", "tenant /Observation/11", 10, true},
		{"invalid resource type", "tenant/observation/11", 10, true},
		{"invalid version", "tenant/Observation/-2", 10, true},
		{"extra part", "tenant/Observation/11/extra", 10, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := New(nil)
			c.entries.Add(k, entry{subscription.New("Observation"), tt.version})
			c.invalidate(tt.payload)
			got := c.entries.Contains(k)
			if got != tt.remains {
				t.Fatalf("entry remains = %v, want %v", got, tt.remains)
			}
		})
	}
}

func TestGetValidation(t *testing.T) {
	c := New(nil)
	for _, tt := range []struct {
		tenant, resourceType string
	}{
		{"", "Observation"},
		{"bad/tenant", "Observation"},
		{"tenant", ""},
		{"tenant", "Observation/Patient"},
		{"tenant", "observation"},
		{"tenant", "Observation_"},
		{"tenant", "Observation "},
		{"tenant", "ÉpisodeOfCare"},
		{"tenant", "A" + strings.Repeat("a", 100)},
	} {
		tree, version, ok, err := c.Get(t.Context(), tt.tenant, tt.resourceType)
		if tree != nil || version != 0 || ok || err == nil {
			t.Errorf("Get(%q, %q) = (%v, %d, %v, %v), want validation error", tt.tenant, tt.resourceType, tree, version, ok, err)
		}
	}
}

func TestLoadDoesNotOverwriteInvalidation(t *testing.T) {
	for _, tt := range []struct {
		name      string
		listening bool
		change    func(*Cache)
	}{
		{"notification", true, func(c *Cache) { c.invalidate("tenant/Observation/2") }},
		{"listener reset", true, func(c *Cache) { c.reset(false); c.reset(true) }},
		{"load while disconnected", false, func(c *Cache) { c.reset(true) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started := make(chan struct{})
			resume := make(chan struct{}, 1)
			var loads atomic.Int64
			c := New(nil)
			c.reset(tt.listening)
			c.load = func(ctx context.Context, k key) (entry, error) {
				tree := subscription.New(k.resourceType)
				if k.resourceType == "Patient" {
					return entry{tree, 1}, nil
				}
				version := loads.Add(1)
				if version == 1 {
					close(started)
					select {
					case <-resume:
					case <-ctx.Done():
						return entry{}, ctx.Err()
					}
				}
				return entry{tree, version}, nil
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _, _, _ = c.Get(ctx, "tenant", "Observation")
			}()
			defer func() { close(resume); <-done }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			if _, _, ok, err := c.Get(ctx, "tenant", "Patient"); err != nil || !ok {
				t.Fatalf("unrelated miss blocked: exists=%v, err=%v", ok, err)
			}
			tt.change(c)
			requireVersion(t, ctx, c, 2)
			resume <- struct{}{}
			<-done
			requireVersion(t, ctx, c, 2)
			if n := loads.Load(); n != 2 {
				t.Fatalf("loads = %d, want 2", n)
			}
		})
	}
}

func requireVersion(t *testing.T, ctx context.Context, c *Cache, want int64) {
	t.Helper()
	_, got, ok, err := c.Get(ctx, "tenant", "Observation")
	if !ok || err != nil || got != want {
		t.Fatalf("tree version = %d, exists=%v, err=%v, want version %d", got, ok, err, want)
	}
}

func TestConcurrentMissesShareTree(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c := New(nil)
	c.reset(true)
	var loads atomic.Int64
	started := make(chan struct{})
	release := make(chan struct{})
	c.load = func(ctx context.Context, k key) (entry, error) {
		n := loads.Add(1)
		if n == 1 {
			close(started)
		}
		select {
		case <-release:
			return entry{subscription.New(k.resourceType), n}, nil
		case <-ctx.Done():
			return entry{}, ctx.Err()
		}
	}

	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			_, version, ok, err := c.Get(ctx, "tenant", "Observation")
			if version != 1 || !ok || err != nil {
				t.Errorf("tree version = %d, exists=%v, err=%v, want version 1", version, ok, err)
			}
		})
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Error(ctx.Err())
	}
	close(release)
	wg.Wait()
	if n := loads.Load(); n != 1 {
		t.Fatalf("loads = %d, want 1", n)
	}
}

func TestMissingTreeIsNotCached(t *testing.T) {
	c := New(nil)
	c.reset(true)
	c.load = func(context.Context, key) (entry, error) { return entry{}, nil }
	if _, _, ok, err := c.Get(t.Context(), "tenant", "Observation"); ok || err != nil {
		t.Fatalf("missing tree: exists=%v, err=%v", ok, err)
	}
	c.load = func(context.Context, key) (entry, error) {
		return entry{subscription.New("Observation"), 1}, nil
	}
	requireVersion(t, t.Context(), c, 1)
}

func TestCacheExpiryAndLRU(t *testing.T) {
	c := New(nil)
	e := entry{subscription.New("Observation"), 1}
	c.entries = expirable.NewLRU[key, entry](maxEntries, nil, time.Millisecond)
	expired := key{"expired", "Observation"}
	c.entries.Add(expired, e)
	time.Sleep(10 * time.Millisecond)
	if got, _ := c.snapshot(expired); got.tree != nil {
		t.Fatalf("expired tree was returned")
	}

	c = New(nil)
	for i := range maxEntries {
		c.entries.Add(key{strconv.Itoa(i), "Observation"}, e)
	}
	first := key{"0", "Observation"}
	c.snapshot(first)
	c.entries.Add(key{"new", "Observation"}, e)
	if c.entries.Len() != maxEntries || !c.entries.Contains(first) || c.entries.Contains(key{"1", "Observation"}) {
		t.Fatal("cache did not evict the least recently used tree at capacity")
	}
}

func TestListeningState(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	c := New(nil)
	c.now = func() time.Time { return now }

	if listening, d := c.Listening(); listening || d != 0 {
		t.Fatalf("before Run: Listening() = (%v, %v), want (false, 0)", listening, d)
	}

	c.reset(false)
	now = now.Add(12 * time.Second)
	if listening, d := c.Listening(); listening || d != 12*time.Second {
		t.Fatalf("after disconnect: Listening() = (%v, %v), want (false, 12s)", listening, d)
	}

	c.reset(true)
	if listening, d := c.Listening(); !listening || d != 0 {
		t.Fatalf("after connect: Listening() = (%v, %v), want (true, 0)", listening, d)
	}

	now = now.Add(stableListenDuration)
	c.reset(false)
	now = now.Add(35 * time.Second)
	if listening, d := c.Listening(); listening || d != 35*time.Second {
		t.Fatalf("after second disconnect: Listening() = (%v, %v), want (false, 35s)", listening, d)
	}
}

func TestListeningFlappingPreservesDisconnectStart(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	c := New(nil)
	c.now = func() time.Time { return now }

	c.reset(false)
	now = now.Add(10 * time.Second)
	c.reset(true)
	now = now.Add(5 * time.Second)
	c.reset(false)
	now = now.Add(5 * time.Second)
	c.reset(true)
	now = now.Add(5 * time.Second)
	c.reset(false)
	now = now.Add(10 * time.Second)

	if listening, d := c.Listening(); listening || d != 35*time.Second {
		t.Fatalf("flapping listener Listening() = (%v, %v), want (false, 35s)", listening, d)
	}
}

func TestListeningStickyUntilStableAfterGrace(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	c := New(nil)
	c.now = func() time.Time { return now }

	c.reset(false)
	now = now.Add(35 * time.Second)
	if listening, d := c.Listening(); listening || d != 35*time.Second {
		t.Fatalf("past grace: Listening() = (%v, %v), want (false, 35s)", listening, d)
	}

	c.reset(true)
	now = now.Add(5 * time.Second)
	if listening, d := c.Listening(); listening || d != 40*time.Second {
		t.Fatalf("brief reconnect after grace: Listening() = (%v, %v), want (false, 40s)", listening, d)
	}

	now = now.Add(stableListenDuration - 5*time.Second)
	if listening, d := c.Listening(); !listening || d != 0 {
		t.Fatalf("after stable duration: Listening() = (%v, %v), want (true, 0)", listening, d)
	}
}
