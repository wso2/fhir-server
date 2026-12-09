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
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
	keepAlive  = 30 * time.Second
	pingLimit  = 5 * time.Second
)

func (c *Cache) invalidate(payload string) {
	tenantID, rest, _ := strings.Cut(payload, "/")
	resourceType, rawVersion, _ := strings.Cut(rest, "/")
	k := key{tenantID, resourceType}
	version, err := strconv.ParseInt(rawVersion, 10, 64)
	if !k.valid() || err != nil || version < -1 {
		slog.Warn("malformed subscription tree notification", "payload", payload)
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.generation++
	if el := c.entries[k]; el != nil {
		if version == -1 || version >= el.Value.(cachedEntry).entry.version {
			c.remove(el)
		}
	}
}

func (c *Cache) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return errors.New("subscription tree listener is already running")
	}
	c.running = true
	if !c.state.listening && c.disconnectedAt.IsZero() {
		c.disconnectedAt = c.now()
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		c.mu.Unlock()
	}()

	backoff := minBackoff
	for ctx.Err() == nil {
		uptime, err := c.listen(ctx)
		if ctx.Err() != nil {
			break
		}
		if uptime >= maxBackoff {
			backoff = minBackoff
		}
		slog.Warn("subscription tree listener disconnected", "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return ctx.Err()
}

func (c *Cache) listen(ctx context.Context) (time.Duration, error) {
	conn, err := pgx.ConnectConfig(ctx, c.pool.Config().ConnConfig)
	if err != nil {
		return 0, fmt.Errorf("connect subscription tree listener: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	if _, err := conn.Exec(ctx, `LISTEN subscription_trees`); err != nil {
		return 0, fmt.Errorf("listen on subscription_trees: %w", err)
	}
	c.reset(true)
	start := time.Now()
	err = c.wait(ctx, conn, keepAlive)
	c.reset(false)
	return time.Since(start), err
}

func (c *Cache) wait(ctx context.Context, conn *pgx.Conn, interval time.Duration) error {
	for {
		waitCtx, cancel := context.WithTimeout(ctx, interval)
		notification, err := conn.WaitForNotification(waitCtx)
		cancel()
		if err == nil {
			c.invalidate(notification.Payload)
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("wait for subscription tree notification: %w", err)
		}
		pingCtx, cancel := context.WithTimeout(ctx, pingLimit)
		err = conn.Ping(pingCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("ping subscription tree listener: %w", err)
		}
	}
}
