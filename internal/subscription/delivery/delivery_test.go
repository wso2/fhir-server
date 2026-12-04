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

package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/subscription"
)

var fixedTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func testOptions() Options {
	return Options{
		Timeout:         5 * time.Second,
		MaxRetries:      3,
		InitialDelay:    1 * time.Second,
		MaxDelay:        10 * time.Second,
		Multiplier:      2,
		Jitter:          0,
		AuditMaxSizeMB:  1,
		AuditMaxBackups: 2,
	}
}

func newTestDeliverer(lookup SubscriptionLookup, client *http.Client, opts Options) *Deliverer {
	d := New(opts, lookup, client, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	d.randFrac = func() float64 { return 0 }
	d.now = func() time.Time { return fixedTime }
	return d
}

type fakeLookup struct {
	subs map[string]map[string]any
	err  error
}

func (f *fakeLookup) Get(ctx context.Context, tenant, id string) (map[string]any, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	sub, ok := f.subs[tenant+"/"+id]
	return sub, ok, nil
}

func activeSub(channel map[string]any) map[string]any {
	return map[string]any{"status": "active", "criteria": "Patient?_id=p1", "channel": channel}
}

func restHookChannel(endpoint, payload string, headers []string) map[string]any {
	c := map[string]any{"type": "rest-hook", "endpoint": endpoint}
	if payload != "" {
		c["payload"] = payload
	}
	if len(headers) > 0 {
		h := make([]any, len(headers))
		for i, s := range headers {
			h[i] = s
		}
		c["header"] = h
	}
	return c
}

func deliveryJob(op subscription.Op, resource json.RawMessage) subscription.DeliveryJob {
	return subscription.DeliveryJob{
		Tenant:         "tenant-1",
		SubscriptionID: "sub-1",
		ResourceType:   "Patient",
		ID:             "p1",
		VersionID:      3,
		Op:             op,
		Resource:       resource,
	}
}

func message(job subscription.DeliveryJob) broker.Message {
	b, _ := json.Marshal(job)
	return broker.Message{Topic: "fhir.subscriptions.delivery", Key: subscription.DeliveryKey(job.Tenant, job.ResourceType), Value: b}
}

func TestSuccess(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	d := newTestDeliverer(lookup, server.Client(), testOptions())

	job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestPayload(t *testing.T) {
	resource := json.RawMessage(`{"resourceType":"Patient","id":"p1","active":true}`)
	cases := []struct {
		name      string
		payload   string
		wantCT    string
		checkBody func([]byte) bool
	}{
		{"empty", "", "", func(b []byte) bool { return len(b) == 0 }},
		{"json", "application/fhir+json", "application/fhir+json", func(b []byte) bool { return bytes.Equal(b, resource) }},
		{"xml", "application/fhir+xml", "application/fhir+xml", func(b []byte) bool { return bytes.Contains(b, []byte("<Patient")) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotCT string
			var gotBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotCT = r.Header.Get("Content-Type")
				gotBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, tc.payload, nil))}}
			d := newTestDeliverer(lookup, server.Client(), testOptions())

			job := deliveryJob(subscription.OpCreate, resource)
			if err := d.Handle(context.Background(), message(job)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if gotCT != tc.wantCT {
				t.Fatalf("content-type = %q, want %q", gotCT, tc.wantCT)
			}
			if !tc.checkBody(gotBody) {
				t.Fatalf("unexpected body %q", gotBody)
			}
		})
	}
}

func TestHeadersAndDeleteEvent(t *testing.T) {
	got := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got["X-Api-Key"] = r.Header.Get("X-Api-Key")
		got["Authorization"] = r.Header.Get("Authorization")
		got["X-FHIR-Event"] = r.Header.Get("X-FHIR-Event")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	channel := restHookChannel(server.URL, "application/fhir+json", []string{"X-Api-Key: abc123", "Authorization: Bearer tok"})
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(channel)}}
	d := newTestDeliverer(lookup, server.Client(), testOptions())

	job := deliveryJob(subscription.OpDelete, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got["X-Api-Key"] != "abc123" || got["Authorization"] != "Bearer tok" {
		t.Fatalf("channel headers not set: %v", got)
	}
	if got["X-FHIR-Event"] != "delete" {
		t.Fatalf("X-FHIR-Event = %q, want delete", got["X-FHIR-Event"])
	}
}

