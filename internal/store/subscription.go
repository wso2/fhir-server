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
)

const subscriptionType = "Subscription"

// SubscriptionCriteriaError is returned when a Subscription asks to be active
// but its criteria cannot be parsed.
type SubscriptionCriteriaError struct {
	Msg string
	Err error
}

func (e SubscriptionCriteriaError) Error() string { return e.Msg }
func (e SubscriptionCriteriaError) Unwrap() error { return e.Err }

// subTree is a tree this transaction has locked. dirty marks one that must be
// written back at flush: it changed, or its row was created by this transaction.
type subTree struct {
	t     *subscription.Tree
	dirty bool
}

// syncSubscriptionTree keeps the tenant's matching trees in line with one
// Subscription write, inside the write's transaction. oldBody is the stored
// version (nil on create), newBody the incoming one (nil on delete). The trees
// stay locked and cached on w and are written back by flushAndVerify.
//
// A requested or active Subscription is put into the tree of its criteria's
// resource type and newBody's status is set to active before it is stored
// (R4 subscription.html: the server activates a subscription it accepts). Any
// other status (off, error) and deletes take it out of the tree.
func (s *Store) syncSubscriptionTree(ctx context.Context, tx pgx.Tx, w *bundleWriter, id string, oldBody, newBody map[string]any) error {
	oldType := criteriaType(oldBody)
	if !subscription.KnownType(s.registry, oldType) {
		oldType = "" // no tree can exist for a type the server does not know
	}
	var c *subscription.Criteria
	if newBody != nil {
		switch status, _ := newBody["status"].(string); status {
		case "requested", "active":
			criteria, _ := newBody["criteria"].(string)
			parsed, err := s.parseCriteria(ctx, criteria)
			if err != nil {
				return err
			}
			c = &parsed
		}
	}

	// Lock every tree this write touches in resource type order, so two writes
	// moving subscriptions between the same types in opposite directions cannot
	// deadlock. Removal locks (and if needed builds) the tree too, so it waits
	// for a concurrent lazy build instead of missing it.
	types := []string{}
	if oldType != "" {
		types = append(types, oldType)
	}
	if c != nil && c.ResourceType != oldType {
		types = append(types, c.ResourceType)
	}
	sort.Strings(types)
	for _, rt := range types {
		if _, err := s.subscriptionTree(ctx, tx, w, rt); err != nil {
			return err
		}
	}

	if oldType != "" {
		st := w.subTrees[oldType]
		if st.t.Remove(id) {
			st.dirty = true
		}
	}
	if c != nil {
		st := w.subTrees[c.ResourceType]
		st.t.Put(id, *c)
		st.dirty = true
		newBody["status"] = "active"
	}
	return nil
}

// subscriptionTree returns the locked tree for resourceType, locking (and if
// needed building) it on first use in this transaction.
func (s *Store) subscriptionTree(ctx context.Context, tx pgx.Tx, w *bundleWriter, resourceType string) (*subTree, error) {
	if st, ok := w.subTrees[resourceType]; ok {
		return st, nil
	}
	t, created, err := s.lockOrCreateSubscriptionTree(ctx, tx, resourceType)
	if err != nil {
		return nil, err
	}
	if w.subTrees == nil {
		w.subTrees = map[string]*subTree{}
	}
	st := &subTree{t: t, dirty: created}
	w.subTrees[resourceType] = st
	return st, nil
}

