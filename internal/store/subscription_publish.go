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

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wso2/fhir-server/internal/obs"
	"github.com/wso2/fhir-server/internal/subscription"
)

const (
	// matchPublishTimeout is one request's budget for all of its broker acknowledgements.
	matchPublishTimeout = 10 * time.Second
	// matchAckTimeout bounds one acknowledgement; the first failure ends the request's publishing, so an outage costs a write about 2s.
	matchAckTimeout = 2 * time.Second
)

type SubscriptionPublisher interface {
	Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error
}

type matchPublisher struct {
	broker              SubscriptionPublisher
	topic               string
	deleteNotifications bool
}

type matchWrite struct {
	resourceType string
	id           string
	version      int
	op           subscription.Op
	resource     json.RawMessage
	lastUpdated  time.Time
}

func WithSubscriptionPublisher(publisher SubscriptionPublisher, topic string, deleteNotifications bool) func(*Store) {
	return func(s *Store) {
		if publisher == nil {
			return
		}
		s.matchEvents = &matchPublisher{publisher, topic, deleteNotifications}
	}
}

func (s *Store) recordMatchWrite(w *bundleWriter, write matchWrite) {
	if s.matchEvents == nil || (write.op == subscription.OpDelete && !s.matchEvents.deleteNotifications) {
		return
	}
	w.matchWrites = append(w.matchWrites, write)
}

func (s *Store) commitAndPublishMatches(ctx context.Context, tx pgx.Tx, w *bundleWriter) error {
	writes, err := s.commitMatches(ctx, tx, w)
	if err != nil {
		return err
	}
	s.publishMatches(ctx, w.tenant, writes)
	return nil
}

// commitMatches commits tx and returns the writes to publish: those whose resource type has a tree.
func (s *Store) commitMatches(ctx context.Context, tx pgx.Tx, w *bundleWriter) ([]matchWrite, error) {
	if len(w.matchWrites) == 0 {
		return nil, tx.Commit(ctx)
	}
	types := make(map[string]bool)
	for _, write := range w.matchWrites {
		types[write.resourceType] = false
	}
	rows, err := tx.Query(ctx, `SELECT resource_type FROM subscription_trees
        WHERE tenant_id = $1 AND resource_type = ANY($2)`, w.tenant, slices.Collect(maps.Keys(types)))
	if err == nil {
		var resourceType string
		_, err = pgx.ForEachRow(rows, []any{&resourceType}, func() error {
			types[resourceType] = true
			return nil
		})
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("check subscription trees before commit: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(w.matchWrites, func(w matchWrite) bool { return !types[w.resourceType] }), nil
}

func (s *Store) publishMatches(ctx context.Context, tenantID string, writes []matchWrite) {
	if len(writes) > 0 {
		s.matchEvents.publish(ctx, tenantID, writes)
	}
}

func (p *matchPublisher) publish(ctx context.Context, tenantID string, writes []matchWrite) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), matchPublishTimeout)
	defer cancel()
	for i, w := range writes {
		event := subscription.MatchEvent{
			Tenant: tenantID, ResourceType: w.resourceType, ID: w.id, VersionID: int64(w.version),
			Op: w.op, Resource: w.resource, LastUpdated: w.lastUpdated, PublishedAt: time.Now().UTC(),
		}
		err := ctx.Err()
		if err == nil {
			err = p.publishEvent(ctx, event)
		}
		if err == nil {
			continue
		}
		refs := make([]string, 0, len(writes)-i)
		for _, failed := range writes[i:] {
			obs.RecordSubscriptionPublishFailure()
			refs = append(refs, fmt.Sprintf("%s/%s/_history/%d", failed.resourceType, failed.id, failed.version))
		}
		slog.ErrorContext(ctx, "publish subscription matching events after commit", "tenant", tenantID, "unacknowledged", refs, "err", err)
		return
	}
}

func (p *matchPublisher) publishEvent(ctx context.Context, event subscription.MatchEvent) error {
	value, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal matching event: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, matchAckTimeout)
	defer cancel()
	return p.broker.Publish(ctx, p.topic, subscription.MatchKey(event.Tenant), value, nil)
}
