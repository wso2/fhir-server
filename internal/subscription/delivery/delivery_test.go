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
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/subscription"
)

var fixedTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func testOptions() Options {
	return Options{
		Timeout:              5 * time.Second,
		MaxRetries:           3,
		InitialDelay:         time.Second,
		MaxDelay:             10 * time.Second,
		Multiplier:           2,
		AllowPrivateNetworks: true,
		DeleteNotifications:  true,
	}
}

func newTestDeliverer(t *testing.T, lookup SubscriptionLookup, client *http.Client, opts Options) *Deliverer {
	t.Helper()
	return newTestDelivererWithLogger(t, lookup, client, opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func newTestDelivererWithLogger(t *testing.T, lookup SubscriptionLookup, client *http.Client, opts Options, log *slog.Logger) *Deliverer {
	t.Helper()
	if opts.AuditPath == "" {
		opts.AuditPath = filepath.Join(t.TempDir(), "audit.log")
	}
	d, err := New(opts, lookup, client, log)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.sleep = func(context.Context, time.Duration) error { return nil }
	d.now = func() time.Time { return fixedTime }
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return d
}

type failingAudit struct{}

func (failingAudit) Append(context.Context, []byte) error { return errors.New("audit unavailable") }
func (failingAudit) Close() error                         { return nil }

type fakeLookup struct {
	subs  map[string]map[string]any
	err   error
	calls int
	onGet func()
}

func (f *fakeLookup) Get(_ context.Context, tenant, id string) (map[string]any, bool, error) {
	f.calls++
	if f.onGet != nil {
		f.onGet()
	}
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
	channel := map[string]any{"type": "rest-hook", "endpoint": endpoint}
	if payload != "" {
		channel["payload"] = payload
	}
	if len(headers) > 0 {
		values := make([]any, len(headers))
		for i, value := range headers {
			values[i] = value
		}
		channel["header"] = values
	}
	return channel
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
	value, _ := json.Marshal(job)
	return broker.Message{Topic: "fhir.subscriptions.delivery", Key: subscription.DeliveryKey(job.Tenant, job.ResourceType), Value: value}
}

func readAuditRecords(t *testing.T, path string) []auditRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	lines := bytes.Split(data, []byte("\n"))
	records := make([]auditRecord, 0, len(lines))
	for _, line := range lines {
		var record auditRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("unmarshal audit line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func TestMalformedMessageIsAuditedAndAcknowledged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(t, &fakeLookup{}, nil, opts)
	m := broker.Message{Topic: "delivery-test", Partition: 3, Offset: 9, Value: []byte(`{"broken"}`)}
	before := testutil.ToFloat64(auditedTotal)
	if err := d.Handle(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(auditedTotal); got != before+1 {
		t.Fatalf("auditedTotal = %v, want %v", got, before+1)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record malformedAuditRecord
	if err := json.Unmarshal(bytes.TrimSpace(data), &record); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(record.RawValueBase64)
	if err != nil {
		t.Fatal(err)
	}
	if record.Topic != m.Topic || record.Partition != m.Partition || record.Offset != m.Offset || record.Error == "" || !bytes.Equal(raw, m.Value) {
		t.Fatalf("audit record = %+v, raw = %q", record, raw)
	}
}

func TestAuditAppendErrorPreventsAckAndMetric(t *testing.T) {
	t.Run("malformed message", func(t *testing.T) {
		d := newTestDeliverer(t, &fakeLookup{}, nil, testOptions())
		if err := d.audit.Close(); err != nil {
			t.Fatal(err)
		}
		d.audit = failingAudit{}
		before := testutil.ToFloat64(auditedTotal)
		err := d.Handle(context.Background(), broker.Message{Topic: "delivery-test", Value: []byte(`not-json`)})
		if err == nil || !strings.Contains(err.Error(), "audit unavailable") {
			t.Fatalf("Handle error = %v", err)
		}
		if got := testutil.ToFloat64(auditedTotal); got != before {
			t.Fatalf("auditedTotal = %v, want %v", got, before)
		}
	})

	t.Run("terminal delivery failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer server.Close()
		lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
		d := newTestDeliverer(t, lookup, server.Client(), testOptions())
		if err := d.audit.Close(); err != nil {
			t.Fatal(err)
		}
		d.audit = failingAudit{}
		before := testutil.ToFloat64(auditedTotal)
		err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`))))
		if err == nil || !strings.Contains(err.Error(), "audit unavailable") {
			t.Fatalf("Handle error = %v", err)
		}
		if got := testutil.ToFloat64(auditedTotal); got != before {
			t.Fatalf("auditedTotal = %v, want %v", got, before)
		}
	})
}

func TestRequestByOperationAndPayload(t *testing.T) {
	resource := json.RawMessage(`{"resourceType":"Patient","id":"p1","active":true}`)
	for _, payload := range []string{"", "application/fhir+json"} {
		for _, op := range []subscription.Op{subscription.OpCreate, subscription.OpUpdate, subscription.OpDelete} {
			name := payload + "/" + string(op)
			if payload == "" {
				name = "empty/" + string(op)
			}
			t.Run(name, func(t *testing.T) {
				var gotMethod, gotPath, gotContentType, gotHeader, gotEvent string
				var gotBody []byte
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotMethod = r.Method
					gotPath = r.URL.RequestURI()
					gotContentType = r.Header.Get("Content-Type")
					gotHeader = r.Header.Get("X-Api-Key")
					gotEvent = r.Header.Get("X-FHIR-Event")
					gotBody, _ = io.ReadAll(r.Body)
					w.WriteHeader(http.StatusNoContent)
				}))
				defer server.Close()

				channel := restHookChannel(server.URL+"/fhir/base/", payload, []string{"X-Api-Key: abc123"})
				lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(channel)}}
				d := newTestDeliverer(t, lookup, server.Client(), testOptions())
				if err := d.Handle(context.Background(), message(deliveryJob(op, resource))); err != nil {
					t.Fatalf("Handle: %v", err)
				}

				wantMethod := http.MethodPost
				wantPath := "/fhir/base/"
				var wantBody []byte
				wantContentType := ""
				wantEvent := ""
				if payload != "" {
					wantPath = "/fhir/base/Patient/p1"
					wantMethod = http.MethodPut
					if op == subscription.OpDelete {
						wantMethod = http.MethodDelete
					} else {
						wantBody = resource
						wantContentType = payload
					}
				} else if op == subscription.OpDelete {
					wantEvent = "delete"
				}
				if gotMethod != wantMethod || gotPath != wantPath || !bytes.Equal(gotBody, wantBody) {
					t.Fatalf("request = %s %s body %q, want %s %s body %q", gotMethod, gotPath, gotBody, wantMethod, wantPath, wantBody)
				}
				if gotContentType != wantContentType || gotHeader != "abc123" || gotEvent != wantEvent {
					t.Fatalf("headers = content-type %q, api key %q, event %q", gotContentType, gotHeader, gotEvent)
				}
			})
		}
	}
}

func TestApplicationJSONPayload(t *testing.T) {
	var contentTypes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentTypes = append([]string{}, r.Header.Values("Content-Type")...)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "Application/JSON; charset=utf-8", []string{"Content-Type: application/fhir+xml"}))}}
	d := newTestDeliverer(t, lookup, server.Client(), testOptions())
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpCreate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`)))); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(contentTypes, []string{"application/json"}) {
		t.Fatalf("Content-Type values = %q, want [application/json]", contentTypes)
	}
}

func TestXMLIsTerminalWithoutSending(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "application/fhir+xml", nil))}}
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, server.Client(), opts)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`)))); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("calls = %d, want 0", calls)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || !strings.Contains(records[0].LastError, "unsupported payload") {
		t.Fatalf("audit records = %+v", records)
	}
}

func TestInvalidChannelHeadersAreTerminal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header any
	}{
		{"not an array", "X-Api-Key: secret"},
		{"non-string entry", []any{42}},
		{"missing colon", []any{"Authorization"}},
		{"invalid name", []any{"Bad Name: value"}},
		{"invalid value", []any{"X-Api-Key: bad\nvalue"}},
		{"forbidden Host", []any{"Host: evil.example"}},
		{"forbidden Content-Length", []any{"Content-Length: 0"}},
		{"forbidden Transfer-Encoding", []any{"Transfer-Encoding: chunked"}},
		{"forbidden Connection", []any{"Connection: close"}},
		{"forbidden Proxy-Authorization", []any{"Proxy-Authorization: Basic secret"}},
		{"forbidden Upgrade", []any{"Upgrade: websocket"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			channel := restHookChannel(server.URL, "", nil)
			channel["header"] = tc.header
			lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(channel)}}
			path := filepath.Join(t.TempDir(), "audit.log")
			opts := testOptions()
			opts.AuditPath = path
			d := newTestDeliverer(t, lookup, server.Client(), opts)
			if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
				t.Fatal(err)
			}
			if calls != 0 || lookup.calls != 1 {
				t.Fatalf("HTTP calls = %d, lookups = %d; want 0 and 1", calls, lookup.calls)
			}
			if records := readAuditRecords(t, path); len(records) != 1 || records[0].Attempts != 1 {
				t.Fatalf("audit records = %+v", records)
			}
		})
	}
}

func TestRedirectIsNotFollowedAndIsTerminal(t *testing.T) {
	targetCalls := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	sourceCalls := 0
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceCalls++
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()

	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(source.URL, "", nil))}}
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, source.Client(), opts)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if sourceCalls != 1 || targetCalls != 0 {
		t.Fatalf("source calls = %d, target calls = %d", sourceCalls, targetCalls)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || records[0].Attempts != 1 || records[0].LastStatus != http.StatusFound {
		t.Fatalf("audit records = %+v", records)
	}
}

func TestRetryThenSuccess(t *testing.T) {
	calls := 0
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
	d := newTestDeliverer(t, lookup, server.Client(), testOptions())
	d.sleep = func(_ context.Context, delay time.Duration) error {
		sleeps = append(sleeps, delay)
		return nil
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || lookup.calls != 3 {
		t.Fatalf("HTTP calls = %d, lookups = %d; want 3 each", calls, lookup.calls)
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; !reflect.DeepEqual(sleeps, want) {
		t.Fatalf("sleeps = %v, want %v", sleeps, want)
	}
}

func TestRetryExhaustionAudits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, server.Client(), opts)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`)))); err != nil {
		t.Fatal(err)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || records[0].Attempts != opts.MaxRetries+1 || records[0].LastStatus != http.StatusBadGateway {
		t.Fatalf("audit records = %+v", records)
	}
}