// lockBundleSubscriptionTrees locks, before any entry of a transaction Bundle
// runs, everything its Subscription entries will lock: first the stored
// Subscription rows they update or delete (by id), then every tree they touch
// (each entry's new criteria type and stored active criteria type), each set
// in sorted order. A single write locks its Subscription row and then its trees,
// so every path takes Subscription rows before tree rows and none can deadlock
// another. Locks stay per Subscription row and per tenant and resource type.
func (s *Store) lockBundleSubscriptionTrees(ctx context.Context, tx pgx.Tx, w *bundleWriter, ops []bundleOp) error {
	seen := map[string]bool{}
	canActivate := map[string]bool{}
	var ids []string
	for _, op := range ops {
		if op.skip || op.resourceType != subscriptionType {
			continue
		}
		if op.body != nil {
			criteria, _ := op.body["criteria"].(string)
			if rt := criteriaResourceType(criteria); rt != "" {
				seen[rt] = true
			}
			if status, _ := op.body["status"].(string); status == "active" || status == "requested" {
				canActivate[op.id] = true
			}
		}
		if op.id != "" && (op.method == "PUT" || op.method == "PATCH" || op.method == "DELETE") {
			ids = append(ids, op.id)
		}
	}
	if len(seen) == 0 && len(ids) == 0 {
		return nil
	}
	if len(ids) > 0 {
		sort.Strings(ids)
		rows, err := tx.Query(ctx,
			`SELECT fhir_id, resource_json, is_deleted FROM resources
			 WHERE tenant_id = current_setting('app.current_tenant', true)
			   AND resource_type = $1 AND fhir_id = ANY($2)
			 ORDER BY fhir_id FOR UPDATE`,
			subscriptionType, ids,
		)
		if err != nil {
			return fmt.Errorf("lock subscriptions: %w", err)
		}
		for rows.Next() {
			var id string
			var raw []byte
			var deleted bool
			if err := rows.Scan(&id, &raw, &deleted); err != nil {
				rows.Close()
				return fmt.Errorf("lock subscriptions: %w", err)
			}
			var body map[string]any
			if !deleted && json.Unmarshal(raw, &body) == nil {
				if rt := criteriaType(body); rt != "" {
					seen[rt] = true
				} else if canActivate[id] {
					criteria, _ := body["criteria"].(string)
					if rt := criteriaResourceType(criteria); rt != "" {
						seen[rt] = true
					}
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("lock subscriptions: %w", err)
		}
	}
	types := make([]string, 0, len(seen))
	for rt := range seen {
		if subscription.KnownType(s.registry, rt) {
			types = append(types, rt)
		}
	}
	sort.Strings(types)
	for _, rt := range types {
		if _, err := s.subscriptionTree(ctx, tx, w, rt); err != nil {
			return err
		}
	}
	return nil
}

// saveSubscriptionTrees writes back every tree this transaction changed.
func saveSubscriptionTrees(ctx context.Context, tx pgx.Tx, w *bundleWriter) error {
	types := make([]string, 0, len(w.subTrees))
	for rt, st := range w.subTrees {
		if st.dirty {
			types = append(types, rt)
		}
	}
	sort.Strings(types)
	for _, rt := range types {
		if err := saveSubscriptionTree(ctx, tx, rt, w.subTrees[rt].t); err != nil {
			return err
		}
	}
	return nil
}

// parseCriteria parses criteria into tree predicates and also builds it as a
// search, so a Subscription is only accepted when search would accept the same
// query.
func (s *Store) parseCriteria(ctx context.Context, criteria string) (subscription.Criteria, error) {
	c, err := subscription.ParseCriteria(criteria, s.registry)
	if err != nil {
		return c, SubscriptionCriteriaError{Msg: fmt.Sprintf("Subscription.criteria: %v", err), Err: err}
	}
	b := s.newQueryBuilder(ctx, c.ResourceType)
	b.writeBase()
	keys := make([]string, 0, len(c.Query))
	for k := range c.Query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range c.Query[k] {
			b.applyParam(k, v)
		}
	}
	var term *TerminologyError
	if errors.As(b.err, &term) {
		return c, fmt.Errorf("subscription criteria: %w", b.err) // transient, so a 5xx the client can retry
	}
	if b.err != nil {
		return c, SubscriptionCriteriaError{Msg: fmt.Sprintf("Subscription.criteria: %v", b.err), Err: b.err}
	}
	return c, nil
}

// criteriaType returns the resource type of a stored active Subscription's
// criteria, or "" when it is not in any tree.
func criteriaType(body map[string]any) string {
	if status, _ := body["status"].(string); status != "active" {
		return ""
	}
	criteria, _ := body["criteria"].(string)
	return criteriaResourceType(criteria)
}

func criteriaResourceType(criteria string) string {
	rt, _, _ := strings.Cut(strings.TrimSpace(criteria), "?")
	return rt
}

// lockSubscriptionTree loads the tree for resourceType and holds its row lock
// until the transaction ends, so concurrent Subscription writes on the same
// tenant and type apply one after another. It returns nil when there is no row.
func lockSubscriptionTree(ctx context.Context, tx pgx.Tx, resourceType string) (*subscription.Tree, error) {
	var raw []byte
	if err := tx.QueryRow(ctx,
		`SELECT tree FROM subscription_trees
		 WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1 FOR UPDATE`,
		resourceType,
	).Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("lock subscription tree: %w", err)
	}
	return subscription.UnmarshalProto(resourceType, raw)
}

