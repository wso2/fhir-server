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
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
)

// subscriptionFallback evaluates candidate subscriptions in a single
// REPEATABLE READ snapshot when in-memory matching cannot decide a predicate.
// Chains and _has are accepted; related resources may reflect a newer state
// than when the event originally committed.
type subscriptionFallback struct {
	store *Store
	event subscription.MatchEvent
}

// NewSubscriptionFallback returns a subscription.Fallback backed by s for ev.
func (s *Store) NewSubscriptionFallback(ev subscription.MatchEvent) subscription.Fallback {
	return &subscriptionFallback{store: s, event: ev}
}

// Check verifies the stored resource is still at ev.VersionID inside one
// REPEATABLE READ read-only transaction and evaluates each candidate
// subscription's criteria plus _id=<ev.ID> through the search query builder.
func (f *subscriptionFallback) Check(ctx context.Context, subscriptionIDs []string) ([]string, error) {
	return f.store.CheckSubscriptionFallback(ctx, f.event, subscriptionIDs)
}

// CheckSubscriptionFallback runs the DB fallback evaluation for ev against
// subscriptionIDs in one REPEATABLE READ snapshot. Returns nil without error
// (and logs why) if the event is a delete or the stored version has moved on.
func (s *Store) CheckSubscriptionFallback(ctx context.Context, ev subscription.MatchEvent, subscriptionIDs []string) ([]string, error) {
	if len(subscriptionIDs) == 0 {
		return nil, nil
	}
	tenantID := ev.Tenant
	if tenantID == "" {
		tenantID = tenant.From(ctx)
	}
	if ev.Op == subscription.OpDelete {
		slog.Info("subscription fallback skipped: delete event has no active stored row",
			"tenant", tenantID, "resourceType", ev.ResourceType, "id", ev.ID, "eventVersion", ev.VersionID)
		return nil, nil
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("begin subscription fallback tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, setTenantLocalSQL, tenantID); err != nil {
		return nil, fmt.Errorf("set tenant for subscription fallback: %w", err)
	}

	var storedVersion int64
	var isDeleted bool
	err = tx.QueryRow(ctx,
		`SELECT version_id, is_deleted FROM resources
		 WHERE tenant_id = current_setting('app.current_tenant', true)
		   AND resource_type = $1 AND fhir_id = $2`,
		ev.ResourceType, ev.ID,
	).Scan(&storedVersion, &isDeleted)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.Info("subscription fallback skipped: resource not found",
				"tenant", tenantID, "resourceType", ev.ResourceType, "id", ev.ID, "eventVersion", ev.VersionID)
			return nil, nil
		}
		return nil, fmt.Errorf("check resource version for subscription fallback: %w", err)
	}
	if isDeleted {
		slog.Info("subscription fallback skipped: resource is deleted",
			"tenant", tenantID, "resourceType", ev.ResourceType, "id", ev.ID,
			"eventVersion", ev.VersionID, "storedVersion", storedVersion)
		return nil, nil
	}
	if storedVersion != ev.VersionID {
		slog.Info("subscription fallback skipped: resource version moved on",
			"tenant", tenantID, "resourceType", ev.ResourceType, "id", ev.ID,
			"eventVersion", ev.VersionID, "storedVersion", storedVersion)
		return nil, nil
	}

	type candidate struct {
		id       string
		criteria string
	}
	rows, err := tx.Query(ctx,
		`SELECT fhir_id, resource_json FROM resources
		 WHERE tenant_id = current_setting('app.current_tenant', true)
		   AND resource_type = $1 AND fhir_id = ANY($2) AND is_deleted = FALSE`,
		subscriptionType, subscriptionIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("load candidate subscriptions: %w", err)
	}
	var subs []candidate
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan candidate subscription: %w", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			slog.Warn("subscription fallback skipped malformed subscription", "id", id, "err", err)
			continue
		}
		if status, _ := body["status"].(string); status != "active" {
			continue
		}
		criteria, _ := body["criteria"].(string)
		if criteria == "" {
			continue
		}
		subs = append(subs, candidate{id: id, criteria: criteria})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read candidate subscriptions: %w", err)
	}

	var matched []string
	for _, sub := range subs {
		hit, err := s.evalSubscriptionInTx(ctx, tx, ev.ResourceType, ev.ID, sub.id, sub.criteria)
		if err != nil {
			return nil, err
		}
		if hit {
			matched = append(matched, sub.id)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit subscription fallback tx: %w", err)
	}
	sort.Strings(matched)
	return matched, nil
}

func (s *Store) evalSubscriptionInTx(ctx context.Context, tx pgx.Tx, resourceType, resourceID, subID, criteria string) (bool, error) {
	c, err := subscription.ParseCriteria(criteria, s.registry)
	if err != nil {
		slog.Warn("subscription fallback skipped invalid criteria", "subscriptionId", subID, "err", err)
		return false, nil
	}
	if c.ResourceType != resourceType {
		return false, nil
	}

	if listIDs, ok := c.Query["_list"]; ok && len(listIDs) > 0 {
		ids, err := resolveListIDsInTx(ctx, tx, listIDs)
		if err != nil {
			var notFound NotFoundError
			var gone GoneError
			if errors.As(err, &notFound) || errors.As(err, &gone) {
				slog.Warn("subscription fallback skipped missing _list", "subscriptionId", subID, "err", err)
				return false, nil
			}
			return false, err
		}
		if _, listed := ids[resourceID]; !listed {
			return false, nil
		}
	}

	b := s.newQueryBuilder(ctx, resourceType)
	b.writeBase()
	keys := make([]string, 0, len(c.Query))
	for k := range c.Query {
		if k == "_list" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range c.Query[k] {
			b.applyParam(k, v)
		}
	}
	b.applyParam("_id", resourceID)

	if b.err != nil {
		slog.Warn("subscription fallback skipped unsupported criteria", "subscriptionId", subID, "err", b.err)
		return false, nil
	}

	n, err := b.count(ctx, tx)
	if err != nil {
		return false, fmt.Errorf("evaluate subscription %s fallback query: %w", subID, err)
	}
	return n > 0, nil
}

func resolveListIDsInTx(ctx context.Context, tx pgx.Tx, listIDs []string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, listID := range listIDs {
		var raw []byte
		var isDeleted bool
		err := tx.QueryRow(ctx,
			`SELECT resource_json, is_deleted FROM resources
			 WHERE tenant_id = current_setting('app.current_tenant', true)
			   AND resource_type = 'List' AND fhir_id = $1`,
			listID,
		).Scan(&raw, &isDeleted)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, NotFoundError{ResourceType: "List", ResourceID: listID}
			}
			return nil, fmt.Errorf("_list: read List/%s: %w", listID, err)
		}
		if isDeleted {
			return nil, GoneError{ResourceType: "List", ResourceID: listID}
		}
		var list map[string]any
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("_list: decode List/%s: %w", listID, err)
		}
		entries, _ := list["entry"].([]any)
		for _, rawEntry := range entries {
			entry, _ := rawEntry.(map[string]any)
			if entry == nil {
				continue
			}
			item, _ := entry["item"].(map[string]any)
			if item == nil {
				continue
			}
			ref, _ := item["reference"].(string)
			if ref == "" {
				continue
			}
			if idx := strings.LastIndex(ref, "/"); idx >= 0 {
				ref = ref[idx+1:]
			}
			if ref != "" {
				out[ref] = struct{}{}
			}
		}
	}
	return out, nil
}