func TestMaxRetriesZeroMakesOneAttempt(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	opts := testOptions()
	opts.MaxRetries = 0
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, server.Client(), opts)
	d.sleep = func(context.Context, time.Duration) error {
		t.Fatal("sleep called with retries disabled")
		return nil
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || lookup.calls != 1 {
		t.Fatalf("HTTP calls = %d, lookups = %d; want 1 each", calls, lookup.calls)
	}
	if records := readAuditRecords(t, path); len(records) != 1 || records[0].Attempts != 1 {
		t.Fatalf("audit records = %+v", records)
	}
}

func TestRequestTimeoutStatusIsRetried(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusRequestTimeout)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	opts := testOptions()
	opts.MaxRetries = 1
	d := newTestDeliverer(t, lookup, server.Client(), opts)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("HTTP calls = %d, want 2", calls)
	}
}

func TestRetryAfterVariants(t *testing.T) {
	d := newTestDeliverer(t, &fakeLookup{}, nil, testOptions())
	cases := []struct {
		name   string
		value  string
		want   time.Duration
		wantOK bool
	}{
		{"zero", "0", 0, true},
		{"seconds", "30", 10 * time.Second, true},
		{"HTTP date", fixedTime.Add(7 * time.Second).Format(http.TimeFormat), 7 * time.Second, true},
		{"past HTTP date", fixedTime.Add(-time.Second).Format(http.TimeFormat), 0, true},
		{"overflow", "9223372036854775807", 10 * time.Second, true},
		{"negative", "-5", 0, false},
		{"invalid", "later", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{Header: http.Header{"Retry-After": []string{tc.value}}}
			if got, ok := d.retryAfter(response); got != tc.want || ok != tc.wantOK {
				t.Fatalf("retryAfter = (%v, %v), want (%v, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
	d.opts.Jitter = 0.5
	if got := d.nextDelay(d.newBackOff(), 30*time.Second, true); got != 10*time.Second {
		t.Fatalf("jittered Retry-After = %v, want cap 10s", got)
	}
	if got := d.nextDelay(d.newBackOff(), 0, true); got != 0 {
		t.Fatalf("zero Retry-After = %v, want 0", got)
	}
}

func TestRetryAfterOn503(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	d := newTestDeliverer(t, lookup, server.Client(), testOptions())
	var slept time.Duration
	d.sleep = func(_ context.Context, delay time.Duration) error {
		slept = delay
		return nil
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if slept != 9*time.Second {
		t.Fatalf("sleep = %v, want 9s", slept)
	}
}

func TestBackoffSaturates(t *testing.T) {
	d := newTestDeliverer(t, &fakeLookup{}, nil, testOptions())
	bo := d.newBackOff()
	var got time.Duration
	for range 64 {
		got = d.nextDelay(bo, 0, false)
	}
	if got != d.opts.MaxDelay {
		t.Fatalf("backoff = %v, want %v", got, d.opts.MaxDelay)
	}
}

func TestBackoffJitterBounds(t *testing.T) {
	opts := testOptions()
	opts.InitialDelay = time.Second
	opts.MaxDelay = 10 * time.Second
	opts.Multiplier = 2
	opts.Jitter = 0.2
	d := newTestDeliverer(t, &fakeLookup{}, nil, opts)

	for range 100 {
		if got := d.nextDelay(d.newBackOff(), 0, false); got < 800*time.Millisecond || got > 1200*time.Millisecond {
			t.Fatalf("first jittered backoff = %v, want within [800ms, 1.2s]", got)
		}
	}
	bo := d.newBackOff()
	for range 4 {
		d.nextDelay(bo, 0, false)
	}
	for range 100 {
		if got := d.nextDelay(bo, 0, false); got < 8*time.Second || got > 10*time.Second {
			t.Fatalf("capped jittered backoff = %v, want within [8s, 10s]", got)
		}
	}
}

func TestNewClampsBackoffOptions(t *testing.T) {
	opts := testOptions()
	opts.Multiplier = 0
	opts.MaxDelay = 0
	d := newTestDeliverer(t, &fakeLookup{}, nil, opts)
	if d.opts.Multiplier != 1 || d.opts.MaxDelay != opts.InitialDelay {
		t.Fatalf("options = multiplier %v, maxDelay %v; want 1, %v", d.opts.Multiplier, d.opts.MaxDelay, opts.InitialDelay)
	}
}

func TestOptionsClampRetryAndJitterBounds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxRetries  int
		jitter      float64
		wantRetries int
		wantJitter  float64
	}{
		{"negative values", -4, -0.5, 0, 0},
		{"excess jitter", 2, 1.5, 2, 1},
		{"NaN jitter", 2, math.NaN(), 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions()
			opts.MaxRetries = tc.maxRetries
			opts.Jitter = tc.jitter
			d := newTestDeliverer(t, &fakeLookup{}, nil, opts)
			if d.opts.MaxRetries != tc.wantRetries || d.opts.Jitter != tc.wantJitter {
				t.Fatalf("options = retries %d, jitter %v; want %d, %v", d.opts.MaxRetries, d.opts.Jitter, tc.wantRetries, tc.wantJitter)
			}
		})
	}
}

func TestRevocationDuringBackoffStopsSending(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	sub := activeSub(restHookChannel(server.URL, "", nil))
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": sub}}
	d := newTestDeliverer(t, lookup, server.Client(), testOptions())
	d.sleep = func(context.Context, time.Duration) error {
		sub["status"] = "off"
		return nil
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || lookup.calls != 2 {
		t.Fatalf("HTTP calls = %d, lookups = %d; want 1 and 2", calls, lookup.calls)
	}
}

func TestRetryRebuildsRequestFromCurrentChannel(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer first.Close()
	var secondHeader string
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHeader = r.Header.Get("X-Api-Key")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer second.Close()
	channel := restHookChannel(first.URL, "", []string{"X-Api-Key: old"})
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(channel)}}
	d := newTestDeliverer(t, lookup, first.Client(), testOptions())
	d.sleep = func(context.Context, time.Duration) error {
		channel["endpoint"] = second.URL
		channel["header"] = []any{"X-Api-Key: new"}
		return nil
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if secondHeader != "new" {
		t.Fatalf("second request header = %q, want new", secondHeader)
	}
}

func TestDiscard(t *testing.T) {
	for _, tc := range []struct {
		name string
		sub  func(endpoint string) map[string]any
	}{
		{"missing", func(string) map[string]any { return nil }},
		{"not-active", func(endpoint string) map[string]any {
			sub := activeSub(restHookChannel(endpoint, "", nil))
			sub["status"] = "off"
			return sub
		}},
		{"expired", func(endpoint string) map[string]any {
			sub := activeSub(restHookChannel(endpoint, "", nil))
			sub["end"] = "2000-01-01T00:00:00Z"
			return sub
		}},
		{"expired at current time", func(endpoint string) map[string]any {
			sub := activeSub(restHookChannel(endpoint, "", nil))
			sub["end"] = fixedTime.Format(time.RFC3339Nano)
			return sub
		}},
		{"unsupported-channel", func(endpoint string) map[string]any {
			return activeSub(map[string]any{"type": "websocket", "endpoint": endpoint})
		}},
		{"no-endpoint", func(string) map[string]any {
			return activeSub(map[string]any{"type": "rest-hook"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			subs := map[string]map[string]any{}
			if sub := tc.sub(server.URL); sub != nil {
				subs["tenant-1/sub-1"] = sub
			}
			lookup := &fakeLookup{subs: subs}
			d := newTestDeliverer(t, lookup, server.Client(), testOptions())
			if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
				t.Fatal(err)
			}
			if hits != 0 {
				t.Fatalf("endpoint called %d times, want 0", hits)
			}
		})
	}
}

func TestInvalidSubscriptionEndLogsWarning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	sub := activeSub(restHookChannel(server.URL, "", nil))
	sub["end"] = "not-a-timestamp"
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": sub}}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	d := newTestDelivererWithLogger(t, lookup, server.Client(), testOptions(), log)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "delivery: invalid subscription end") {
		t.Fatalf("logs = %q", logs.String())
	}
}

func TestDeleteNotificationsFlag(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		calls   int
	}{
		{"disabled drops queued delete", false, 0},
		{"enabled delivers delete", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
			opts := testOptions()
			opts.DeleteNotifications = tc.enabled
			d := newTestDeliverer(t, lookup, server.Client(), opts)
			if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpDelete, json.RawMessage(`{}`)))); err != nil {
				t.Fatal(err)
			}
			if calls != tc.calls {
				t.Fatalf("calls = %d, want %d", calls, tc.calls)
			}
		})
	}
}

