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
type SubscriptionCriteriaError struct{ Msg string }

func (e SubscriptionCriteriaError) Error() string { return e.Msg }

// syncSubscriptionTree keeps the tenant's matching trees in line with one
// Subscription write, inside the write's transaction. oldBody is the stored
// version (nil on create), newBody the incoming one (nil on delete).
//
// A requested or active Subscription is put into the tree of its criteria's
// resource type and newBody's status is set to active before it is stored
// (R4 subscription.html: the server activates a subscription it accepts). Any
// other status (off, error) and deletes take it out of the tree.
func (s *Store) syncSubscriptionTree(ctx context.Context, tx pgx.Tx, id string, oldBody, newBody map[string]any) error {
	oldType := criteriaType(oldBody)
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
	if oldType == "" && c == nil {
		return nil
	}

	// Lock every tree this write touches in resource type order, so two writes
	// moving subscriptions between the same types in opposite directions cannot
	// deadlock.
	types := []string{}
	if oldType != "" {
		types = append(types, oldType)
	}
	if c != nil && c.ResourceType != oldType {
		types = append(types, c.ResourceType)
	}
	sort.Strings(types)
	trees := map[string]*subscription.Tree{}
	for _, rt := range types {
		var t *subscription.Tree
		var err error
		if c != nil && rt == c.ResourceType {
			t, err = s.lockOrCreateSubscriptionTree(ctx, tx, rt)
		} else {
			t, err = lockSubscriptionTree(ctx, tx, rt)
		}
		if err != nil {
			return err
		}
		if t != nil {
			trees[rt] = t
		}
	}

	if t := trees[oldType]; t != nil {
		t.Remove(id)
	}
	if c != nil {
		trees[c.ResourceType].Put(id, *c)
		newBody["status"] = "active"
	}
	for _, rt := range types {
		if t := trees[rt]; t != nil {
			if err := saveSubscriptionTree(ctx, tx, rt, t); err != nil {
				return err
			}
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
		return c, SubscriptionCriteriaError{Msg: fmt.Sprintf("Subscription.criteria: %v", err)}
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
	if b.err != nil {
		return c, SubscriptionCriteriaError{Msg: fmt.Sprintf("Subscription.criteria: %v", b.err)}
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
func (s *Store) lockOrCreateSubscriptionTree(ctx context.Context, tx pgx.Tx, resourceType string) (*subscription.Tree, error) {
	for attempt := 0; attempt < 5; attempt++ {
		var inserted bool
		err := tx.QueryRow(ctx,
			`INSERT INTO subscription_trees (resource_type, tree) VALUES ($1, '\x'::bytea)
			 ON CONFLICT DO NOTHING RETURNING true`,
			resourceType,
		).Scan(&inserted)
		switch {
		case err == nil:
			return s.buildSubscriptionTree(ctx, tx, resourceType)
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, fmt.Errorf("lock subscription tree: %w", err)
		}
		t, err := lockSubscriptionTree(ctx, tx, resourceType)
		if err != nil || t != nil {
			return t, err
		}
	}
	return nil, fmt.Errorf("lock subscription tree: row for %s kept disappearing", resourceType)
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
		return nil
	}
	raw, err := subscription.MarshalProto(t)
	if err != nil {
		return fmt.Errorf("encode subscription tree: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE subscription_trees SET tree = $2, updated_at = NOW()
		 WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1`,
		resourceType, raw,
	); err != nil {
		return fmt.Errorf("save subscription tree: %w", err)
	}
	return nil
}
