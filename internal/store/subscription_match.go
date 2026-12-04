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

type parsedFallbackSub struct {
	id       string
	criteria subscription.Criteria
}

type terminologyLookup struct {
	modifier string // in, not-in, above, below
	value    string
}

// CheckSubscriptionFallback runs the DB fallback evaluation for ev against
// subscriptionIDs in one REPEATABLE READ snapshot. Returns nil without error
// (and logs why) if the event is a delete or the stored version has moved on.
// Transient dependency failures (such as TerminologyError) are returned so the
// caller can retry/redeliver the event.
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

	tx, err := s.beginFallbackTx(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback(ctx)
		}
	}()

	ok, err := checkFallbackResourceVersion(ctx, tx, tenantID, ev)
	if err != nil || !ok {
		return nil, err
	}

	subs, err := s.loadParsedFallbackSubs(ctx, tx, ev.ResourceType, subscriptionIDs)
	if err != nil {
		return nil, err
	}
	if len(subs) == 0 {
		return nil, nil
	}

	// Run external terminology HTTP calls outside any open DB transaction so a
	// slow or unavailable terminology server never holds a REPEATABLE READ
	// snapshot open.
	if s.terminology != nil {
		if lookups := collectTerminologyLookups(subs); len(lookups) > 0 {
			_ = tx.Rollback(ctx)
			tx = nil
			if err := s.warmTerminologyLookups(ctx, lookups); err != nil {
				return nil, err
			}
			tx, err = s.beginFallbackTx(ctx, tenantID)
			if err != nil {
				return nil, err
			}
			ok, err = checkFallbackResourceVersion(ctx, tx, tenantID, ev)
			if err != nil || !ok {
				return nil, err
			}
		}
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
	tx = nil
	sort.Strings(matched)
	return matched, nil
}

func (s *Store) beginFallbackTx(ctx context.Context, tenantID string) (pgx.Tx, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("begin subscription fallback tx: %w", err)
	}
	if _, err := tx.Exec(ctx, setTenantLocalSQL, tenantID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("set tenant for subscription fallback: %w", err)
	}
	return tx, nil
}

func checkFallbackResourceVersion(ctx context.Context, tx pgx.Tx, tenantID string, ev subscription.MatchEvent) (bool, error) {
	var storedVersion int64
	var isDeleted bool
	err := tx.QueryRow(ctx,
		`SELECT version_id, is_deleted FROM resources
		 WHERE tenant_id = current_setting('app.current_tenant', true)
		   AND resource_type = $1 AND fhir_id = $2`,
		ev.ResourceType, ev.ID,
	).Scan(&storedVersion, &isDeleted)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.Info("subscription fallback skipped: resource not found",
				"tenant", tenantID, "resourceType", ev.ResourceType, "id", ev.ID, "eventVersion", ev.VersionID)
			return false, nil
		}
		return false, fmt.Errorf("check resource version for subscription fallback: %w", err)
	}
	if isDeleted {
		slog.Info("subscription fallback skipped: resource is deleted",
			"tenant", tenantID, "resourceType", ev.ResourceType, "id", ev.ID,
			"eventVersion", ev.VersionID, "storedVersion", storedVersion)
		return false, nil
	}
	if storedVersion != ev.VersionID {
		slog.Info("subscription fallback skipped: resource version moved on",
			"tenant", tenantID, "resourceType", ev.ResourceType, "id", ev.ID,
			"eventVersion", ev.VersionID, "storedVersion", storedVersion)
		return false, nil
	}
	return true, nil
}

