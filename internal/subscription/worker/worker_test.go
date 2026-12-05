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
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/tenant"
)

type fakeStoreReader struct {
	fn func(ctx context.Context, rt, id string) (map[string]any, error)
}

func (f fakeStoreReader) Read(ctx context.Context, rt, id string) (map[string]any, error) {
	return f.fn(ctx, rt, id)
}

func TestStoreLookup(t *testing.T) {
	t.Run("active subscription", func(t *testing.T) {
		var gotTenant, gotRT, gotID string
		lookup := NewStoreLookup(fakeStoreReader{fn: func(ctx context.Context, rt, id string) (map[string]any, error) {
			gotTenant = tenant.From(ctx)
			gotRT = rt
			gotID = id
			return map[string]any{"resourceType": "Subscription", "id": id, "status": "active"}, nil
		}})
		sub, found, err := lookup.Get(context.Background(), "acme", "sub-1")
		if err != nil || !found || sub["id"] != "sub-1" {
			t.Fatalf("got sub=%v found=%v err=%v", sub, found, err)
		}
		if gotTenant != "acme" || gotRT != "Subscription" || gotID != "sub-1" {
			t.Fatalf("unexpected lookup args: tenant=%q rt=%q id=%q", gotTenant, gotRT, gotID)
		}
	})

	t.Run("missing or deleted maps to not found", func(t *testing.T) {
		for _, storeErr := range []error{
			store.NotFoundError{ResourceType: "Subscription", ResourceID: "sub-1"},
			store.GoneError{ResourceType: "Subscription", ResourceID: "sub-1"},
		} {
			lookup := NewStoreLookup(fakeStoreReader{fn: func(context.Context, string, string) (map[string]any, error) {
				return nil, storeErr
			}})
			sub, found, err := lookup.Get(context.Background(), "acme", "sub-1")
			if err != nil || found || sub != nil {
				t.Fatalf("for %T: got sub=%v found=%v err=%v, want nil/false/nil", storeErr, sub, found, err)
			}
		}
	})

	t.Run("transient error propagates", func(t *testing.T) {
		boom := errors.New("connection reset")
		lookup := NewStoreLookup(fakeStoreReader{fn: func(context.Context, string, string) (map[string]any, error) {
			return nil, boom
		}})
		_, found, err := lookup.Get(context.Background(), "acme", "sub-1")
		if !errors.Is(err, boom) || found {
			t.Fatalf("got found=%v err=%v, want false/boom", found, err)
		}
	})
}

func TestLoopGroupHealthAndWait(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := newLoopGroup(log)
	ctx, cancel := context.WithCancel(context.Background())

	started := make(chan struct{})
	g.start(ctx, "canceled-ok", func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	<-started
	if !g.healthy() {
		t.Fatal("expected healthy while loop is running")
	}

	cancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := g.wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !g.healthy() {
		t.Fatal("context.Canceled must not mark loopGroup unhealthy")
	}

	g2 := newLoopGroup(log)
	g2.start(context.Background(), "consumer", func(context.Context) error {
		return errors.New("broker disconnected")
	})
	if err := g2.wait(waitCtx); err != nil {
		t.Fatalf("wait failed loop: %v", err)
	}
	if g2.healthy() {
		t.Fatal("non-canceled loop error must mark loopGroup unhealthy")
	}
}

func TestLimiterCapAndDrain(t *testing.T) {
	lim := newLimiter(2)
	var active, peak atomic.Int32
	release := make(chan struct{})
	entered := make(chan struct{}, 4)

	h := lim.wrap(func(ctx context.Context, _ broker.Message) error {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		active.Add(-1)
		return nil
	})

	errs := make(chan error, 4)
	for i := range 4 {
		go func(i int) {
			errs <- h(context.Background(), broker.Message{Partition: int32(i)})
		}(i)
	}

	for range 2 {
		<-entered
	}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	if err := lim.wait(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected wait timeout while handlers blocked, got %v", err)
	}

	close(release)
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatalf("handler err: %v", err)
		}
	}
	if peak.Load() > 2 {
		t.Fatalf("peak concurrency = %d, want <= 2", peak.Load())
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := lim.wait(waitCtx); err != nil {
		t.Fatalf("wait after drain: %v", err)
	}
}

func TestStartValidation(t *testing.T) {
	if _, err := Start(context.Background(), Options{}); err == nil {
		t.Fatal("expected error for missing worker dependencies")
	}
}