func TestContextCancellationNeverAudits(t *testing.T) {
	t.Run("at entry", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.log")
		lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel("invalid%url", "", nil))}}
		opts := testOptions()
		opts.AuditPath = path
		d := newTestDeliverer(t, lookup, nil, opts)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := d.Handle(ctx, message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`))))
		if !errors.Is(err, context.Canceled) || lookup.calls != 0 {
			t.Fatalf("err = %v, lookups = %d", err, lookup.calls)
		}
		if records := readAuditRecords(t, path); len(records) != 0 {
			t.Fatalf("audit records = %+v", records)
		}
	})

	t.Run("after lookup", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.log")
		ctx, cancel := context.WithCancel(context.Background())
		lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel("http://receiver.example", "", nil))}, onGet: cancel}
		opts := testOptions()
		opts.AuditPath = path
		d := newTestDeliverer(t, lookup, nil, opts)
		if err := d.Handle(ctx, message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if records := readAuditRecords(t, path); len(records) != 0 {
			t.Fatalf("audit records = %+v", records)
		}
	})

	t.Run("mid backoff", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		path := filepath.Join(t.TempDir(), "audit.log")
		lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
		opts := testOptions()
		opts.AuditPath = path
		d := newTestDeliverer(t, lookup, server.Client(), opts)
		sleepEntered := make(chan struct{})
		d.sleep = func(ctx context.Context, _ time.Duration) error {
			close(sleepEntered)
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		retriesBefore := testutil.ToFloat64(retriedTotal)
		go func() {
			done <- d.Handle(ctx, message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`))))
		}()
		<-sleepEntered
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if got := testutil.ToFloat64(retriedTotal); got != retriesBefore {
			t.Fatalf("retriedTotal = %v, want %v after canceled sleep", got, retriesBefore)
		}
		if records := readAuditRecords(t, path); len(records) != 0 {
			t.Fatalf("audit records = %+v", records)
		}
	})
}

func TestPermanentRequestErrorDoesNotRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel("://bad?token=secret", "", nil))}}
	opts := testOptions()
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, nil, opts)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if lookup.calls != 1 {
		t.Fatalf("lookups = %d, want 1", lookup.calls)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || strings.Contains(records[0].LastError, "secret") {
		t.Fatalf("audit records = %+v", records)
	}
}

func TestLookupErrorRedelivers(t *testing.T) {
	lookup := &fakeLookup{err: errors.New("db down")}
	d := newTestDeliverer(t, lookup, nil, testOptions())
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err == nil {
		t.Fatal("Handle should return the lookup error")
	}
}

func TestAttemptTimeoutIsAudited(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	opts := testOptions()
	opts.MaxRetries = 0
	opts.Timeout = 20 * time.Millisecond
	opts.AuditPath = path
	d := newTestDeliverer(t, lookup, server.Client(), opts)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || !strings.Contains(records[0].LastError, "context deadline exceeded") {
		t.Fatalf("audit records = %+v", records)
	}
}

type staticLookup struct {
	sub map[string]any
}

func (l staticLookup) Get(context.Context, string, string) (map[string]any, bool, error) {
	return l.sub, true, nil
}

func TestConcurrentHandle(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	lookup := staticLookup{sub: activeSub(restHookChannel(server.URL, "", nil))}
	d := newTestDeliverer(t, lookup, server.Client(), testOptions())
	m := message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`)))
	const workers = 16
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := d.Handle(context.Background(), m); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := calls.Load(); got != workers {
		t.Fatalf("HTTP calls = %d, want %d", got, workers)
	}
}

func TestDeliveryMetricNamesBucketsAndLatencyClamp(t *testing.T) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fhir_subscription_delivery_e2e_published_seconds", "fhir_subscription_delivery_e2e_matched_seconds"} {
		found := false
		for _, family := range families {
			if family.GetName() != name {
				continue
			}
			found = true
			buckets := family.GetMetric()[0].GetHistogram().GetBucket()
			if len(buckets) < 2 || buckets[len(buckets)-2].GetUpperBound() != 60 || buckets[len(buckets)-1].GetUpperBound() != 120 {
				t.Fatalf("%s buckets = %+v", name, buckets)
			}
		}
		if !found {
			t.Fatalf("metric %s not found", name)
		}
	}

	d := newTestDeliverer(t, &fakeLookup{}, nil, testOptions())
	beforePublished := &dto.Metric{}
	beforeMatched := &dto.Metric{}
	if err := e2ePublishedSeconds.Write(beforePublished); err != nil {
		t.Fatal(err)
	}
	if err := e2eMatchedSeconds.Write(beforeMatched); err != nil {
		t.Fatal(err)
	}
	job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`))
	job.PublishedAt = fixedTime.Add(time.Second)
	job.MatchedAt = fixedTime.Add(-2 * time.Second)
	d.observeLatency(&job)
	afterPublished := &dto.Metric{}
	afterMatched := &dto.Metric{}
	if err := e2ePublishedSeconds.Write(afterPublished); err != nil {
		t.Fatal(err)
	}
	if err := e2eMatchedSeconds.Write(afterMatched); err != nil {
		t.Fatal(err)
	}
	published := afterPublished.GetHistogram()
	matched := afterMatched.GetHistogram()
	if published.GetSampleCount() != beforePublished.GetHistogram().GetSampleCount()+1 || published.GetSampleSum() != beforePublished.GetHistogram().GetSampleSum() {
		t.Fatalf("published latency was not clamped to zero: before %+v, after %+v", beforePublished.GetHistogram(), published)
	}
	if matched.GetSampleCount() != beforeMatched.GetHistogram().GetSampleCount()+1 || matched.GetSampleSum()-beforeMatched.GetHistogram().GetSampleSum() != 2 {
		t.Fatalf("matched latency = before %+v, after %+v", beforeMatched.GetHistogram(), matched)
	}
}

