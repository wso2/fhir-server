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
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/subscription/treecache"
)

func testRegistry() *searchparam.Registry {
	r := searchparam.NewRegistry()
	r.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "status", ParamType: "token", FHIRPath: "Observation.status"})
	r.Upsert(searchparam.Definition{ResourceType: "Observation", ParamName: "code", ParamType: "token", FHIRPath: "Observation.code"})
	return r
}

func testTree(t *testing.T, reg *searchparam.Registry, subs map[string]string) *subscription.Tree {
	t.Helper()
	tree := subscription.New("Observation")
	for id, criteria := range subs {
		c, err := subscription.ParseCriteria(criteria, reg)
		if err != nil {
			t.Fatalf("parse criteria %q: %v", criteria, err)
		}
		tree.Put(id, c)
	}
	return tree
}

const matchingCriteria = "Observation?code=http://loinc.org|1975-2&status=final"

var obsResource = json.RawMessage(`{"resourceType":"Observation","id":"obs-1","status":"final","code":{"coding":[{"system":"http://loinc.org","code":"1975-2"}]}}`)

func testEvent(op subscription.Op) subscription.MatchEvent {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return subscription.MatchEvent{
		Tenant: "t1", ResourceType: "Observation", ID: "obs-1", VersionID: 3,
		Op: op, Resource: obsResource, LastUpdated: now, PublishedAt: now,
	}
}

func eventMessage(t *testing.T, ev subscription.MatchEvent) broker.Message {
	t.Helper()
	value, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return broker.Message{Topic: "matching", Key: ev.Tenant, Value: value, Partition: 1, Offset: 2}
}

type fakeCache struct {
	tree *subscription.Tree
	ok   bool
	err  error
}

func (c *fakeCache) Get(context.Context, string, string) (*subscription.Tree, int64, bool, error) {
	return c.tree, 7, c.ok, c.err
}

type publishedJob struct {
	topic string
	key   string
	job   subscription.DeliveryJob
}

type fakePublisher struct {
	mu        sync.Mutex
	published []publishedJob
	failOn    int
	err       error
}

func (p *fakePublisher) Publish(_ context.Context, topic, key string, value []byte, _ map[string]string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil && (p.failOn == 0 || len(p.published)+1 == p.failOn) {
		return p.err
	}
	var job subscription.DeliveryJob
	if err := json.Unmarshal(value, &job); err != nil {
		return err
	}
	p.published = append(p.published, publishedJob{topic, key, job})
	return nil
}

func (p *fakePublisher) jobs() []publishedJob {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]publishedJob(nil), p.published...)
}

type fakeFallback struct {
	calls   [][]string
	matched []string
	err     error
}

func (f *fakeFallback) Check(_ context.Context, ids []string) ([]string, error) {
	f.calls = append(f.calls, ids)
	return f.matched, f.err
}

func newTestMatcher(cfg MatcherConfig) *Matcher {
	if cfg.Topic == "" {
		cfg.Topic = "delivery"
	}
	if cfg.Extractor == nil {
		cfg.Extractor = index.New(testRegistry())
	}
	return NewMatcher(cfg)
}

