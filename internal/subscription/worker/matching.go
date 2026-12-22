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
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
)

var resourceTypePattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,99}$`)

// Publisher writes delivery jobs to the broker; Publish returns once acked.
type Publisher interface {
	Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error
}

// TreeCache serves decoded matching trees per tenant and resource type.
type TreeCache interface {
	Get(ctx context.Context, tenant, resourceType string) (*subscription.Tree, int64, bool, error)
}

// MatcherConfig wires the matching stage. Fallback builds the DB fallback for
// one event (store.NewSubscriptionFallback); nil disables DB fallback.
type MatcherConfig struct {
	Publisher           Publisher
	Cache               TreeCache
	Extractor           *index.Extractor
	Fallback            func(subscription.MatchEvent) subscription.Fallback
	Topic               string
	DeleteNotifications bool
	MaxRetries          int // failed attempts retried before the event is skipped
	Logger              *slog.Logger
}

// Matcher is a broker.Handler for the matching topic: it evaluates each event
// against the tenant's tree and publishes one DeliveryJob per matched
// subscription, in sorted subscription ID order.
type Matcher struct {
	publisher           Publisher
	cache               TreeCache
	ext                 *index.Extractor
	fallback            func(subscription.MatchEvent) subscription.Fallback
	topic               string
	deleteNotifications bool
	maxRetries          int
	log                 *slog.Logger
}

func NewMatcher(cfg MatcherConfig) *Matcher {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Matcher{
		publisher:           cfg.Publisher,
		cache:               cfg.Cache,
		ext:                 cfg.Extractor,
		fallback:            cfg.Fallback,
		topic:               cfg.Topic,
		deleteNotifications: cfg.DeleteNotifications,
		maxRetries:          cfg.MaxRetries,
		log:                 log,
	}
}

// Handle processes one MatchEvent. It returns nil only after every delivery
// job is acked; an error is returned so the event is redelivered (at-least-once,
// duplicates acceptable) until MaxRetries is used up. Exhausted events and ones
// that can never succeed (undecodable value or invalid envelope) are logged,
// counted and acked so they cannot block the partition.
func (m *Matcher) Handle(ctx context.Context, msg broker.Message) error {
	err := m.handle(ctx, msg)
	if err == nil || ctx.Err() != nil || msg.Attempt <= m.maxRetries {
		return err
	}
	skippedTotal.WithLabelValues("retries-exhausted").Inc()
	eventsTotal.WithLabelValues("skipped").Inc()
	m.log.ErrorContext(ctx, "subscription matching gave up on event",
		"attempts", msg.Attempt, "tenant", msg.Key, "partition", msg.Partition, "offset", msg.Offset, "err", err)
	return nil
}

func (m *Matcher) handle(ctx context.Context, msg broker.Message) error {
	start := time.Now()
	var ev subscription.MatchEvent
	if err := json.Unmarshal(msg.Value, &ev); err != nil {
		m.skip(ctx, ev, "decode", msg, err)
		return nil
	}
	if err := validateEvent(ev); err != nil {
		m.skip(ctx, ev, "invalid", msg, err)
		return nil
	}
	if ev.Op == subscription.OpDelete && !m.deleteNotifications {
		m.skip(ctx, ev, "delete-disabled", msg, nil)
		return nil
	}

	tree, _, ok, err := m.cache.Get(ctx, ev.Tenant, ev.ResourceType)
	if err != nil {
		return m.fail(ctx, ev, msg, "tree lookup", err)
	}
	if !ok {
		m.skip(ctx, ev, "no-tree", msg, nil)
		return nil
	}

	values, err := subscription.ExtractEventValues(m.ext, ev)
	if err != nil {
		m.skip(ctx, ev, "extract", msg, err)
		return nil
	}
	ids, err := tree.Match(ctx, values, m.fallbackFor(ev))
	if err != nil {
		return m.fail(ctx, ev, msg, "match", err)
	}

	matchedAt := time.Now().UTC()
	for _, id := range ids {
		job := subscription.DeliveryJob{
			Tenant:         ev.Tenant,
			SubscriptionID: id,
			ResourceType:   ev.ResourceType,
			ID:             ev.ID,
			VersionID:      ev.VersionID,
			Op:             ev.Op,
			Resource:       ev.Resource,
			LastUpdated:    ev.LastUpdated,
			PublishedAt:    ev.PublishedAt,
			MatchedAt:      matchedAt,
		}
		value, err := json.Marshal(job)
		if err != nil {
			return m.fail(ctx, ev, msg, "encode job", err)
		}
		if err := m.publisher.Publish(ctx, m.topic, subscription.DeliveryKey(ev.Tenant, ev.ResourceType), value, nil); err != nil {
			return m.fail(ctx, ev, msg, "publish job", err)
		}
	}

	result := "empty"
	if len(ids) > 0 {
		result = "matched"
	}
	eventsTotal.WithLabelValues(result).Inc()
	matchesPerEvent.Observe(float64(len(ids)))
	matchSeconds.Observe(time.Since(start).Seconds())
	m.log.DebugContext(ctx, "subscription event matched",
		"tenant", ev.Tenant, "type", ev.ResourceType, "id", ev.ID,
		"version", ev.VersionID, "op", ev.Op, "matches", len(ids), "latency", time.Since(start))
	return nil
}

func validateEvent(ev subscription.MatchEvent) error {
	if !tenant.Valid(ev.Tenant) {
		return fmt.Errorf("invalid tenant %q", ev.Tenant)
	}
	if !resourceTypePattern.MatchString(ev.ResourceType) {
		return fmt.Errorf("invalid resource type %q", ev.ResourceType)
	}
	if ev.ID == "" {
		return errors.New("missing resource id")
	}
	switch ev.Op {
	case subscription.OpCreate, subscription.OpUpdate, subscription.OpDelete:
	default:
		return fmt.Errorf("unknown op %q", ev.Op)
	}
	trimmed := bytes.TrimSpace(ev.Resource)
	if len(trimmed) < 2 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return errors.New("resource must be a JSON object")
	}
	return nil
}

func (m *Matcher) fallbackFor(ev subscription.MatchEvent) subscription.Fallback {
	if m.fallback == nil {
		return nil
	}
	inner := m.fallback(ev)
	if inner == nil {
		return nil
	}
	return countingFallback{inner}
}

type countingFallback struct{ inner subscription.Fallback }

func (c countingFallback) Check(ctx context.Context, ids []string) ([]string, error) {
	fallbackCallsTotal.Inc()
	return c.inner.Check(ctx, ids)
}

func (m *Matcher) skip(ctx context.Context, ev subscription.MatchEvent, reason string, msg broker.Message, err error) {
	skippedTotal.WithLabelValues(reason).Inc()
	eventsTotal.WithLabelValues("skipped").Inc()
	attrs := []any{
		"reason", reason, "tenant", ev.Tenant, "type", ev.ResourceType, "id", ev.ID,
		"op", ev.Op, "partition", msg.Partition, "offset", msg.Offset,
	}
	if err != nil {
		attrs = append(attrs, "err", err)
		m.log.WarnContext(ctx, "subscription matching skipped event", attrs...)
		return
	}
	m.log.DebugContext(ctx, "subscription matching skipped event", attrs...)
}

func (m *Matcher) fail(ctx context.Context, ev subscription.MatchEvent, msg broker.Message, stage string, err error) error {
	eventsTotal.WithLabelValues("error").Inc()
	m.log.ErrorContext(ctx, "subscription matching failed",
		"stage", stage, "tenant", ev.Tenant, "type", ev.ResourceType, "id", ev.ID,
		"version", ev.VersionID, "op", ev.Op, "partition", msg.Partition, "offset", msg.Offset, "err", err)
	return fmt.Errorf("subscription matching %s for %s/%s: %w", stage, ev.ResourceType, ev.ID, err)
}
