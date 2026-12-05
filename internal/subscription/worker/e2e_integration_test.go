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

package worker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/broker/kafka"
	"github.com/wso2/fhir-server/internal/config"
	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription/worker"
	"github.com/wso2/fhir-server/internal/testutil"
)

type recordedDelivery struct {
	Method      string
	Path        string
	ContentType string
	CustomHook  string
	FHIREvent   string
	Body        []byte
}

type webhookRecorder struct {
	mu       sync.Mutex
	requests []recordedDelivery
	notify   chan struct{}
}

func newWebhookRecorder(t *testing.T) (*httptest.Server, *webhookRecorder) {
	t.Helper()
	rec := &webhookRecorder{notify: make(chan struct{}, 64)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec.mu.Lock()
		rec.requests = append(rec.requests, recordedDelivery{
			Method:      r.Method,
			Path:        r.URL.Path,
			ContentType: r.Header.Get("Content-Type"),
			CustomHook:  r.Header.Get("X-Custom-Hook"),
			FHIREvent:   r.Header.Get("X-FHIR-Event"),
			Body:        body,
		})
		rec.mu.Unlock()
		select {
		case rec.notify <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func (w *webhookRecorder) waitFor(t *testing.T, ctx context.Context, ready func([]recordedDelivery) bool) []recordedDelivery {
	t.Helper()
	for {
		w.mu.Lock()
		if ready(w.requests) {
			out := append([]recordedDelivery(nil), w.requests...)
			w.mu.Unlock()
			return out
		}
		w.mu.Unlock()

		select {
		case <-w.notify:
		case <-ctx.Done():
			w.mu.Lock()
			got := len(w.requests)
			w.mu.Unlock()
			t.Fatalf("timed out waiting for webhook deliveries (got %d)", got)
		}
	}
}

func hasFullPut(path string) func([]recordedDelivery) bool {
	return func(reqs []recordedDelivery) bool {
		for _, d := range reqs {
			if d.Method == http.MethodPut && d.Path == path {
				return true
			}
		}
		return false
	}
}

type e2eStack struct {
	httpSrv         *httptest.Server
	runtime         *worker.Runtime
	broker          *kafka.Broker
	shutdown        func() error
	shutdownTimeout func(time.Duration) error
}

func startE2EStack(
	t *testing.T,
	pool *pgxpool.Pool,
	reg *searchparam.Registry,
	kafkaAddrs []string,
	suffix string,
	deleteNotifications bool,
) *e2eStack {
	t.Helper()
	matchingTopic := "e2e.matching." + suffix
	deliveryTopic := "e2e.delivery." + suffix

	kb, err := kafka.New(config.KafkaConfig{Brokers: kafkaAddrs})
	if err != nil {
		t.Fatalf("create kafka broker: %v", err)
	}
	t.Cleanup(func() { _ = kb.Close() })

	s := store.New(pool, reg, store.WithSubscriptionPublisher(kb, matchingTopic, deleteNotifications))
	cfg := config.SubscriptionsConfig{
		Enabled:             true,
		DeleteNotifications: deleteNotifications,
		Broker: config.SubscriptionBrokerConfig{
			Type:  "kafka",
			Kafka: config.KafkaConfig{Brokers: kafkaAddrs},
		},
		Topics: config.SubscriptionNames{
			Matching: matchingTopic,
			Delivery: deliveryTopic,
		},
		ConsumerGroups: config.SubscriptionNames{
			Matching: "e2e-matching-" + suffix,
			Delivery: "e2e-delivery-" + suffix,
		},
		Workers: config.SubscriptionWorkers{
			Matching: 2,
			Delivery: 4,
		},
		Delivery: config.SubscriptionDeliveryConfig{
			Timeout:              5 * time.Second,
			AllowPrivateNetworks: true,
			Retry: config.SubscriptionRetryConfig{
				MaxRetries:   2,
				InitialDelay: 50 * time.Millisecond,
				Multiplier:   2,
				MaxDelay:     200 * time.Millisecond,
				Jitter:       0,
			},
		},
		Audit: config.SubscriptionAuditConfig{
			Path:       filepath.Join(t.TempDir(), "subscription-audit.log"),
			MaxSizeMB:  10,
			MaxBackups: 1,
		},
	}

	workerCtx, cancelWorkers := context.WithCancel(context.Background())
	rt, err := worker.Start(workerCtx, worker.Options{
		Config:   cfg,
		Broker:   kb,
		Store:    s,
		Pool:     pool,
		Registry: reg,
	})
	if err != nil {
		cancelWorkers()
		t.Fatalf("start subscription workers: %v", err)
	}
	var (
		shutStarted atomic.Bool
		shutOnce    sync.Once
		shutErr     error
	)
	shutdownTimeout := func(d time.Duration) error {
		shutStarted.Store(true)
		shutOnce.Do(func() {
			cancelWorkers()
			shutCtx, shutCancel := context.WithTimeout(context.Background(), d)
			defer shutCancel()
			shutErr = rt.Shutdown(shutCtx)
		})
		return shutErr
	}
	shutdown := func() error {
		return shutdownTimeout(10 * time.Second)
	}
	t.Cleanup(func() {
		if !shutStarted.Load() {
			if err := shutdown(); err != nil {
				t.Errorf("shutdown workers: %v", err)
			}
		}
	})

	var ready atomic.Int32
	ready.Store(1)
	httpSrv := httptest.NewServer(handler.NewRouter(s, pool, reg, "http://test-server/fhir/r4", &ready, handler.Options{
		SubscriptionHealth: func() handler.SubscriptionHealth {
			st := rt.Health()
			return handler.SubscriptionHealth{
				Healthy: st.Healthy,
				Loops:   st.Loops,
				Listener: handler.SubscriptionListenerHealth{
					Healthy:           st.Listener.Healthy,
					Listening:         st.Listener.Listening,
					DisconnectedForMs: st.Listener.DisconnectedFor.Milliseconds(),
				},
			}
		},
	}))
	t.Cleanup(httpSrv.Close)

	return &e2eStack{httpSrv: httpSrv, runtime: rt, broker: kb, shutdown: shutdown, shutdownTimeout: shutdownTimeout}
}

func doFHIRJSON(t *testing.T, srv *httptest.Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, srv.URL+path, r)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/fhir+json")
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode response %s %s (status %d): %v", method, path, resp.StatusCode, err)
	}
	return resp.StatusCode, decoded
}

func createObservation(t *testing.T, srv *httptest.Server, prefix, status, code, note string) string {
	t.Helper()
	body := map[string]any{
		"resourceType": "Observation",
		"status":       status,
		"code": map[string]any{
			"coding": []any{
				map[string]any{"system": "http://loinc.org", "code": code},
			},
		},
	}
	if note != "" {
		body["note"] = []any{map[string]any{"text": note}}
	}
	statusCode, res := doFHIRJSON(t, srv, http.MethodPost, prefix+"/Observation", body)
	if statusCode != http.StatusCreated {
		t.Fatalf("create Observation: want 201, got %d: %v", statusCode, res)
	}
	return res["id"].(string)
}

func createRestHookSub(t *testing.T, srv *httptest.Server, prefix, id, endpoint, payload, header string) {
	t.Helper()
	channel := map[string]any{
		"type":     "rest-hook",
		"endpoint": endpoint,
		"header":   []any{header},
	}
	if payload != "" {
		channel["payload"] = payload
	}
	statusCode, res := doFHIRJSON(t, srv, http.MethodPut, prefix+"/Subscription/"+id, map[string]any{
		"resourceType": "Subscription",
		"id":           id,
		"status":       "requested",
		"reason":       "e2e test",
		"criteria":     "Observation?code=http://loinc.org|1975-2&status=final",
		"channel":      channel,
	})
	if statusCode != http.StatusCreated || res["status"] != "active" {
		t.Fatalf("create Subscription %s: want 201 active, got %d: %v", id, statusCode, res)
	}
}

func TestIntegration_Subscriptions_E2E(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	addrs := testutil.MustKafka(t, 4,
		"e2e.matching.delon", "e2e.delivery.delon",
		"e2e.matching.deloff", "e2e.delivery.deloff",
		"e2e.matching.drainok", "e2e.delivery.drainok",
		"e2e.matching.drainexp", "e2e.delivery.drainexp",
	)

	t.Run("matching, ordering, payload modes, and delete notifications", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		hookSrv, hook := newWebhookRecorder(t)
		stack := startE2EStack(t, pool, reg, addrs, "delon", true)

		readyResp, err := stack.httpSrv.Client().Get(stack.httpSrv.URL + "/health/ready")
		if err != nil {
			t.Fatalf("get /health/ready: %v", err)
		}
		readyResp.Body.Close()
		if readyResp.StatusCode != http.StatusOK {
			t.Fatalf("ready probe = %d, want 200 (must not wait on subscriptions)", readyResp.StatusCode)
		}

		subDeadline := time.Now().Add(15 * time.Second)
		for {
			subResp, err := stack.httpSrv.Client().Get(stack.httpSrv.URL + "/health/subscriptions")
			if err != nil {
				t.Fatalf("get /health/subscriptions: %v", err)
			}
			var subBody struct {
				Status   string          `json:"status"`
				Loops    map[string]bool `json:"loops"`
				Listener struct {
					Healthy   bool `json:"healthy"`
					Listening bool `json:"listening"`
				} `json:"listener"`
			}
			decErr := json.NewDecoder(subResp.Body).Decode(&subBody)
			subResp.Body.Close()
			if subResp.StatusCode == http.StatusOK {
				if decErr != nil {
					t.Fatalf("decode /health/subscriptions: %v", decErr)
				}
				if subBody.Status != "ok" || !subBody.Loops["matching"] || !subBody.Loops["delivery"] || !subBody.Listener.Healthy {
					t.Fatalf("unexpected /health/subscriptions body: %+v", subBody)
				}
				break
			}
			if !time.Now().Before(subDeadline) {
				t.Fatalf("subscription health probe = %d (%+v), want 200", subResp.StatusCode, subBody)
			}
			time.Sleep(100 * time.Millisecond)
		}

		const prefix = "/fhir/r4"
		// IDs sort sub-a-empty before sub-z-full, so waiting on sub-z-full's marker
		// delivery guarantees every prior request on the partition has landed.
		createRestHookSub(t, stack.httpSrv, prefix, "sub-a-empty", hookSrv.URL+"/empty", "", "X-Custom-Hook: alpha")
		createRestHookSub(t, stack.httpSrv, prefix, "sub-z-full", hookSrv.URL+"/full", "application/fhir+json", "X-Custom-Hook: beta")

		// Non-matching Observations written first share the tenant partition, so
		// receiving deliveries for the matching Observation proves these were skipped.
		createObservation(t, stack.httpSrv, prefix, "preliminary", "1975-2", "wrong-status")
		createObservation(t, stack.httpSrv, prefix, "final", "9999-9", "wrong-code")

		obsID := createObservation(t, stack.httpSrv, prefix, "final", "1975-2", "v1")
		for _, note := range []string{"v2", "v3"} {
			code, updated := doFHIRJSON(t, stack.httpSrv, http.MethodPut, prefix+"/Observation/"+obsID, map[string]any{
				"resourceType": "Observation",
				"id":           obsID,
				"status":       "final",
				"code": map[string]any{
					"coding": []any{
						map[string]any{"system": "http://loinc.org", "code": "1975-2"},
					},
				},
				"note": []any{map[string]any{"text": note}},
			})
			if code != http.StatusOK {
				t.Fatalf("update Observation (%s): want 200, got %d: %v", note, code, updated)
			}
		}

		delCode, _ := doFHIRJSON(t, stack.httpSrv, http.MethodDelete, prefix+"/Observation/"+obsID, nil)
		if delCode != http.StatusNoContent {
			t.Fatalf("delete Observation: want 204, got %d", delCode)
		}

		markerID := createObservation(t, stack.httpSrv, prefix, "final", "1975-2", "marker")
		markerPath := "/full/Observation/" + markerID
		deliveries := hook.waitFor(t, ctx, hasFullPut(markerPath))
		if len(deliveries) != 10 {
			t.Fatalf("expected 10 deliveries (8 lifecycle + 2 marker), got %d", len(deliveries))
		}

		var emptyReqs, fullReqs []recordedDelivery
		for _, d := range deliveries {
			switch {
			case d.Path == "/empty":
				emptyReqs = append(emptyReqs, d)
			case strings.HasPrefix(d.Path, "/full/"):
				fullReqs = append(fullReqs, d)
			default:
				t.Fatalf("unexpected webhook path %q", d.Path)
			}
		}
		if len(emptyReqs) != 5 || len(fullReqs) != 5 {
			t.Fatalf("got %d empty and %d full deliveries, want 5 each", len(emptyReqs), len(fullReqs))
		}

		for i, req := range emptyReqs {
			if req.Method != http.MethodPost || len(req.Body) != 0 || req.CustomHook != "alpha" {
				t.Fatalf("empty delivery %d = %+v", i, req)
			}
			wantEvent := ""
			if i == 3 {
				wantEvent = "delete"
			}
			if req.FHIREvent != wantEvent {
				t.Fatalf("empty delivery %d X-FHIR-Event = %q, want %q", i, req.FHIREvent, wantEvent)
			}
		}

		wantPath := "/full/Observation/" + obsID
		for i, wantNote := range []string{"v1", "v2", "v3"} {
			req := fullReqs[i]
			if req.Method != http.MethodPut || req.Path != wantPath ||
				req.ContentType != "application/fhir+json" || req.CustomHook != "beta" || req.FHIREvent != "" {
				t.Fatalf("full delivery %d headers/method/path = %+v", i, req)
			}
			var body map[string]any
			if err := json.Unmarshal(req.Body, &body); err != nil {
				t.Fatalf("decode full delivery %d body: %v", i, err)
			}
			meta, _ := body["meta"].(map[string]any)
			notes, _ := body["note"].([]any)
			note0, _ := notes[0].(map[string]any)
			wantVer := string(rune('1' + i))
			if body["id"] != obsID || meta["versionId"] != wantVer || note0["text"] != wantNote {
				t.Fatalf("full delivery %d out of order or wrong body: id=%v version=%v note=%v",
					i, body["id"], meta["versionId"], note0["text"])
			}
		}

		delReq := fullReqs[3]
		if delReq.Method != http.MethodDelete || delReq.Path != wantPath ||
			len(delReq.Body) != 0 || delReq.CustomHook != "beta" || delReq.FHIREvent != "" {
			t.Fatalf("full delete delivery = %+v", delReq)
		}
		if markerReq := fullReqs[4]; markerReq.Method != http.MethodPut || markerReq.Path != markerPath {
			t.Fatalf("full marker delivery = %+v, want PUT %s", markerReq, markerPath)
		}

		if err := stack.shutdown(); err != nil {
			t.Fatalf("shutdown runtime: %v", err)
		}
		hook.mu.Lock()
		afterShutdown := len(hook.requests)
		hook.mu.Unlock()
		if afterShutdown != 10 {
			t.Fatalf("expected 10 deliveries after shutdown, got %d", afterShutdown)
		}
	})

	t.Run("delete notifications disabled sends nothing on delete", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		hookSrv, hook := newWebhookRecorder(t)
		stack := startE2EStack(t, pool, reg, addrs, "deloff", false)

		const prefix = "/t/t-nodel/fhir/r4"
		createRestHookSub(t, stack.httpSrv, prefix, "sub-a-empty", hookSrv.URL+"/empty", "", "X-Custom-Hook: alpha")
		createRestHookSub(t, stack.httpSrv, prefix, "sub-z-full", hookSrv.URL+"/full", "application/fhir+json", "X-Custom-Hook: beta")

		obsA := createObservation(t, stack.httpSrv, prefix, "final", "1975-2", "a")
		hook.waitFor(t, ctx, hasFullPut("/full/Observation/"+obsA))

		delCode, _ := doFHIRJSON(t, stack.httpSrv, http.MethodDelete, prefix+"/Observation/"+obsA, nil)
		if delCode != http.StatusNoContent {
			t.Fatalf("delete Observation: want 204, got %d", delCode)
		}

		// A sentinel matching Observation in the same tenant/resourceType partition
		// proves the delete was already processed without generating deliveries.
		obsB := createObservation(t, stack.httpSrv, prefix, "final", "1975-2", "b")
		deliveries := hook.waitFor(t, ctx, hasFullPut("/full/Observation/"+obsB))
		if len(deliveries) != 4 {
			t.Fatalf("expected 4 deliveries (2 creates, 0 deletes), got %d", len(deliveries))
		}
		for i, d := range deliveries {
			if d.Method == http.MethodDelete || d.FHIREvent == "delete" {
				t.Fatalf("unexpected delete notification at index %d: %+v", i, d)
			}
		}
	})

	t.Run("graceful drain completes slow webhook and does not redeliver after restart", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		var (
			slowStarted = make(chan struct{})
			slowOnce    sync.Once
			slowDone    atomic.Bool
			slowCtxErr  atomic.Value
			markerReady atomic.Bool
		)
		rec := &webhookRecorder{notify: make(chan struct{}, 16)}
		hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !markerReady.Load() {
				slowOnce.Do(func() { close(slowStarted) })
				select {
				case <-time.After(2 * time.Second):
					slowCtxErr.Store("")
					slowDone.Store(true)
				case <-r.Context().Done():
					slowCtxErr.Store(r.Context().Err().Error())
					return
				}
			}
			rec.mu.Lock()
			rec.requests = append(rec.requests, recordedDelivery{Method: r.Method, Path: r.URL.Path})
			rec.mu.Unlock()
			select {
			case rec.notify <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(hookSrv.Close)

		const prefix = "/t/t-drainok/fhir/r4"
		stack1 := startE2EStack(t, pool, reg, addrs, "drainok", false)
		createRestHookSub(t, stack1.httpSrv, prefix, "sub-drain-ok", hookSrv.URL+"/hook", "application/fhir+json", "X-Custom-Hook: drain")

		obs1 := createObservation(t, stack1.httpSrv, prefix, "final", "1975-2", "drain-ok")
		select {
		case <-slowStarted:
		case <-ctx.Done():
			t.Fatal("timed out waiting for slow webhook to start")
		}

		if err := stack1.shutdown(); err != nil {
			t.Fatalf("shutdown during slow webhook: %v", err)
		}
		if !slowDone.Load() {
			t.Fatalf("slow webhook did not complete during 10s drain (ctx err=%v)", slowCtxErr.Load())
		}
		if err := stack1.broker.Close(); err != nil {
			t.Fatalf("close first broker: %v", err)
		}

		// Re-open consumer on the same group and send a marker to prove obs1 is not redelivered.
		markerReady.Store(true)
		stack2 := startE2EStack(t, pool, reg, addrs, "drainok", false)
		marker := createObservation(t, stack2.httpSrv, prefix, "final", "1975-2", "marker")

		waitCtx, waitCancel := context.WithTimeout(ctx, 20*time.Second)
		defer waitCancel()
		got := rec.waitFor(t, waitCtx, hasFullPut("/hook/Observation/"+marker))
		obs1Count := 0
		for _, d := range got {
			if d.Path == "/hook/Observation/"+obs1 {
				obs1Count++
			}
		}
		if obs1Count != 1 {
			t.Fatalf("obs1 delivery count = %d, want 1 (deliveries=%+v)", obs1Count, got)
		}
		if err := stack2.shutdown(); err != nil {
			t.Fatalf("shutdown restarted stack: %v", err)
		}
	})

	t.Run("drain deadline exceeded cancels in-flight webhook and redelivers after restart", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		var (
			attempts    atomic.Int32
			firstIn     = make(chan struct{})
			canceled    = make(chan struct{})
			redelivered = make(chan string, 2)
		)
		hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Drain request body so net/http starts backgroundRead and surfaces client disconnect via r.Context().Done().
			_, _ = io.Copy(io.Discard, r.Body)
			n := attempts.Add(1)
			if n == 1 {
				close(firstIn)
				select {
				case <-r.Context().Done():
					close(canceled)
					return
				case <-time.After(10 * time.Second):
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			redelivered <- r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(hookSrv.Close)

		const prefix = "/t/t-drainexp/fhir/r4"
		stack1 := startE2EStack(t, pool, reg, addrs, "drainexp", false)
		createRestHookSub(t, stack1.httpSrv, prefix, "sub-drain-exp", hookSrv.URL+"/hook", "application/fhir+json", "X-Custom-Hook: exp")

		obsID := createObservation(t, stack1.httpSrv, prefix, "final", "1975-2", "drain-exp")
		select {
		case <-firstIn:
		case <-ctx.Done():
			t.Fatal("timed out waiting for first webhook attempt")
		}

		if err := stack1.shutdownTimeout(250 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdownTimeout = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-canceled:
		case <-ctx.Done():
			t.Fatal("in-flight webhook context was not canceled at drain deadline")
		}
		if err := stack1.broker.Close(); err != nil {
			t.Fatalf("close first broker: %v", err)
		}

		stack2 := startE2EStack(t, pool, reg, addrs, "drainexp", false)
		select {
		case gotPath := <-redelivered:
			if want := "/hook/Observation/" + obsID; gotPath != want {
				t.Fatalf("redelivered path = %q, want %q", gotPath, want)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for redelivery after restart")
		}
		if err := stack2.shutdown(); err != nil {
			t.Fatalf("shutdown restarted stack: %v", err)
		}
	})
}
