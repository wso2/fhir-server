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

package treecache

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/wso2/fhir-server/internal/subscription"
)

func (c *Cache) loadTree(ctx context.Context, k key) (entry, error) {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return entry{}, fmt.Errorf("begin tree load: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT set_config('app.current_tenant', $1, true)`, k.tenant); err != nil {
		return entry{}, fmt.Errorf("set tree tenant: %w", err)
	}

	var raw []byte
	var e entry
	err = tx.QueryRow(ctx,
		`SELECT tree, version FROM subscription_trees
		 WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1`,
		k.resourceType,
	).Scan(&raw, &e.version)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return entry{}, fmt.Errorf("load subscription tree: %w", err)
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return entry{}, fmt.Errorf("commit tree load: %w", commitErr)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return entry{}, nil
	}
	e.tree, err = subscription.UnmarshalProto(k.resourceType, raw)
	if err != nil {
		return entry{}, fmt.Errorf("load subscription tree: %w", err)
	}
	return e, nil
}