func TestMatcherPublishesSortedJobs(t *testing.T) {
	reg := testRegistry()
	pub := &fakePublisher{}
	m := newTestMatcher(MatcherConfig{
		Publisher: pub,
		Cache:     &fakeCache{tree: testTree(t, reg, map[string]string{"s-b": matchingCriteria, "s-a": matchingCriteria}), ok: true},
	})
	ev := testEvent(subscription.OpCreate)
	if err := m.Handle(context.Background(), eventMessage(t, ev)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	jobs := pub.jobs()
	if len(jobs) != 2 {
		t.Fatalf("published %d jobs, want 2", len(jobs))
	}
	for i, wantID := range []string{"s-a", "s-b"} {
		got := jobs[i]
		if got.topic != "delivery" || got.key != "t1/Observation" {
			t.Fatalf("job %d routed to %q key %q", i, got.topic, got.key)
		}
		j := got.job
		if j.SubscriptionID != wantID || j.Tenant != ev.Tenant || j.ResourceType != ev.ResourceType ||
			j.ID != ev.ID || j.VersionID != ev.VersionID || j.Op != ev.Op ||
			string(j.Resource) != string(ev.Resource) || !j.LastUpdated.Equal(ev.LastUpdated) || !j.PublishedAt.Equal(ev.PublishedAt) {
			t.Fatalf("job %d fields not copied from event: %+v", i, j)
		}
		if j.MatchedAt.IsZero() {
			t.Fatalf("job %d has no MatchedAt", i)
		}
	}
}

func TestMatcherNoMatchAcksWithoutPublish(t *testing.T) {
	reg := testRegistry()
	pub := &fakePublisher{}
	m := newTestMatcher(MatcherConfig{
		Publisher: pub,
		Cache:     &fakeCache{tree: testTree(t, reg, map[string]string{"s-a": matchingCriteria}), ok: true},
	})
	ev := testEvent(subscription.OpCreate)
	ev.Resource = json.RawMessage(`{"resourceType":"Observation","id":"obs-1","status":"final","code":{"coding":[{"system":"http://loinc.org","code":"other"}]}}`)
	if err := m.Handle(context.Background(), eventMessage(t, ev)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(pub.jobs()) != 0 {
		t.Fatalf("published %+v for a non-matching event", pub.jobs())
	}
}

func TestMatcherSkips(t *testing.T) {
	reg := testRegistry()
	for _, tc := range []struct {
		name   string
		cfg    MatcherConfig
		ev     subscription.MatchEvent
		reason string
	}{
		{
			name:   "no tree",
			cfg:    MatcherConfig{Cache: &fakeCache{}},
			ev:     testEvent(subscription.OpCreate),
			reason: "no-tree",
		},
		{
			name:   "delete disabled",
			cfg:    MatcherConfig{Cache: &fakeCache{tree: testTree(t, reg, map[string]string{"s-a": matchingCriteria}), ok: true}},
			ev:     testEvent(subscription.OpDelete),
			reason: "delete-disabled",
		},
		{
			name:   "invalid event",
			cfg:    MatcherConfig{Cache: &fakeCache{}},
			ev:     subscription.MatchEvent{ResourceType: "Observation"},
			reason: "invalid",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub := &fakePublisher{}
			tc.cfg.Publisher = pub
			m := newTestMatcher(tc.cfg)
			before := testutil.ToFloat64(skippedTotal.WithLabelValues(tc.reason))
			if err := m.Handle(context.Background(), eventMessage(t, tc.ev)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(pub.jobs()) != 0 {
				t.Fatalf("published %+v for a skipped event", pub.jobs())
			}
			if got := testutil.ToFloat64(skippedTotal.WithLabelValues(tc.reason)); got != before+1 {
				t.Fatalf("skip counter %s = %v, want %v", tc.reason, got, before+1)
			}
		})
	}
}

func TestMatcherDeleteWhenEnabled(t *testing.T) {
	reg := testRegistry()
	pub := &fakePublisher{}
	m := newTestMatcher(MatcherConfig{
		Publisher:           pub,
		Cache:               &fakeCache{tree: testTree(t, reg, map[string]string{"s-a": matchingCriteria}), ok: true},
		DeleteNotifications: true,
	})
	if err := m.Handle(context.Background(), eventMessage(t, testEvent(subscription.OpDelete))); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	jobs := pub.jobs()
	if len(jobs) != 1 || jobs[0].job.Op != subscription.OpDelete {
		t.Fatalf("delete event jobs = %+v", jobs)
	}
}

func TestMatcherPoisonEventsAcked(t *testing.T) {
	reg := testRegistry()
	pub := &fakePublisher{}
	m := newTestMatcher(MatcherConfig{
		Publisher: pub,
		Cache:     &fakeCache{tree: testTree(t, reg, map[string]string{"s-a": matchingCriteria}), ok: true},
	})
	for _, tc := range []struct {
		name   string
		msg    broker.Message
		reason string
	}{
		{"undecodable value", broker.Message{Value: []byte("{")}, "decode"},
		{"non-object resource", func() broker.Message {
			ev := testEvent(subscription.OpCreate)
			ev.Resource = json.RawMessage(`"not-an-object"`)
			return eventMessage(t, ev)
		}(), "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := testutil.ToFloat64(skippedTotal.WithLabelValues(tc.reason))
			if err := m.Handle(context.Background(), tc.msg); err != nil {
				t.Fatalf("poison event must be acked, got %v", err)
			}
			if got := testutil.ToFloat64(skippedTotal.WithLabelValues(tc.reason)); got != before+1 {
				t.Fatalf("skip counter %s = %v, want %v", tc.reason, got, before+1)
			}
		})
	}
	if len(pub.jobs()) != 0 {
		t.Fatalf("poison events published %+v", pub.jobs())
	}
}

type countingCache struct {
	calls int
	inner TreeCache
}

func (c *countingCache) Get(ctx context.Context, tenant, resourceType string) (*subscription.Tree, int64, bool, error) {
	c.calls++
	return c.inner.Get(ctx, tenant, resourceType)
}

func TestMatcherPoisonEnvelopeSkipsBeforeCacheAndWarns(t *testing.T) {
	reg := testRegistry()
	for _, tc := range []struct {
		name   string
		mutate func(*subscription.MatchEvent)
	}{
		{"invalid nonempty tenant", func(ev *subscription.MatchEvent) { ev.Tenant = "bad/tenant" }},
		{"invalid resource type syntax", func(ev *subscription.MatchEvent) { ev.ResourceType = "bad/type" }},
		{"empty id", func(ev *subscription.MatchEvent) { ev.ID = "" }},
		{"unknown op", func(ev *subscription.MatchEvent) { ev.Op = "patch" }},
		{"null resource", func(ev *subscription.MatchEvent) { ev.Resource = json.RawMessage("null") }},
		{"missing resource", func(ev *subscription.MatchEvent) { ev.Resource = nil }},
		{"array resource", func(ev *subscription.MatchEvent) { ev.Resource = json.RawMessage("[]") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			cache := &countingCache{inner: treecache.New(nil)}
			pub := &fakePublisher{}
			m := newTestMatcher(MatcherConfig{
				Publisher: pub,
				Cache:     cache,
				Extractor: index.New(reg),
				Logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
			})
			ev := testEvent(subscription.OpCreate)
			tc.mutate(&ev)
			before := testutil.ToFloat64(skippedTotal.WithLabelValues("invalid"))
			if err := m.Handle(context.Background(), eventMessage(t, ev)); err != nil {
				t.Fatalf("poison envelope must be acked, got %v", err)
			}
			if cache.calls != 0 {
				t.Fatalf("cache.Get called %d times, want 0", cache.calls)
			}
			if got := testutil.ToFloat64(skippedTotal.WithLabelValues("invalid")); got != before+1 {
				t.Fatalf("skip counter invalid = %v, want %v", got, before+1)
			}
			if !strings.Contains(logs.String(), "level=WARN") {
				t.Fatalf("expected WARN log for invalid envelope, got %q", logs.String())
			}
			if len(pub.jobs()) != 0 {
				t.Fatalf("published jobs for invalid envelope: %+v", pub.jobs())
			}
		})
	}
}

func TestMatcherAcceptsTypeNotYetInRegistry(t *testing.T) {
	reg := testRegistry() // knows Observation only, simulating a restarting pod before IG load
	cache := &countingCache{inner: &fakeCache{}}
	pub := &fakePublisher{}
	m := newTestMatcher(MatcherConfig{
		Publisher: pub,
		Cache:     cache,
		Extractor: index.New(reg),
	})
	ev := testEvent(subscription.OpCreate)
	ev.ResourceType = "CustomIGResource"
	ev.Resource = json.RawMessage(`{"resourceType":"CustomIGResource","id":"ig-1"}`)

	beforeInvalid := testutil.ToFloat64(skippedTotal.WithLabelValues("invalid"))
	beforeNoTree := testutil.ToFloat64(skippedTotal.WithLabelValues("no-tree"))
	if err := m.Handle(context.Background(), eventMessage(t, ev)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if cache.calls != 1 {
		t.Fatalf("cache.Get called %d times, want 1", cache.calls)
	}
	if got := testutil.ToFloat64(skippedTotal.WithLabelValues("invalid")); got != beforeInvalid {
		t.Fatalf("skip counter invalid = %v, want unchanged %v", got, beforeInvalid)
	}
	if got := testutil.ToFloat64(skippedTotal.WithLabelValues("no-tree")); got != beforeNoTree+1 {
		t.Fatalf("skip counter no-tree = %v, want %v", got, beforeNoTree+1)
	}
}

func TestMatcherTransientErrorsRedeliver(t *testing.T) {
	reg := testRegistry()
	tree := testTree(t, reg, map[string]string{"s-a": matchingCriteria, "s-b": matchingCriteria})
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		cfg  MatcherConfig
	}{
		{"cache", MatcherConfig{Cache: &fakeCache{err: boom}}},
		{"publish", MatcherConfig{
			Cache:     &fakeCache{tree: tree, ok: true},
			Publisher: &fakePublisher{err: boom, failOn: 2},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cfg.Publisher == nil {
				tc.cfg.Publisher = &fakePublisher{}
			}
			m := newTestMatcher(tc.cfg)
			if err := m.Handle(context.Background(), eventMessage(t, testEvent(subscription.OpCreate))); !errors.Is(err, boom) {
				t.Fatalf("Handle error = %v, want wrapped boom", err)
			}
		})
	}
	pub := &fakePublisher{err: boom, failOn: 2}
	m := newTestMatcher(MatcherConfig{Publisher: pub, Cache: &fakeCache{tree: tree, ok: true}})
	if err := m.Handle(context.Background(), eventMessage(t, testEvent(subscription.OpCreate))); err == nil {
		t.Fatal("expected publish failure")
	}
	if len(pub.jobs()) != 1 {
		t.Fatalf("first job must stay published before the failure, got %d", len(pub.jobs()))
	}
}

func TestMatcherFallback(t *testing.T) {
	reg := testRegistry()
	fb := &fakeFallback{matched: []string{"s-fb"}}
	pub := &fakePublisher{}
	m := newTestMatcher(MatcherConfig{
		Publisher: pub,
		Cache:     &fakeCache{tree: testTree(t, reg, map[string]string{"s-fb": "Observation?_text=hello"}), ok: true},
		Fallback:  func(subscription.MatchEvent) subscription.Fallback { return fb },
	})
	before := testutil.ToFloat64(fallbackCallsTotal)
	if err := m.Handle(context.Background(), eventMessage(t, testEvent(subscription.OpCreate))); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(fb.calls) != 1 || len(fb.calls[0]) != 1 || fb.calls[0][0] != "s-fb" {
		t.Fatalf("fallback calls = %+v", fb.calls)
	}
	if got := testutil.ToFloat64(fallbackCallsTotal); got != before+1 {
		t.Fatalf("fallback counter = %v, want %v", got, before+1)
	}
	jobs := pub.jobs()
	if len(jobs) != 1 || jobs[0].job.SubscriptionID != "s-fb" {
		t.Fatalf("fallback jobs = %+v", jobs)
	}

	fbErr := &fakeFallback{err: errors.New("db down")}
	m = newTestMatcher(MatcherConfig{
		Publisher: &fakePublisher{},
		Cache:     &fakeCache{tree: testTree(t, reg, map[string]string{"s-fb": "Observation?_text=hello"}), ok: true},
		Fallback:  func(subscription.MatchEvent) subscription.Fallback { return fbErr },
	})
	if err := m.Handle(context.Background(), eventMessage(t, testEvent(subscription.OpCreate))); err == nil {
		t.Fatal("fallback error must redeliver the event")
	}
}

func TestMatcherMetricsHaveFHIRPrefix(t *testing.T) {
	_ = skippedTotal.WithLabelValues("invalid")
	reg := testRegistry()
	m := newTestMatcher(MatcherConfig{
		Publisher: &fakePublisher{},
		Cache:     &fakeCache{tree: testTree(t, reg, map[string]string{"s-a": matchingCriteria}), ok: true},
	})
	if err := m.Handle(context.Background(), eventMessage(t, testEvent(subscription.OpCreate))); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	found := make(map[string]bool)
	for _, f := range families {
		found[f.GetName()] = true
	}
	for _, name := range []string{
		"fhir_subscription_matching_events_total",
		"fhir_subscription_matching_matches_per_event",
		"fhir_subscription_matching_duration_seconds",
		"fhir_subscription_matching_fallback_calls_total",
		"fhir_subscription_matching_skipped_total",
	} {
		if !found[name] {
			t.Fatalf("missing metric %q", name)
		}
	}
}

func TestMatcherGivesUpAfterMaxRetries(t *testing.T) {
	reg := testRegistry()
	m := newTestMatcher(MatcherConfig{
		Publisher:  &fakePublisher{err: errors.New("message too large")},
		Cache:      &fakeCache{tree: testTree(t, reg, map[string]string{"a": matchingCriteria}), ok: true},
		Extractor:  index.New(reg),
		MaxRetries: 2,
	})
	before := testutil.ToFloat64(skippedTotal.WithLabelValues("retries-exhausted"))
	msg := eventMessage(t, testEvent(subscription.OpCreate))
	attempts := 0
	err := broker.HandleWithRetry(t.Context(), nil, func(ctx context.Context, msg broker.Message) error {
		attempts++
		return m.Handle(ctx, msg)
	}, msg)
	if err != nil || attempts != 3 {
		t.Fatalf("err = %v after %d attempts, want nil after 3", err, attempts)
	}
	if got := testutil.ToFloat64(skippedTotal.WithLabelValues("retries-exhausted")) - before; got != 1 {
		t.Errorf("retries-exhausted delta = %v, want 1", got)
	}

	// Cancellation on the last attempt must leave the event for redelivery.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	msg.Attempt = 3
	if err := m.Handle(ctx, msg); err == nil {
		t.Error("a canceled attempt was acknowledged")
	}
}