func TestSuccessResponseWithCanceledContextAcks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil))}}
	d := newTestDeliverer(t, lookup, server.Client(), testOptions())
	baseClient := d.client
	d.client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := baseClient.Transport.RoundTrip(req)
			cancel()
			return resp, err
		}),
	}
	before := testutil.ToFloat64(deliveredTotal)
	if err := d.Handle(ctx, message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatalf("Handle = %v, want nil after 2xx", err)
	}
	if got := testutil.ToFloat64(deliveredTotal); got != before+1 {
		t.Fatalf("deliveredTotal = %v, want %v", got, before+1)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAuditRedactsSecrets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL + "/hook")
	endpoint.User = url.UserPassword("user", "password")
	endpoint.RawQuery = "token=url-secret"
	resource := json.RawMessage(`{"resourceType":"Subscription","id":"sub-1","channel":{"type":"rest-hook","endpoint":"https://subuser:resource-endpoint-secret@sub.example/hook?api_key=resource-query-secret#frag","header":["Authorization: Bearer header-secret"]}}`)
	lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(restHookChannel(endpoint.String(), "", []string{"Authorization: Bearer channel-auth-secret"}))}}
	path := filepath.Join(t.TempDir(), "audit.log")
	opts := testOptions()
	opts.AuditPath = path
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	d := newTestDelivererWithLogger(t, lookup, server.Client(), opts, log)
	job := deliveryJob(subscription.OpUpdate, resource)
	job.ResourceType = "Subscription"
	job.ID = "sub-1"
	if err := d.Handle(context.Background(), message(job)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"header-secret", "channel-auth-secret", "password", "url-secret", "resource-endpoint-secret", "resource-query-secret"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("audit contains %q: %s", secret, data)
		}
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs contain %q: %s", secret, logs.String())
		}
	}
	records := readAuditRecords(t, path)
	var auditedResource map[string]any
	if err := json.Unmarshal(records[0].Job.Resource, &auditedResource); err != nil {
		t.Fatal(err)
	}
	channel := auditedResource["channel"].(map[string]any)
	if !reflect.DeepEqual(channel["header"], []any{"[redacted]"}) {
		t.Fatalf("audited channel = %+v", channel)
	}
	if channel["endpoint"] != "https://sub.example/hook" {
		t.Fatalf("audited channel.endpoint = %q, want https://sub.example/hook", channel["endpoint"])
	}
}

