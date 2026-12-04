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
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wso2/fhir-server/internal/obs"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
)

type TreeChecker interface {
	HasTree(ctx context.Context, tenant, resourceType string) (bool, error)
}

type SubscriptionPublisher interface {
	Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error
}

type matchPublisher struct {
	broker              SubscriptionPublisher
	checker             TreeChecker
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

func WithSubscriptionPublisher(publisher SubscriptionPublisher, checker TreeChecker, topic string, deleteNotifications bool) func(*Store) {
	return func(s *Store) {
		if publisher == nil {
			return
		}
		treeChecker := checker
		if treeChecker == nil {
			treeChecker = s
		}
		s.matchEvents = &matchPublisher{publisher, treeChecker, topic, deleteNotifications}
	}
}

func (s *Store) HasTree(ctx context.Context, tenantID, resourceType string) (bool, error) {
	conn, err := s.tenantConn(tenant.WithTenant(ctx, tenantID))
	if err != nil {
		return false, fmt.Errorf("acquire tenant connection to check subscription tree: %w", err)
	}
	defer conn.Release()

	var exists bool
	err = conn.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM subscription_trees
		    WHERE tenant_id = $1 AND resource_type = $2
		)`, tenantID, resourceType).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check subscription tree: %w", err)
	}
	return exists, nil
}

func (s *Store) recordMatchWrite(w *bundleWriter, write matchWrite) {
	if s.matchEvents == nil || (write.op == subscription.OpDelete && !s.matchEvents.deleteNotifications) {
		return
	}
	w.matchWrites = append(w.matchWrites, write)
}

func (s *Store) commitAndPublishMatches(ctx context.Context, tx pgx.Tx, w *bundleWriter) error {
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if len(w.matchWrites) != 0 {
		s.matchEvents.publish(ctx, w.tenant, w.matchWrites)
	}
	return nil
}

func (p *matchPublisher) publish(ctx context.Context, tenantID string, writes []matchWrite) {
	type treeLookup struct {
		exists bool
		err    error
	}
	trees := make(map[string]treeLookup)
	for _, w := range writes {
		tree, checked := trees[w.resourceType]
		if !checked {
			tree.exists, tree.err = p.checker.HasTree(ctx, tenantID, w.resourceType)
			trees[w.resourceType] = tree
		}
		err := tree.err
		if err == nil && tree.exists {
			event := subscription.MatchEvent{
				Tenant: tenantID, ResourceType: w.resourceType, ID: w.id, VersionID: int64(w.version),
				Op: w.op, Resource: w.resource, LastUpdated: w.lastUpdated, PublishedAt: time.Now().UTC(),
			}
			err = p.publishEvent(ctx, event)
		}
		if err != nil {
			obs.RecordSubscriptionPublishFailure()
			slog.ErrorContext(ctx, "publish subscription matching event after commit",
				"tenant", tenantID, "type", w.resourceType, "id", w.id, "version", w.version, "err", err)
		}
	}
}

func (p *matchPublisher) publishEvent(ctx context.Context, event subscription.MatchEvent) error {
	value, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal matching event: %w", err)
	}
	return p.broker.Publish(ctx, p.topic, subscription.MatchKey(event.Tenant), value, nil)
}