// lockOrCreateSubscriptionTree is lockSubscriptionTree for a write that puts a
// subscription in. When there is no row it creates one and builds the tree from
// the tenant's stored active Subscriptions of that type, which covers
// Subscriptions that were active before trees existed. A concurrent write can
// delete the row between the INSERT finding it and the SELECT locking it (its
// last subscription left), so the pair is retried.
func (s *Store) lockOrCreateSubscriptionTree(ctx context.Context, tx pgx.Tx, resourceType string) (t *subscription.Tree, created bool, err error) {
	for attempt := 0; attempt < 5; attempt++ {
		var inserted bool
		err := tx.QueryRow(ctx,
			`INSERT INTO subscription_trees (resource_type, tree) VALUES ($1, '\x'::bytea)
			 ON CONFLICT DO NOTHING RETURNING true`,
			resourceType,
		).Scan(&inserted)
		switch {
		case err == nil:
			t, err := s.buildSubscriptionTree(ctx, tx, resourceType)
			return t, true, err
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, false, fmt.Errorf("lock subscription tree: %w", err)
		}
		t, err := lockSubscriptionTree(ctx, tx, resourceType)
		if err != nil || t != nil {
			return t, false, err
		}
	}
	return nil, false, fmt.Errorf("lock subscription tree: row for %s kept disappearing", resourceType)
}

// buildSubscriptionTree builds the tree for resourceType from the stored active
// Subscriptions. One whose criteria no longer parse is left out and logged.
func (s *Store) buildSubscriptionTree(ctx context.Context, tx pgx.Tx, resourceType string) (*subscription.Tree, error) {
	rows, err := tx.Query(ctx,
		`SELECT fhir_id, resource_json FROM resources
		 WHERE tenant_id = current_setting('app.current_tenant', true)
		   AND resource_type = $1 AND is_deleted = FALSE`,
		subscriptionType,
	)
	if err != nil {
		return nil, fmt.Errorf("build subscription tree: %w", err)
	}
	type stored struct {
		id   string
		body map[string]any
	}
	var subs []stored
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return nil, fmt.Errorf("build subscription tree: %w", err)
		}
		var body map[string]any
		if json.Unmarshal(raw, &body) == nil && criteriaType(body) == resourceType {
			subs = append(subs, stored{id, body})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("build subscription tree: %w", err)
	}

	t := subscription.New(resourceType)
	for _, sub := range subs {
		criteria, _ := sub.body["criteria"].(string)
		c, err := s.parseCriteria(ctx, criteria)
		if err != nil {
			var termErr *TerminologyError
			if errors.As(err, &termErr) {
				// Validated when written; a terminology outage must not block building the tree.
				slog.Warn("active Subscription added to its tree without terminology validation", "id", sub.id, "err", err)
				t.Put(sub.id, c)
				continue
			}
			slog.Warn("active Subscription left out of its tree", "id", sub.id, "err", err)
			continue
		}
		t.Put(sub.id, c)
	}
	return t, nil
}

// saveSubscriptionTree writes t back, or deletes the row once no subscription
// is left in it.
func saveSubscriptionTree(ctx context.Context, tx pgx.Tx, resourceType string, t *subscription.Tree) error {
	if len(t.Subs) == 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM subscription_trees
			 WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1`,
			resourceType,
		); err != nil {
			return fmt.Errorf("delete subscription tree: %w", err)
		}
		if _, err := tx.Exec(ctx, `SELECT pg_notify('subscription_trees', current_setting('app.current_tenant', true) || '/' || $1 || '/-1')`, resourceType); err != nil {
			return fmt.Errorf("notify deleted subscription tree: %w", err)
		}
		return nil
	}
	raw, err := subscription.MarshalProto(t)
	if err != nil {
		return fmt.Errorf("encode subscription tree: %w", err)
	}
	var version int64
	if err := tx.QueryRow(ctx,
		`UPDATE subscription_trees SET tree = $2, version = version + 1, updated_at = NOW()
		 WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1 RETURNING version`,
		resourceType, raw,
	).Scan(&version); err != nil {
		return fmt.Errorf("save subscription tree: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('subscription_trees', current_setting('app.current_tenant', true) || '/' || $1 || '/' || $2::bigint::text)`, resourceType, version); err != nil {
		return fmt.Errorf("notify subscription tree: %w", err)
	}
	return nil
}
