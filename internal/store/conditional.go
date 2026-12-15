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
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/wso2/fhir-server/internal/tenant"
)

// MultipleMatchesError is returned when a conditional create matches more than
// one resource. Callers map it to HTTP 412.
type MultipleMatchesError struct {
	Diagnostics string
}

func (e MultipleMatchesError) Error() string { return e.Diagnostics }

// conditionalLockKey is the advisory-lock text for one conditional write.
// The query is canonicalized (keys and values sorted, percent-encoding
// normalized) and the tenant is part of the key, so equivalent If-None-Exist
// values in one tenant block each other and a reordered query does too.
func conditionalLockKey(tenantID, resourceType, rawQuery string) (string, error) {
	canon, err := canonicalConditionalQuery(rawQuery)
	if err != nil {
		return "", err
	}
	return "conditional\n" + tenantID + "\n" + resourceType + "\n" + canon, nil
}

// canonicalConditionalQuery returns a stable encoding of rawQuery. Parameter
// order and percent-encoding do not change the result.
func canonicalConditionalQuery(rawQuery string) (string, error) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", fmt.Errorf("invalid conditional query: %w", err)
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	first := true
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			if !first {
				b.WriteByte('&')
			}
			first = false
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String(), nil
}

// lockConditional takes a transaction-scoped advisory lock. It is held until
// the transaction commits or rolls back, so the critical section can include
// the following search and insert.
func lockConditional(ctx context.Context, tx pgx.Tx, key string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		return fmt.Errorf("lock conditional write: %w", err)
	}
	return nil
}

// ConditionalCreate matches rawQuery and, when nothing matches, inserts body,
// both inside one transaction and after an advisory lock on the tenant,
// resource type, and normalized query. created is false when an existing
// resource is returned. beforeCreate runs only on the zero-match path, still
// inside the transaction and before the insert; a non-nil error aborts the
// insert. A blank query is the caller's responsibility (HTTP 400).
func (s *Store) ConditionalCreate(ctx context.Context, resourceType, rawQuery string, body map[string]any, beforeCreate func() error) (map[string]any, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)

	if err := setTenantTx(ctx, tx); err != nil {
		return nil, false, err
	}
	key, err := conditionalLockKey(tenant.From(ctx), resourceType, rawQuery)
	if err != nil {
		return nil, false, err
	}
	// Lock before the search. A second waiter blocks here until this
	// transaction ends, then sees the row the first one inserted.
	if err := lockConditional(ctx, tx, key); err != nil {
		return nil, false, err
	}

	id, count, err := s.conditionalMatchOn(ctx, tx, resourceType, rawQuery)
	if err != nil {
		return nil, false, err
	}
	switch {
	case count > 1:
		return nil, false, MultipleMatchesError{Diagnostics: fmt.Sprintf("If-None-Exist matched %d resources", count)}
	case count == 1:
		existing, err := s.readInTx(ctx, tx, resourceType, id)
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, false, err
		}
		return existing, false, nil
	}

	if beforeCreate != nil {
		if err := beforeCreate(); err != nil {
			return nil, false, err
		}
	}

	w := s.newBundleWriter(ctx)
	result, err := s.createInTx(ctx, tx, resourceType, body, w, false)
	if err != nil {
		return nil, false, err
	}
	if err := s.flushAndVerify(ctx, tx, w); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	createdID, _ := result["id"].(string)
	slog.Debug("created resource", "type", resourceType, "id", createdID)
	return result, true, nil
}

// conditionalMatchOn is conditionalMatch executed on q, which is either a
// tenant connection or the transaction that holds the conditional lock.
func (s *Store) conditionalMatchOn(ctx context.Context, q querier, resourceType, rawQuery string) (string, int, error) {
	parsed, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", 0, err
	}
	params := valuesToMap(parsed)
	// Includes do not change the match set. Resolving them would take another
	// pool connection while this transaction still holds one.
	delete(params, "_include")
	delete(params, "_revinclude")
	result, err := s.searchUsing(ctx, q, SearchParams{
		ResourceType: resourceType,
		Params:       params,
		Page:         1,
		PageSize:     2,
		Total:        "none",
	})
	if err != nil {
		return "", 0, err
	}
	count := len(result.Entries)
	var id string
	if count == 1 {
		id, _ = result.Entries[0]["id"].(string)
	}
	return id, count, nil
}