func (s *Store) loadParsedFallbackSubs(ctx context.Context, tx pgx.Tx, resourceType string, subscriptionIDs []string) ([]parsedFallbackSub, error) {
	rows, err := tx.Query(ctx,
		`SELECT fhir_id, resource_json FROM resources
		 WHERE tenant_id = current_setting('app.current_tenant', true)
		   AND resource_type = $1 AND fhir_id = ANY($2) AND is_deleted = FALSE`,
		subscriptionType, subscriptionIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("load candidate subscriptions: %w", err)
	}
	var subs []parsedFallbackSub
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan candidate subscription: %w", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			slog.Warn("subscription fallback skipped malformed subscription", "subscriptionId", id, "err", err)
			continue
		}
		if status, _ := body["status"].(string); status != "active" {
			slog.Info("subscription fallback skipped: subscription not active",
				"subscriptionId", id, "status", status)
			continue
		}
		rawCriteria, _ := body["criteria"].(string)
		if rawCriteria == "" {
			slog.Warn("subscription fallback skipped: empty criteria", "subscriptionId", id)
			continue
		}
		c, err := subscription.ParseCriteria(rawCriteria, s.registry)
		if err != nil {
			slog.Warn("subscription fallback skipped invalid criteria", "subscriptionId", id, "err", err)
			continue
		}
		if c.ResourceType != resourceType {
			slog.Warn("subscription fallback skipped: resource type mismatch",
				"subscriptionId", id, "criteriaType", c.ResourceType, "eventType", resourceType)
			continue
		}
		subs = append(subs, parsedFallbackSub{id: id, criteria: c})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read candidate subscriptions: %w", err)
	}
	return subs, nil
}

func collectTerminologyLookups(subs []parsedFallbackSub) []terminologyLookup {
	seen := map[terminologyLookup]struct{}{}
	var out []terminologyLookup
	for _, sub := range subs {
		for rawKey, vals := range sub.criteria.Query {
			param, mod := splitModifier(rawKey)
			if param == "_has" || strings.Contains(param, ".") || strings.Contains(mod, ".") {
				continue
			}
			if param == "_id" || sub.criteria.Types[param] != "token" {
				continue
			}
			switch mod {
			case "in", "not-in", "above", "below":
				for _, v := range vals {
					for _, part := range strings.Split(v, ",") {
						part = strings.TrimSpace(part)
						if part == "" {
							continue
						}
						lk := terminologyLookup{modifier: mod, value: part}
						if _, dup := seen[lk]; !dup {
							seen[lk] = struct{}{}
							out = append(out, lk)
						}
					}
				}
			}
		}
	}
	return out
}

func (s *Store) warmTerminologyLookups(ctx context.Context, lookups []terminologyLookup) error {
	for _, lk := range lookups {
		switch lk.modifier {
		case "in", "not-in":
			if _, err := s.terminology.Expand(ctx, lk.value); err != nil {
				return &TerminologyError{
					Msg: fmt.Sprintf("ValueSet $expand %s failed: %v", lk.value, err),
					Err: err,
				}
			}
		case "above", "below":
			i := strings.Index(lk.value, "|")
			if i <= 0 || i == len(lk.value)-1 {
				// Malformed system|code; let buildTokenHierarchyExists reject it as UnsupportedParamError.
				continue
			}
			sys, code := lk.value[:i], lk.value[i+1:]
			op := "is-a"
			if lk.modifier == "above" {
				op = "generalizes"
			}
			if _, err := s.terminology.ExpandFilter(ctx, sys, op, code); err != nil {
				return &TerminologyError{
					Msg: fmt.Sprintf("terminology subsumption (:%s) for %s|%s failed: %v", lk.modifier, sys, code, err),
					Err: err,
				}
			}
		}
	}
	return nil
}

func (s *Store) evalSubscriptionInTx(ctx context.Context, tx pgx.Tx, resourceType, resourceID, subID string, c subscription.Criteria) (bool, error) {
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
		var unsup *UnsupportedParamError
		var invalid *InvalidParamError
		if errors.As(b.err, &unsup) || errors.As(b.err, &invalid) {
			slog.Warn("subscription fallback skipped unsupported criteria", "subscriptionId", subID, "err", b.err)
			return false, nil
		}
		return false, b.err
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
