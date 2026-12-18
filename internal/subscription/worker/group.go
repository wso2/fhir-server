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

package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
)

// loopGroup runs the long-lived subscription loops (cache listener, consumers)
// and tracks whether every loop is currently healthy.
type loopGroup struct {
	mu       sync.Mutex
	active   int
	done     chan struct{}
	degraded map[string]bool
	log      *slog.Logger
}

func newLoopGroup(log *slog.Logger) *loopGroup {
	return &loopGroup{
		degraded: make(map[string]bool),
		log:      log,
	}
}

func (g *loopGroup) start(ctx context.Context, name string, run func(context.Context) error) {
	g.mu.Lock()
	if g.active == 0 {
		g.done = make(chan struct{})
	}
	g.active++
	done := g.done
	g.mu.Unlock()

	go func() {
		defer func() {
			g.mu.Lock()
			g.active--
			if g.active == 0 {
				close(done)
			}
			g.mu.Unlock()
		}()
		err := run(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			g.setHealthy(name, false)
			g.log.Error("subscription worker loop failed", "loop", name, "err", err)
		}
	}()
}

func (g *loopGroup) setHealthy(name string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ok {
		delete(g.degraded, name)
	} else {
		g.degraded[name] = true
	}
}

func (g *loopGroup) healthy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.degraded) == 0
}

func (g *loopGroup) isHealthy(name string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.degraded[name]
}

func (g *loopGroup) wait(ctx context.Context) error {
	g.mu.Lock()
	if g.active == 0 {
		g.mu.Unlock()
		return nil
	}
	done := g.done
	g.mu.Unlock()

	select {
	case <-done:
		return nil
	default:
	}

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		select {
		case <-done:
			return nil
		default:
			return ctx.Err()
		}
	}
}
