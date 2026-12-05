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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/config"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/subscription/delivery"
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

	t.Run("empty or invalid tenant rejected without store read", func(t *testing.T) {
		for _, badTenant := range []string{"", "bad/tenant", "has space"} {
			var logs bytes.Buffer
			called := false
			lookup := newStoreLookup(fakeStoreReader{fn: func(context.Context, string, string) (map[string]any, error) {
				called = true
				return map[string]any{"resourceType": "Subscription", "status": "active"}, nil
			}}, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			sub, found, err := lookup.Get(context.Background(), badTenant, "sub-1")
			if err != nil || found || sub != nil {
				t.Fatalf("tenant %q: got sub=%v found=%v err=%v, want nil/false/nil", badTenant, sub, found, err)
			}
			if called {
				t.Fatalf("tenant %q: store.Read must not be called", badTenant)
			}
			if !strings.Contains(logs.String(), "level=WARN") {
				t.Fatalf("tenant %q: expected WARN log, got %q", badTenant, logs.String())
			}
		}
	})
}

func TestDeliveryWithStoreLookupRejectsMissingTenant(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	var readCalls atomic.Int32
	lookup := newStoreLookup(fakeStoreReader{fn: func(ctx context.Context, _, id string) (map[string]any, error) {
		readCalls.Add(1)
		if tenant.From(ctx) == tenant.Default {
			return map[string]any{
				"resourceType": "Subscription",
				"id":           id,
				"status":       "active",
				"channel":      map[string]any{"type": "rest-hook", "endpoint": srv.URL},
			}, nil
		}
		return nil, store.NotFoundError{ResourceType: "Subscription", ResourceID: id}
	}}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	del, err := delivery.New(delivery.Options{
		Timeout:              time.Second,
		AllowPrivateNetworks: true,
		AuditPath:            filepath.Join(t.TempDir(), "audit.log"),
	}, lookup, srv.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("delivery.New: %v", err)
	}
	defer del.Close()

	raw, err := json.Marshal(subscription.DeliveryJob{
		Tenant:         "",
		SubscriptionID: "sub-1",
		ResourceType:   "Observation",
		ID:             "obs-1",
		Op:             subscription.OpCreate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := del.Handle(context.Background(), broker.Message{Value: raw}); err != nil {
		t.Fatalf("Handle must ack discarded job, got %v", err)
	}
	if readCalls.Load() != 0 {
		t.Fatalf("store.Read called %d times, want 0", readCalls.Load())
	}
	if hits.Load() != 0 {
		t.Fatalf("webhook hit %d times, want 0", hits.Load())
	}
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

func TestLimiterCap(t *testing.T) {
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
	select {
	case <-entered:
		t.Fatal("limiter allowed more than 2 concurrent handlers")
	case <-time.After(30 * time.Millisecond):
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
}

func TestLoopGroupWaitTimeoutDoesNotLeakGoroutines(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := newLoopGroup(log)
	release := make(chan struct{})
	g.start(context.Background(), "blocked", func(context.Context) error {
		<-release
		return nil
	})

	shortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := g.wait(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first wait = %v, want DeadlineExceeded", err)
	}
	baseGoroutines := runtime.NumGoroutine()
	for range 20 {
		ctx, c := context.WithTimeout(context.Background(), time.Millisecond)
		_ = g.wait(ctx)
		c()
	}
	runtime.Gosched()
	if delta := runtime.NumGoroutine() - baseGoroutines; delta > 2 {
		t.Fatalf("wait timeouts leaked goroutines: delta=%d", delta)
	}

	close(release)
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := g.wait(waitCtx); err != nil {
		t.Fatalf("final wait: %v", err)
	}
}

func TestRuntimeShutdownOrderAndTimeout(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	del, err := delivery.New(delivery.Options{
		Timeout:              time.Second,
		AllowPrivateNetworks: true,
		AuditPath:            auditPath,
	}, fakeStoreLookup{}, nil, log)
	if err != nil {
		t.Fatalf("delivery.New: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	rt := &Runtime{
		cancel:    cancel,
		loops:     newLoopGroup(log),
		deliverer: del,
	}

	inHandler := make(chan struct{})
	releaseHandler := make(chan struct{})
	var handlerErr error
	rt.loops.start(runCtx, "delivery", func(ctx context.Context) error {
		<-ctx.Done()
		close(inHandler)
		<-releaseHandler
		// Write an audit record via Handle after Shutdown timed out; if deliverer
		// had been closed early on timeout, this would fail on a closed file.
		handlerErr = del.Handle(context.Background(), broker.Message{Value: []byte("{")})
		return ctx.Err()
	})

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown on blocked handler = %v, want DeadlineExceeded", err)
	}

	<-inHandler
	close(releaseHandler)
	drainCtx, drainCancel := context.WithTimeout(context.Background(), time.Second)
	defer drainCancel()
	if err := rt.Shutdown(drainCtx); err != nil {
		t.Fatalf("second Shutdown = %v, want nil", err)
	}
	if handlerErr != nil {
		t.Fatalf("in-flight handler failed after Shutdown timeout (deliverer closed early): %v", handlerErr)
	}
}

type fakeStoreLookup struct{}

func (fakeStoreLookup) Get(context.Context, string, string) (map[string]any, bool, error) {
	return nil, false, nil
}

func TestConsumeLoopRetriesAndTracksHealth(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	loops := newLoopGroup(log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attempts atomic.Int32
	enterCall2 := make(chan struct{})
	unblockCall2 := make(chan struct{})
	enterCall3 := make(chan struct{})

	loops.start(ctx, "delivery", func(ctx context.Context) error {
		return consumeLoop(ctx, loops, log, "delivery", 5*time.Millisecond, 20*time.Millisecond, 10*time.Millisecond, func(ctx context.Context) error {
			switch attempts.Add(1) {
			case 1:
				return errors.New("plugin unavailable")
			case 2:
				close(enterCall2)
				<-unblockCall2
				return errors.New("stream reset")
			default:
				close(enterCall3)
				<-ctx.Done()
				return ctx.Err()
			}
		})
	})

	<-enterCall2
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !loops.healthy() {
		time.Sleep(time.Millisecond)
	}
	if !loops.healthy() {
		t.Fatal("expected healthy after attempt 2 stays connected past healthyAfter")
	}

	close(unblockCall2)
	deadline = time.Now().Add(time.Second)
	sawUnhealthy := false
	for time.Now().Before(deadline) {
		if !loops.healthy() {
			sawUnhealthy = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !sawUnhealthy {
		t.Fatal("expected unhealthy during retry backoff after Consume error")
	}

	<-enterCall3
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !loops.healthy() {
		time.Sleep(time.Millisecond)
	}
	if !loops.healthy() {
		t.Fatal("expected healthy again once attempt 3 stays connected past healthyAfter")
	}

	cancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := loops.wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func TestRuntimeHealthyListenerGrace(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var listening atomic.Bool
	var disconnectedNanos atomic.Int64
	rt := &Runtime{
		loops: newLoopGroup(log),
		listenerState: func() (bool, time.Duration) {
			return listening.Load(), time.Duration(disconnectedNanos.Load())
		},
		listenerGrace: 30 * time.Second,
	}

	if !rt.Healthy() {
		t.Fatal("expected healthy before listener grace elapses")
	}
	disconnectedNanos.Store(int64(29 * time.Second))
	if !rt.Healthy() {
		t.Fatal("expected healthy at 29s disconnect (within 30s grace)")
	}
	disconnectedNanos.Store(int64(31 * time.Second))
	if rt.Healthy() {
		t.Fatal("expected unhealthy after 31s disconnect (> 30s grace)")
	}
	listening.Store(true)
	disconnectedNanos.Store(0)
	if !rt.Healthy() {
		t.Fatal("expected healthy again after listener reconnects")
	}
}

func TestStartValidation(t *testing.T) {
	if _, err := Start(context.Background(), Options{}); err == nil {
		t.Fatal("expected error for missing worker dependencies")
	}
}

func TestRuntimeShutdownSeparatesAdmissionAndHardCancel(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	newTestRuntime := func() (*Runtime, context.Context, context.Context) {
		del, err := delivery.New(delivery.Options{
			Timeout:              time.Second,
			AllowPrivateNetworks: true,
			AuditPath:            filepath.Join(t.TempDir(), "audit.log"),
		}, fakeStoreLookup{}, nil, log)
		if err != nil {
			t.Fatalf("delivery.New: %v", err)
		}
		t.Cleanup(func() { _ = del.Close() })
		runCtx, cancel := context.WithCancel(context.Background())
		hardCtx, hardCancel := context.WithCancel(context.Background())
		rt := &Runtime{
			cancel:     cancel,
			hardCancel: hardCancel,
			loops:      newLoopGroup(log),
			deliverer:  del,
		}
		return rt, runCtx, hardCtx
	}

	t.Run("drains within budget while admission stops", func(t *testing.T) {
		rt, runCtx, hardCtx := newTestRuntime()
		entered := make(chan struct{})
		admissionStopped := make(chan struct{})
		release := make(chan struct{})
		var hardErrDuringDrain atomic.Value

		rt.loops.start(runCtx, "delivery", func(ctx context.Context) error {
			return consumeLoop(ctx, rt.loops, log, "delivery", time.Millisecond, 5*time.Millisecond, time.Millisecond, func(ctx context.Context) error {
				close(entered)
				drainCtx := broker.WithDrainContext(ctx, hardCtx)
				<-drainCtx.Done()
				close(admissionStopped)
				<-release
				hardErrDuringDrain.Store(broker.HardCancelContext(drainCtx).Err() == nil)
				return drainCtx.Err()
			})
		})
		<-entered

		shutDone := make(chan error, 1)
		go func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			shutDone <- rt.Shutdown(shutCtx)
		}()

		<-admissionStopped
		close(release)
		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown = %v, want nil", err)
		}
		if ok, _ := hardErrDuringDrain.Load().(bool); !ok {
			t.Fatal("hardCtx was canceled before handler finished draining")
		}
	})

	t.Run("hard-cancels at deadline", func(t *testing.T) {
		rt, runCtx, hardCtx := newTestRuntime()
		entered := make(chan struct{})
		hardCanceled := make(chan struct{})
		unblock := make(chan struct{})
		defer close(unblock)

		rt.loops.start(runCtx, "delivery", func(ctx context.Context) error {
			return consumeLoop(ctx, rt.loops, log, "delivery", time.Millisecond, 5*time.Millisecond, time.Millisecond, func(ctx context.Context) error {
				close(entered)
				drainCtx := broker.WithDrainContext(ctx, hardCtx)
				<-drainCtx.Done()
				<-broker.HardCancelContext(drainCtx).Done()
				close(hardCanceled)
				<-unblock
				return drainCtx.Err()
			})
		})
		<-entered

		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if err := rt.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		select {
		case <-hardCanceled:
		case <-time.After(time.Second):
			t.Fatal("hardCancel did not fire at shutdown deadline")
		}
	})
}

func TestConsumeLoopDoesNotFlickerHealthyWhileFailing(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	loops := newLoopGroup(log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attempts atomic.Int32
	var sawHealthy atomic.Bool
	done := make(chan struct{})

	loops.setHealthy("delivery", false)
	loops.start(ctx, "delivery", func(ctx context.Context) error {
		return consumeLoop(ctx, loops, log, "delivery", 5*time.Millisecond, 10*time.Millisecond, 40*time.Millisecond, func(context.Context) error {
			if loops.healthy() {
				sawHealthy.Store(true)
			}
			if attempts.Add(1) >= 6 {
				cancel()
			}
			return errors.New("broker unreachable")
		})
	})

	stopPoll := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stopPoll:
				return
			default:
				if loops.healthy() {
					sawHealthy.Store(true)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}()

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	if err := loops.wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}
	close(stopPoll)
	<-done

	if sawHealthy.Load() {
		t.Fatal("consumeLoop flickered healthy while broker was unreachable")
	}
}

func TestLoopGroupWaitPrefersDoneOverCanceledCtx(t *testing.T) {
	done := make(chan struct{})
	close(done)
	g := &loopGroup{
		active:   1,
		done:     done,
		degraded: make(map[string]bool),
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	for range 100 {
		if err := g.wait(canceledCtx); err != nil {
			t.Fatalf("wait on finished loop returned %v, want nil", err)
		}
	}
}

func TestRuntimeShutdownTimeoutClosesDelivererOnceLoopsFinish(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	runCtx, cancel := context.WithCancel(context.Background())
	hardCtx, hardCancel := context.WithCancel(context.Background())
	var closed atomic.Bool

	rt := &Runtime{
		cancel:     cancel,
		hardCancel: hardCancel,
		loops:      newLoopGroup(log),
		closeFn: func() error {
			closed.Store(true)
			return nil
		},
	}

	release := make(chan struct{})
	rt.loops.start(runCtx, "delivery", func(context.Context) error {
		<-hardCtx.Done()
		<-release
		return hardCtx.Err()
	})

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
	}
	if closed.Load() {
		t.Fatal("deliverer closed before blocked loop exited")
	}

	close(release)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !closed.Load() {
		time.Sleep(time.Millisecond)
	}
	if !closed.Load() {
		t.Fatal("deliverer was never closed after timed-out Shutdown loops exited")
	}
}

type fakeHealthBroker struct {
	matchingHealthy atomic.Bool
	deliveryHealthy atomic.Bool
}

func (f *fakeHealthBroker) Publish(context.Context, string, string, []byte, map[string]string) error {
	return nil
}

func (f *fakeHealthBroker) Consume(ctx context.Context, _, _ string, _ broker.Handler) error {
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeHealthBroker) Close() error { return nil }

func (f *fakeHealthBroker) ConsumerHealthy(topic, group string) bool {
	switch topic + "/" + group {
	case "t.match/g.match":
		return f.matchingHealthy.Load()
	case "t.del/g.del":
		return f.deliveryHealthy.Load()
	default:
		return false
	}
}

func readWorkerHealthGauge(t *testing.T, component string) float64 {
	t.Helper()
	var m dto.Metric
	if err := workerHealthy.WithLabelValues(component).Write(&m); err != nil {
		t.Fatalf("read gauge %q: %v", component, err)
	}
	return m.GetGauge().GetValue()
}

func TestRuntimeHealthAndWorkerHealthyGauge(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fb := &fakeHealthBroker{}
	var listening atomic.Bool
	var disconnectedNanos atomic.Int64
	listening.Store(true)

	rt := &Runtime{
		loops: newLoopGroup(log),
		listenerState: func() (bool, time.Duration) {
			return listening.Load(), time.Duration(disconnectedNanos.Load())
		},
		listenerGrace:  30 * time.Second,
		matchingTopic:  "t.match",
		matchingGroup:  "g.match",
		deliveryTopic:  "t.del",
		deliveryGroup:  "g.del",
		healthReporter: fb,
	}

	st := rt.Health()
	if st.Healthy || st.Loops["matching"] || st.Loops["delivery"] || !st.Loops["cache"] || !st.Listener.Healthy {
		t.Fatalf("initial Health() = %+v, want matching=false delivery=false cache=true listener=true", st)
	}
	if readWorkerHealthGauge(t, "matching") != 0 || readWorkerHealthGauge(t, "delivery") != 0 || readWorkerHealthGauge(t, "listener") != 1 {
		t.Fatalf("unexpected initial gauges: matching=%g delivery=%g listener=%g",
			readWorkerHealthGauge(t, "matching"), readWorkerHealthGauge(t, "delivery"), readWorkerHealthGauge(t, "listener"))
	}

	fb.matchingHealthy.Store(true)
	fb.deliveryHealthy.Store(true)
	st = rt.Health()
	if !st.Healthy || !st.Loops["matching"] || !st.Loops["delivery"] {
		t.Fatalf("healthy Health() = %+v, want all true", st)
	}
	if readWorkerHealthGauge(t, "matching") != 1 || readWorkerHealthGauge(t, "delivery") != 1 || readWorkerHealthGauge(t, "listener") != 1 {
		t.Fatalf("unexpected healthy gauges: matching=%g delivery=%g listener=%g",
			readWorkerHealthGauge(t, "matching"), readWorkerHealthGauge(t, "delivery"), readWorkerHealthGauge(t, "listener"))
	}

	listening.Store(false)
	disconnectedNanos.Store(int64(35 * time.Second))
	st = rt.Health()
	if st.Healthy || st.Listener.Healthy || st.Listener.DisconnectedFor != 35*time.Second {
		t.Fatalf("degraded listener Health() = %+v, want listener unhealthy", st)
	}
	if readWorkerHealthGauge(t, "listener") != 0 {
		t.Fatalf("expected listener gauge 0, got %g", readWorkerHealthGauge(t, "listener"))
	}
}

func TestConsumeLoopHealthyTimerDoesNotFireAfterCancel(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	loops := newLoopGroup(log)
	ctx, cancel := context.WithCancel(context.Background())

	entered := make(chan struct{})
	release := make(chan struct{})
	loops.start(ctx, "delivery", func(ctx context.Context) error {
		return consumeLoop(ctx, loops, log, "delivery", time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	})

	<-entered
	cancel()
	time.Sleep(50 * time.Millisecond)
	if loops.isHealthy("delivery") {
		close(release)
		t.Fatal("healthyTimer marked loop healthy after ctx was canceled")
	}
	close(release)
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := loops.wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func TestRunConsumeLoopUsesHealthReporterInsteadOfUptime(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	loops := newLoopGroup(log)
	fb := &fakeHealthBroker{}
	rt := &Runtime{
		loops:          loops,
		matchingTopic:  "t.match",
		matchingGroup:  "g.match",
		deliveryTopic:  "t.del",
		deliveryGroup:  "g.del",
		healthReporter: fb,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	loops.start(ctx, "matching", func(ctx context.Context) error {
		return runConsumeLoop(ctx, loops, log, "matching", time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, true, func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
	})
	<-entered
	time.Sleep(30 * time.Millisecond)
	if rt.Healthy() {
		t.Fatal("expected unhealthy past healthyAfter while HealthReporter reports false")
	}

	fb.matchingHealthy.Store(true)
	fb.deliveryHealthy.Store(true)
	if !rt.Healthy() {
		t.Fatal("expected healthy once HealthReporter reports true")
	}

	cancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second)
	defer waitCancel()
	if err := loops.wait(waitCtx); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func TestRuntimeWaitClosedBounded(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	runCtx, cancel := context.WithCancel(context.Background())
	hardCtx, hardCancel := context.WithCancel(context.Background())
	release := make(chan struct{})

	rt := &Runtime{
		cancel:     cancel,
		hardCancel: hardCancel,
		loops:      newLoopGroup(log),
		closeFn: func() error {
			<-release
			return nil
		},
	}
	rt.loops.start(runCtx, "delivery", func(context.Context) error {
		<-hardCtx.Done()
		return hardCtx.Err()
	})

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer shortCancel()
	if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
	}

	wait1, cancel1 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel1()
	if err := rt.WaitClosed(wait1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitClosed while close blocked = %v, want DeadlineExceeded", err)
	}

	close(release)
	wait2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := rt.WaitClosed(wait2); err != nil {
		t.Fatalf("WaitClosed after release = %v, want nil", err)
	}
}

func TestDelivererOptionsPropagateProxy(t *testing.T) {
	cfg := config.SubscriptionsConfig{
		Delivery: config.SubscriptionDeliveryConfig{Proxy: "http://proxy.internal:3128"},
	}
	if got := delivererOptions(cfg).Proxy; got != cfg.Delivery.Proxy {
		t.Fatalf("delivery proxy = %q, want %q", got, cfg.Delivery.Proxy)
	}
}