func TestMalformedRedirectIsTerminalWithoutLeakingLocation(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Location", "http://user:loc-secret@evil.example/bad%ZZ?token=loc-leak")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{
		"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil)),
	}}
	opts := testOptions()
	opts.AuditPath = path
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	d := newTestDelivererWithLogger(t, lookup, server.Client(), opts, log)
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || lookup.calls != 1 {
		t.Fatalf("HTTP calls = %d, lookups = %d; want 1 each", calls, lookup.calls)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || records[0].Attempts != 1 || records[0].LastStatus != http.StatusFound {
		t.Fatalf("audit records = %+v", records)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"loc-secret", "loc-leak", "bad%ZZ"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("audit contains %q: %s", secret, data)
		}
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs contain %q: %s", secret, logs.String())
		}
	}
}

func TestTransportErrorDoesNotLeakRawURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	lookup := &fakeLookup{subs: map[string]map[string]any{
		"tenant-1/sub-1": activeSub(restHookChannel("http://receiver.example/hook", "", nil)),
	}}
	opts := testOptions()
	opts.MaxRetries = 0
	opts.AuditPath = path
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	d := newTestDelivererWithLogger(t, lookup, nil, opts, log)
	d.client = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("upstream error for https://user:transport-secret@receiver.example/hook?token=url-leak")
		}),
	}
	if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
		t.Fatal(err)
	}
	records := readAuditRecords(t, path)
	if len(records) != 1 || records[0].LastError != "delivery: transport error" {
		t.Fatalf("audit records = %+v", records)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"transport-secret", "url-leak"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("audit contains %q: %s", secret, data)
		}
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs contain %q: %s", secret, logs.String())
		}
	}
}

