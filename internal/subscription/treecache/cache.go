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
	"container/list"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
)

const (
	maxEntries           = 10000
	maxAge               = 5 * time.Minute
	stableListenDuration = maxBackoff
)

var (
	resourceTypePattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,99}$`)
	errLoadCanceled     = errors.New("subscription tree load canceled")
)

type key struct{ tenant, resourceType string }

func (k key) valid() bool {
	return tenant.Valid(k.tenant) && resourceTypePattern.MatchString(k.resourceType)
}

type entry struct {
	tree    *subscription.Tree
	version int64
}

type cachedEntry struct {
	key       key
	entry     entry
	expiresAt time.Time
}

type cacheState struct {
	generation uint64
	listening  bool
}

type Cache struct {
	pool  *pgxpool.Pool
	load  func(context.Context, key) (entry, error)
	now   func() time.Time
	loads singleflight.Group

	mu             sync.Mutex
	state          cacheState
	connectedAt    time.Time
	disconnectedAt time.Time
	entries        map[key]*list.Element
	lru            list.List
	running        bool
}

func New(pool *pgxpool.Pool) *Cache {
	c := &Cache{pool: pool, now: time.Now, entries: make(map[key]*list.Element)}
	c.load = c.loadTree
	return c
}

// Listening reports whether the NOTIFY listener has a healthy connection, and
// when false, how long it has been disconnected since Run started or the last
// stable connection.
func (c *Cache) Listening() (bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.state.listening {
		// Stay unhealthy after brief reconnects once grace was exceeded until stableListenDuration elapses.
		if !c.disconnectedAt.IsZero() && !c.connectedAt.IsZero() &&
			c.connectedAt.Sub(c.disconnectedAt) > stableListenDuration &&
			now.Sub(c.connectedAt) < stableListenDuration {
			return false, max(0, now.Sub(c.disconnectedAt))
		}
		return true, 0
	}
	if c.disconnectedAt.IsZero() {
		return false, 0
	}
	return false, max(0, now.Sub(c.disconnectedAt))
}

// Get returns a shared, read-only subscription tree when one exists.
func (c *Cache) Get(ctx context.Context, tenantID, resourceType string) (*subscription.Tree, int64, bool, error) {
	k := key{tenantID, resourceType}
	if !k.valid() {
		return nil, 0, false, fmt.Errorf("invalid tenant or resource type")
	}
	e, err := c.get(ctx, k)
	return e.tree, e.version, e.tree != nil, err
}

func (c *Cache) HasTree(ctx context.Context, tenantID, resourceType string) (bool, error) {
	_, _, ok, err := c.Get(ctx, tenantID, resourceType)
	return ok, err
}

func (c *Cache) get(ctx context.Context, k key) (entry, error) {
	for ctx.Err() == nil {
		e, state := c.snapshot(k)
		if e.tree != nil {
			return e, nil
		}

		// A read after an invalidation must not join a load from before it.
		flightKey := k.tenant + "/" + k.resourceType + "/" + strconv.FormatUint(state.generation, 10)
		select {
		case <-ctx.Done():
			return entry{}, ctx.Err()
		case result := <-c.loads.DoChan(flightKey, func() (any, error) {
			return c.loadMiss(ctx, k, state)
		}):
			if errors.Is(result.Err, errLoadCanceled) {
				continue
			}
			if result.Err != nil {
				return entry{}, result.Err
			}
			return result.Val.(entry), nil
		}
	}
	return entry{}, ctx.Err()
}

func (c *Cache) snapshot(k key) (entry, cacheState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.entries[k]
	if el == nil {
		return entry{}, c.state
	}
	cached := el.Value.(cachedEntry)
	if !time.Now().Before(cached.expiresAt) {
		c.remove(el)
		return entry{}, c.state
	}
	c.lru.MoveToFront(el)
	return cached.entry, c.state
}

func (c *Cache) loadMiss(ctx context.Context, k key, state cacheState) (entry, error) {
	if e, _ := c.snapshot(k); e.tree != nil {
		return e, nil
	}
	e, err := c.load(ctx, k)
	if err != nil && ctx.Err() != nil {
		return entry{}, fmt.Errorf("%w: %w", errLoadCanceled, err)
	}
	if err != nil || e.tree == nil || !state.listening {
		return e, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if state == c.state {
		c.put(k, e, time.Now().Add(maxAge))
	}
	return e, nil
}

func (c *Cache) put(k key, e entry, expiresAt time.Time) {
	if el := c.entries[k]; el != nil {
		c.remove(el)
	}
	c.entries[k] = c.lru.PushFront(cachedEntry{k, e, expiresAt})
	if len(c.entries) > maxEntries {
		c.remove(c.lru.Back())
	}
}

func (c *Cache) remove(el *list.Element) {
	delete(c.entries, el.Value.(cachedEntry).key)
	c.lru.Remove(el)
}

func (c *Cache) reset(listening bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	c.lru.Init()
	now := c.now()
	c.state = cacheState{generation: c.state.generation + 1, listening: listening}
	if listening {
		c.connectedAt = now
		return
	}
	// Preserve disconnectedAt across short-lived connections so a flapping listener trips the grace.
	if c.disconnectedAt.IsZero() || (!c.connectedAt.IsZero() && now.Sub(c.connectedAt) >= stableListenDuration) {
		c.disconnectedAt = now
	}
	c.connectedAt = time.Time{}
}
