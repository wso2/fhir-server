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

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/broker/kafka"
	"github.com/wso2/fhir-server/internal/config"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/testutil"
)

func TestSubscriptionPublishKafka(t *testing.T) {
	const (
		topic      = "fhir.subscriptions.matching"
		partitions = 6
		tenantA    = "tenant-a"
		tenantB    = "tenant-b"
		id         = "p1"
	)
	addrs := testutil.MustKafka(t, partitions, topic)
	kafkaBroker, err := kafka.New(config.KafkaConfig{Brokers: addrs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kafkaBroker.Close() })

	pool := testutil.MustSeededDB(t)
	s := store.New(pool, testutil.MustRegistry(t, pool), store.WithSubscriptionPublisher(kafkaBroker, topic, true))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctxA, ctxB := tenant.WithTenant(ctx, tenantA), tenant.WithTenant(ctx, tenantB)
	firstPartition := broker.Murmur2Partition([]byte(tenantA), partitions)
	secondPartition := broker.Murmur2Partition([]byte(tenantB), partitions)
	if firstPartition == secondPartition {
		t.Fatal("fixtures must use distinct Kafka partitions")
	}
	for _, scoped := range []context.Context{ctxA, ctxB} {
		if _, err := s.Create(scoped, "Subscription", newSubscription("active", "Patient?active=true")); err != nil {
			t.Fatal(err)
		}
		subscriptionCreatePatient(t, s, scoped, id)
	}
	subscriptionCreatePatient(t, s, ctx, "no-tree")
	if _, err := s.ExecuteBundle(ctxA, "transaction", "", []store.BundleEntryRequest{
		{Method: "PUT", URL: "Patient/" + id, Resource: map[string]any{"active": false}},
		{Method: "PATCH", URL: "Patient/" + id, Resource: map[string]any{"active": true}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecuteBundle(ctxA, "transaction", "", []store.BundleEntryRequest{
		{Method: "POST", URL: "Patient", Resource: map[string]any{"id": "rolled-back", "active": true}},
		{Method: "GET", URL: "Patient/missing"},
	}); err == nil {
		t.Fatal("expected failed Bundle to roll back")
	}
	batch, err := s.ExecuteBundle(ctxA, "batch", "", []store.BundleEntryRequest{
		{Method: "DELETE", URL: "Patient/" + id},
		{Method: "DELETE", URL: "Patient/" + id},
	})
	if err != nil || len(batch) != 2 || batch[0].Status != "204 No Content" || batch[1].Status != "204 No Content" {
		t.Fatalf("delete batch failed: %+v, %v", batch, err)
	}

	type receivedEvent struct {
		record broker.Message
		event  subscription.MatchEvent
	}
	var attempts atomic.Int32
	release := make(chan struct{})
	retried := make(chan struct{})
	received := make(chan receivedEvent, 8)
	group := uuid.NewString()
	done := make(chan error, 1)
	consumeCtx, stopConsumer := context.WithCancel(ctx)
	defer stopConsumer()
	go func() {
		done <- kafkaBroker.Consume(consumeCtx, topic, group, func(ctx context.Context, msg broker.Message) error {
			var evt subscription.MatchEvent
			if err := json.Unmarshal(msg.Value, &evt); err != nil {
				t.Error(err)
				return err
			}
			if evt.Tenant == tenantA && evt.VersionID == 1 {
				if attempts.Add(1) == 2 {
					close(retried)
				}
				select {
				case <-release:
				default:
					return errors.New("retry first record until the other partition is processed")
				}
			}
			select {
			case received <- receivedEvent{msg, evt}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()

	ops := []subscription.Op{subscription.OpCreate, subscription.OpUpdate, subscription.OpUpdate, subscription.OpDelete}
	versions := make(map[string]int64)
	var lastLiveUpdate time.Time
	for count := 0; count < len(ops)+1; count++ {
		select {
		case got := <-received:
			e := got.event
			if count == 0 {
				if e.Tenant != tenantB {
					t.Fatalf("expected the unblocked tenant first, got %q", e.Tenant)
				}
				select {
				case <-retried:
					close(release)
				case unexpected := <-received:
					t.Fatalf("received %+v while tenant A's first record was blocked", unexpected.event)
				case <-ctx.Done():
					t.Fatal("timed out waiting for tenant A's first record to retry")
				}
			}
			versions[e.Tenant]++
			wantPartition := broker.Murmur2Partition([]byte(e.Tenant), partitions)
			if e.ID != id || e.ResourceType != "Patient" || e.VersionID != versions[e.Tenant] ||
				got.record.Key != e.Tenant || got.record.Partition != wantPartition ||
				got.record.Offset != e.VersionID-1 || e.PublishedAt.Before(e.LastUpdated) {
				t.Fatalf("unexpected event or Kafka record: %+v, %+v", e, got.record)
			}
			if want := ops[e.VersionID-1]; e.Op != want {
				t.Fatalf("operation = %s, want %s", e.Op, want)
			}
			if e.Tenant == tenantA && e.VersionID == 3 {
				lastLiveUpdate = e.LastUpdated.Truncate(time.Microsecond)
			}
			if e.Op == subscription.OpDelete {
				if !e.LastUpdated.Equal(lastLiveUpdate) {
					t.Fatalf("delete event LastUpdated = %s, want prior version timestamp %s", e.LastUpdated, lastLiveUpdate)
				}
				var resource struct {
					Active bool
					Meta   struct{ VersionID string }
				}
				if err := json.Unmarshal(e.Resource, &resource); err != nil || !resource.Active || resource.Meta.VersionID != "3" {
					t.Fatalf("expected pre-delete version 3: %s (%v)", e.Resource, err)
				}
			}
		case err := <-done:
			t.Fatalf("consumer stopped after %d records: %v", count, err)
		case <-ctx.Done():
			t.Fatalf("timed out after %d records: %v", count, ctx.Err())
		}
	}
	if versions[tenantA] != 4 || versions[tenantB] != 1 || attempts.Load() < 2 {
		t.Fatalf("got versions %v and %d delivery attempts for tenant A's first record", versions, attempts.Load())
	}
	admin, err := kgo.NewClient(kgo.SeedBrokers(addrs...))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	endOffsets := kmsg.NewPtrListOffsetsRequest()
	offsets := kmsg.NewListOffsetsRequestTopic()
	offsets.Topic = topic
	for i := range int32(partitions) {
		p := kmsg.NewListOffsetsRequestTopicPartition()
		p.Partition, p.Timestamp = i, -1
		offsets.Partitions = append(offsets.Partitions, p)
	}
	endOffsets.Topics = []kmsg.ListOffsetsRequestTopic{offsets}
	reply, err := endOffsets.RequestWith(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.Topics) != 1 || len(reply.Topics[0].Partitions) != partitions {
		t.Fatalf("incomplete offsets: %+v", reply.Topics)
	}
	for _, p := range reply.Topics[0].Partitions {
		want := map[int32]int64{firstPartition: 4, secondPartition: 1}[p.Partition]
		if p.ErrorCode != 0 || p.Offset != want {
			t.Fatalf("partition %d end offset = %d, want %d (error %d)", p.Partition, p.Offset, want, p.ErrorCode)
		}
	}
	stopConsumer()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("consumer stop: %v", err)
	}

	subscriptionCreatePatient(t, s, ctxA, "after-rejoin")
	if err := kafkaBroker.Consume(ctx, topic, group, func(_ context.Context, msg broker.Message) error {
		var event subscription.MatchEvent
		if err := json.Unmarshal(msg.Value, &event); err != nil {
			t.Error(err)
		}
		if event.ID != "after-rejoin" || msg.Offset != 4 {
			t.Errorf("rejoining the group replayed a handled record: id %s, offset %d", event.ID, msg.Offset)
		}
		cancel()
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("consumer rejoin: %v", err)
	}
}

type subscriptionPublishFunc func(context.Context, string, string, []byte, map[string]string) error

func (f subscriptionPublishFunc) Publish(ctx context.Context, topic, key string, body []byte, headers map[string]string) error {
	return f(ctx, topic, key, body, headers)
}

func TestSubscriptionPublishFailureAfterCommit(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	ctx := tenant.WithTenant(t.Context(), "tenant-a")
	registry := testutil.MustRegistry(t, pool)
	readStore := store.New(pool, registry, subscriptionsEnabled)
	if _, err := readStore.Create(ctx, "Subscription", newSubscription("active", "Patient?active=true")); err != nil {
		t.Fatal(err)
	}
	published := 0
	request, disconnect := context.WithCancel(ctx)
	defer disconnect()
	publisher := subscriptionPublishFunc(func(ctx context.Context, _, _ string, _ []byte, _ map[string]string) error {
		disconnect()
		published++
		d, ok := ctx.Deadline()
		if !ok || time.Until(d) > 2*time.Second || ctx.Err() != nil {
			t.Errorf("publish %d has deadline %v after disconnect: %v", published, d, ctx.Err())
		}
		if _, err := readStore.Read(ctx, "Patient", "p3"); err != nil {
			t.Errorf("publish ran before committed resource was visible: %v", err)
		}
		if published == 1 {
			return nil
		}
		return errors.New("broker unavailable")
	})
	s := store.New(pool, registry, store.WithSubscriptionPublisher(publisher, "matching", false))
	before := subscriptionPublishFailures(t)
	if _, err := s.ExecuteBundle(request, "transaction", "", []store.BundleEntryRequest{
		{Method: "POST", URL: "Patient", Resource: map[string]any{"id": "p1"}},
		{Method: "POST", URL: "Patient", Resource: map[string]any{"id": "p2"}},
		{Method: "POST", URL: "Patient", Resource: map[string]any{"id": "p3"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "Patient", "p1"); err != nil {
		t.Fatal(err)
	}
	if published != 2 || subscriptionPublishFailures(t) != before+2 {
		t.Fatalf("publish calls = %d, failure delta = %v", published, subscriptionPublishFailures(t)-before)
	}
}

// subscriptionsEnabled turns subscriptions on for stores whose events the test does not read.
var subscriptionsEnabled = store.WithSubscriptionPublisher(subscriptionPublishFunc(
	func(context.Context, string, string, []byte, map[string]string) error { return nil }), "matching", false)

// An outage must cost a batch one acknowledgement timeout, not one per entry.
func TestSubscriptionPublishBatchOutageWaitsOnce(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	ctx := tenant.WithTenant(t.Context(), "tenant-a")
	calls := 0
	s := store.New(pool, testutil.MustRegistry(t, pool), store.WithSubscriptionPublisher(subscriptionPublishFunc(
		func(ctx context.Context, _, _ string, _ []byte, _ map[string]string) error {
			calls++
			<-ctx.Done()
			return ctx.Err()
		}), "matching", false))
	if _, err := s.Create(ctx, "Subscription", newSubscription("active", "Patient?active=true")); err != nil {
		t.Fatal(err)
	}
	var entries []store.BundleEntryRequest
	for range 5 {
		entries = append(entries, store.BundleEntryRequest{Method: "POST", URL: "Patient", Resource: map[string]any{"active": true}})
	}
	before, start := subscriptionPublishFailures(t), time.Now()
	results, err := s.ExecuteBundle(ctx, "batch", "", entries)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range results {
		if !strings.HasPrefix(r.Status, "201") {
			t.Errorf("entry %d status = %s, want 201", i, r.Status)
		}
	}
	if took := time.Since(start); took > 4*time.Second || calls != 1 || subscriptionPublishFailures(t) != before+5 {
		t.Errorf("batch took %v with %d publish calls and %v counted failures, want about 2s, 1 and 5", took, calls, subscriptionPublishFailures(t)-before)
	}
}

func subscriptionCreatePatient(t *testing.T, s *store.Store, ctx context.Context, id string) {
	t.Helper()
	if _, err := s.Create(ctx, "Patient", map[string]any{"id": id, "active": true}); err != nil {
		t.Fatal(err)
	}
}

func subscriptionPublishFailures(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "fhir_subscription_publish_failures_total" {
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatal("missing subscription publish failure counter")
	return 0
}

func TestSubscriptionPublishBundleFiltering(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	var ids []string
	publisher := subscriptionPublishFunc(func(_ context.Context, _, _ string, body []byte, _ map[string]string) error {
		var event subscription.MatchEvent
		if err := json.Unmarshal(body, &event); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, event.Tenant+"/"+event.ResourceType+"/"+event.ID)
		return nil
	})
	s := store.New(pool, testutil.MustRegistry(t, pool), store.WithSubscriptionPublisher(publisher, "matching", false))
	ctx := tenant.WithTenant(t.Context(), "a")
	if _, err := s.Create(tenant.WithTenant(t.Context(), "b"), "Subscription", newSubscription("active", "Observation?status=final")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecuteBundle(ctx, "transaction", "", []store.BundleEntryRequest{
		{Method: "POST", URL: "Patient", Resource: map[string]any{"id": "p1"}},
		{Method: "POST", URL: "Observation", Resource: map[string]any{"id": "obs"}},
		{Method: "POST", URL: "Subscription", Resource: newSubscription("active", "Patient?active=true")},
	}); err != nil {
		t.Fatal(err)
	}
	batch, err := s.ExecuteBundle(ctx, "batch", "", []store.BundleEntryRequest{
		{Method: "POST", URL: "Patient", Resource: map[string]any{"id": "p2"}},
		{Method: "PATCH", URL: "Patient/missing", Resource: map[string]any{"active": true}},
		{Method: "POST", URL: "Patient", Resource: map[string]any{"id": "p3"}},
	})
	if err != nil || len(batch) != 3 || !strings.HasPrefix(batch[1].Status, "404") {
		t.Fatalf("unexpected batch: %+v, %v", batch, err)
	}
	if !slices.Equal(ids, []string{"a/Patient/p1", "a/Patient/p2", "a/Patient/p3"}) {
		t.Fatalf("published %v", ids)
	}
}