func TestPayloadPreservesEscapedBasePath(t *testing.T) {
	for _, tc := range []struct {
		name         string
		basePath     string
		resourceType string
		id           string
		wantURI      string
	}{
		{"escaped slash in base", "/fhir/a%2Fb", "Patient", "p1", "/fhir/a%2Fb/Patient/p1"},
		{"escaped slash with trailing slash", "/fhir/a%2Fb/", "Patient", "p1", "/fhir/a%2Fb/Patient/p1"},
		{"trailing escaped slash and slash in id", "/fhir/a%2F", "Patient", "p/1", "/fhir/a%2F/Patient/p%2F1"},
		{"escaped base with query", "/fhir/a%2Fb?k=v", "Patient", "p1", "/fhir/a%2Fb/Patient/p1?k=v"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotURI string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotURI = r.URL.RequestURI()
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			lookup := &fakeLookup{subs: map[string]map[string]any{
				"tenant-1/sub-1": activeSub(restHookChannel(server.URL+tc.basePath, "application/fhir+json", nil)),
			}}
			d := newTestDeliverer(t, lookup, server.Client(), testOptions())
			job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{"resourceType":"Patient","id":"p1"}`))
			job.ResourceType = tc.resourceType
			job.ID = tc.id
			if err := d.Handle(context.Background(), message(job)); err != nil {
				t.Fatal(err)
			}
			if gotURI != tc.wantURI {
				t.Fatalf("RequestURI = %q, want %q", gotURI, tc.wantURI)
			}
		})
	}
}

func TestInvalidEndpointPortIsTerminal(t *testing.T) {
	for _, endpoint := range []string{
		"http://receiver.example:70000/hook",
		"http://receiver.example:0/hook",
		"http://receiver.example:99999999999999999999/hook",
	} {
		t.Run(endpoint, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.log")
			lookup := &fakeLookup{subs: map[string]map[string]any{
				"tenant-1/sub-1": activeSub(restHookChannel(endpoint, "", nil)),
			}}
			opts := testOptions()
			opts.AuditPath = path
			d := newTestDeliverer(t, lookup, nil, opts)
			dials := 0
			d.policy.dialIP = func(context.Context, string, string) (net.Conn, error) {
				dials++
				return nil, errors.New("unexpected dial")
			}
			if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
				t.Fatal(err)
			}
			if lookup.calls != 1 || dials != 0 {
				t.Fatalf("lookups = %d, dials = %d; want 1 and 0", lookup.calls, dials)
			}
			records := readAuditRecords(t, path)
			if len(records) != 1 || records[0].Attempts != 1 || !strings.Contains(records[0].LastError, "invalid endpoint port") {
				t.Fatalf("audit records = %+v", records)
			}
		})
	}
}

func TestRetryAfterZeroRetriesImmediatelyBoundedByMaxRetries(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(status)
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "audit.log")
			lookup := &fakeLookup{subs: map[string]map[string]any{
				"tenant-1/sub-1": activeSub(restHookChannel(server.URL, "", nil)),
			}}
			opts := testOptions()
			opts.MaxRetries = 2
			opts.InitialDelay = 5 * time.Second
			opts.AuditPath = path
			d := newTestDeliverer(t, lookup, server.Client(), opts)
			var sleeps []time.Duration
			d.sleep = func(_ context.Context, delay time.Duration) error {
				sleeps = append(sleeps, delay)
				return nil
			}
			if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
				t.Fatal(err)
			}
			if calls != 3 {
				t.Fatalf("calls = %d, want 3", calls)
			}
			if want := []time.Duration{0, 0}; !reflect.DeepEqual(sleeps, want) {
				t.Fatalf("sleeps = %v, want %v", sleeps, want)
			}
			records := readAuditRecords(t, path)
			if len(records) != 1 || records[0].Attempts != 3 {
				t.Fatalf("audit records = %+v", records)
			}
		})
	}
}

func TestEndpointUserinfoBasicAuth(t *testing.T) {
	t.Run("userinfo sets Basic auth", func(t *testing.T) {
		var gotAuth []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = append([]string{}, r.Header.Values("Authorization")...)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		endpoint, err := url.Parse(server.URL + "/hook")
		if err != nil {
			t.Fatal(err)
		}
		endpoint.User = url.UserPassword("user", "pass")
		channel := restHookChannel(endpoint.String(), "", nil)
		lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(channel)}}
		d := newTestDeliverer(t, lookup, server.Client(), testOptions())

		job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`))
		req, err := d.request(context.Background(), &job, channel)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if req.URL.User != nil {
			t.Fatalf("req.URL.User = %v, want nil", req.URL.User)
		}
		if err := d.Handle(context.Background(), message(job)); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if want := []string{"Basic dXNlcjpwYXNz"}; !reflect.DeepEqual(gotAuth, want) {
			t.Fatalf("Authorization = %q, want %q", gotAuth, want)
		}
	})

	t.Run("channel header Authorization wins", func(t *testing.T) {
		var gotAuth []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = append([]string{}, r.Header.Values("Authorization")...)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		endpoint, err := url.Parse(server.URL + "/hook")
		if err != nil {
			t.Fatal(err)
		}
		endpoint.User = url.UserPassword("user", "pass")
		channel := restHookChannel(endpoint.String(), "", []string{"authorization: Bearer explicit-token"})
		lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(channel)}}
		d := newTestDeliverer(t, lookup, server.Client(), testOptions())

		if err := d.Handle(context.Background(), message(deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`)))); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if want := []string{"Bearer explicit-token"}; !reflect.DeepEqual(gotAuth, want) {
			t.Fatalf("Authorization = %q, want %q", gotAuth, want)
		}
	})

	t.Run("userinfo variants", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			userinfo string
			wantUser string
			wantPass string
		}{
			{"username only", "user", "user", ""},
			{"password only", ":pass", "", "pass"},
			{"percent-encoded", "user%40org:p%3Ass%201", "user@org", "p:ss 1"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotUser, gotPass string
				var gotOK bool
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotUser, gotPass, gotOK = r.BasicAuth()
					w.WriteHeader(http.StatusNoContent)
				}))
				defer server.Close()

				parsed, err := url.Parse(server.URL)
				if err != nil {
					t.Fatal(err)
				}
				rawEndpoint := parsed.Scheme + "://" + tc.userinfo + "@" + parsed.Host + "/hook"
				channel := restHookChannel(rawEndpoint, "", nil)
				lookup := &fakeLookup{subs: map[string]map[string]any{"tenant-1/sub-1": activeSub(channel)}}
				d := newTestDeliverer(t, lookup, server.Client(), testOptions())

				job := deliveryJob(subscription.OpUpdate, json.RawMessage(`{}`))
				req, err := d.request(context.Background(), &job, channel)
				if err != nil {
					t.Fatalf("request: %v", err)
				}
				if req.URL.User != nil {
					t.Fatalf("req.URL.User = %v, want nil", req.URL.User)
				}
				if sanitized := sanitizeURL(rawEndpoint); strings.Contains(sanitized, "@") {
					t.Fatalf("sanitizeURL(%q) = %q still contains userinfo", rawEndpoint, sanitized)
				}
				if err := d.Handle(context.Background(), message(job)); err != nil {
					t.Fatalf("Handle: %v", err)
				}
				if !gotOK || gotUser != tc.wantUser || gotPass != tc.wantPass {
					t.Fatalf("BasicAuth = (%q, %q, %v), want (%q, %q, true)", gotUser, gotPass, gotOK, tc.wantUser, tc.wantPass)
				}
			})
		}
	})
}

func TestValidateChannel(t *testing.T) {
	channel := func(k string, v any) map[string]any {
		c := map[string]any{"type": "rest-hook", "endpoint": "https://example.org/hook", "payload": "application/fhir+json"}
		c[k] = v
		return c
	}
	for name, tc := range map[string]struct {
		channel map[string]any
		ok      bool
	}{
		"json payload":     {channel("payload", "application/fhir+json; charset=utf-8"), true},
		"no payload":       {channel("payload", ""), true},
		"header":           {channel("header", []any{"Authorization: Bearer x"}), true},
		"missing channel":  {nil, false},
		"email":            {channel("type", "email"), false},
		"no endpoint":      {channel("endpoint", ""), false},
		"mailto endpoint":  {channel("endpoint", "mailto:a@example.org"), false},
		"bad port":         {channel("endpoint", "https://example.org:0/hook"), false},
		"xml payload":      {channel("payload", "application/fhir+xml"), false},
		"forbidden header": {channel("header", []any{"Host: other"}), false},
	} {
		if err := ValidateChannel(tc.channel); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok = %v", name, err, tc.ok)
		}
	}
}
