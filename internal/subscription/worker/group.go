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
// and records the first fatal error of each so readiness can report it.
type loopGroup struct {
	wg     sync.WaitGroup
	mu     sync.Mutex
	failed map[string]error
	log    *slog.Logger
}

func newLoopGroup(log *slog.Logger) *loopGroup {
	return &loopGroup{failed: make(map[string]error), log: log}
}

func (g *loopGroup) start(ctx context.Context, name string, run func(context.Context) error) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		err := run(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			g.mu.Lock()
			g.failed[name] = err
			g.mu.Unlock()
			g.log.Error("subscription worker loop failed", "loop", name, "err", err)
		}
	}()
}

func (g *loopGroup) healthy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.failed) == 0
}

func (g *loopGroup) wait(ctx context.Context) error {
	return waitGroup(ctx, &g.wg)
}

func waitGroup(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
