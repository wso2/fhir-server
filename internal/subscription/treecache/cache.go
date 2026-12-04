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
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
)

const maxBackoff = 30 * time.Second

type key struct{ tenant, resourceType string }
type entry struct {
	tree    *subscription.Tree
	version int64
	ok      bool
}

// Cache shares decoded trees between callers; returned trees must be treated as read-only.
type Cache struct {
	pool      *pgxpool.Pool
	mu        sync.Mutex
	entries   map[key]entry
	listening bool
}

func New(pool *pgxpool.Pool) *Cache {
	return &Cache{pool: pool, entries: make(map[key]entry)}
}

func (c *Cache) Get(ctx context.Context, tenantID, resourceType string) (*subscription.Tree, int64, bool, error) {
	if !tenant.Valid(tenantID) || resourceType == "" || strings.Contains(resourceType, "/") {
		return nil, 0, false, fmt.Errorf("invalid tenant or resource type")
	}
	k := key{tenantID, resourceType}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, found := c.entries[k]; found {
		return e.tree, e.version, e.ok, nil
	}
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return nil, 0, false, fmt.Errorf("begin tree load: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT set_config('app.current_tenant', $1, true)`, tenantID); err != nil {
		return nil, 0, false, fmt.Errorf("set tree tenant: %w", err)
	}
	var raw []byte
	var e entry
	err = tx.QueryRow(ctx, `SELECT tree, version FROM subscription_trees WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1`, resourceType).Scan(&raw, &e.version)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, false, fmt.Errorf("load subscription tree: %w", err)
	}
	if err == nil {
		e.tree, err = subscription.UnmarshalProto(resourceType, raw)
		if err != nil {
			return nil, 0, false, fmt.Errorf("load subscription tree: %w", err)
		}
		e.ok = true
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, 0, false, fmt.Errorf("commit tree load: %w", err)
	}
	if c.listening {
		c.entries[k] = e
	}
	return e.tree, e.version, e.ok, nil
}

func (c *Cache) HasTree(ctx context.Context, tenantID, resourceType string) (bool, error) {
	_, _, ok, err := c.Get(ctx, tenantID, resourceType)
	return ok, err
}

func (c *Cache) invalidate(payload string) {
	parts := strings.Split(payload, "/")
	if len(parts) != 3 {
		return
	}
	version, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return
	}
	k := key{parts[0], parts[1]}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, found := c.entries[k]
	if found && version >= 0 && e.ok && version < e.version {
		return
	}
	delete(c.entries, k)
}

func (c *Cache) reset(listening bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[key]entry)
	c.listening = listening
}

func (c *Cache) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		conn, err := pgx.ConnectConfig(ctx, c.pool.Config().ConnConfig)
		if err == nil {
			_, err = conn.Exec(ctx, `LISTEN subscription_trees`)
			if err == nil {
				c.reset(true)
				backoff = time.Second
				for {
					notification, waitErr := conn.WaitForNotification(ctx)
					if waitErr != nil {
						break
					}
					c.invalidate(notification.Payload)
				}
			}
			c.reset(false)
			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = conn.Close(closeCtx)
			cancel()
		} else {
			c.reset(false)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}