func TestNoEventHeaderOnNonDelete(t *testing.T) {
	got := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-FHIR-Event")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	d := newTestDeliverer(lookup, server.Client(), testOptions())

	job := deliveryJob(subscription.OpCreate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got != "" {
		t.Fatalf("X-FHIR-Event = %q, want empty", got)
	}
}

func TestRetryThenSuccess(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	var sleeps []time.Duration
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	d := newTestDeliverer(lookup, server.Client(), testOptions())
	d.sleep = func(ctx context.Context, dur time.Duration) error {
		sleeps = append(sleeps, dur)
		return ctx.Err()
	}

	job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
	if want := []time.Duration{1 * time.Second, 2 * time.Second}; !reflect.DeepEqual(sleeps, want) {
		t.Fatalf("sleeps = %v, want %v", sleeps, want)
	}
}

func TestRetryExhaustionAudits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "application/fhir+json", nil))}}
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(lookup, server.Client(), opts)

	job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("audit lines = %d, want 1", len(lines))
	}
	var rec auditRecord
	if err := json.Unmarshal(lines[0], &rec); err != nil {
		t.Fatalf("unmarshal audit: %v", err)
	}
	if rec.Attempts != opts.MaxRetries+1 {
		t.Fatalf("attempts = %d, want %d", rec.Attempts, opts.MaxRetries+1)
	}
	if rec.LastStatus != http.StatusBadGateway {
		t.Fatalf("lastStatus = %d, want 502", rec.LastStatus)
	}
	if rec.Tenant != "tenant-1" || rec.SubscriptionID != "sub-1" || rec.Job.ID != "p1" {
		t.Fatalf("audit record fields: %+v", rec)
	}
}

func TestNonRetryable4xxNoRetry(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(lookup, server.Client(), opts)

	job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (no retry)", calls)
	}
	b, _ := os.ReadFile(path)
	var rec auditRecord
	if err := json.Unmarshal(bytes.TrimSpace(b), &rec); err != nil {
		t.Fatalf("unmarshal audit: %v", err)
	}
	if rec.Attempts != 1 || rec.LastStatus != http.StatusBadRequest {
		t.Fatalf("audit record: %+v", rec)
	}
}

func Test429RetryAfter(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "10")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	var slept time.Duration
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	opts := testOptions()
	opts.MaxDelay = 3 * time.Second
	d := newTestDeliverer(lookup, server.Client(), opts)
	d.sleep = func(ctx context.Context, dur time.Duration) error {
		slept = dur
		return ctx.Err()
	}

	job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if slept != 3*time.Second {
		t.Fatalf("sleep = %v, want 3s (Retry-After capped by MaxDelay)", slept)
	}
}

func TestDiscard(t *testing.T) {
	cases := []struct {
		name string
		sub  map[string]any
	}{
		{"missing", nil},
		{"not-active", map[string]any{"status": "off"}},
		{"expired", map[string]any{"status": "active", "end": "2000-01-01T00:00:00Z"}},
		{"unsupported-channel", map[string]any{"status": "active", "channel": map[string]any{"type": "websocket", "endpoint": "ws://x"}}},
		{"no-endpoint", map[string]any{"status": "active", "channel": map[string]any{"type": "rest-hook"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			subs := map[string]map[string]any{}
			if tc.sub != nil {
				subs["tenant-1/sub-1"] = tc.sub
			}
			lookup := &fakeLookup{subs: subs}
			d := newTestDeliverer(lookup, server.Client(), testOptions())

			job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
			if err := d.Handle(context.Background(), message(job)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if hits != 0 {
				t.Fatalf("endpoint called %d times, want 0 (discarded)", hits)
			}
		})
	}
}

func TestCtxCancelMidBackoff(t *testing.T) {
	firstReq := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-firstReq:
		default:
			close(firstReq)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(lookup, server.Client(), opts)
	d.sleep = func(ctx context.Context, _ time.Duration) error {
		<-ctx.Done()
		return ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- d.Handle(ctx, message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))))
	}()

	<-firstReq
	cancel()

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("audit file should not be written on cancellation")
	}
}

func TestLookupErrorRedelivers(t *testing.T) {
	lookup := &fakeLookup{err: errors.New("db down")}
	d := newTestDeliverer(lookup, nil, testOptions())

	job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
	if err := d.Handle(context.Background(), message(job)); err == nil {
		t.Fatal("Handle should return the lookup error so the message is redelivered")
	}
}

func TestRotatingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.log")
	r := newRotatingFile(path, 1, 2)
	r.maxSize = 20
	defer r.Close()

	for i := 0; i < 3; i++ {
		if err := r.Append(bytes.Repeat([]byte("x"), 20)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	total := 0
	for _, f := range []string{path, path + ".1", path + ".2"} {
		b, err := os.ReadFile(f)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("read %s: %v", f, err)
		}
		total += bytes.Count(b, []byte("x"))
	}
	if total != 60 {
		t.Fatalf("rotated total bytes = %d, want 60", total)
	}
}
