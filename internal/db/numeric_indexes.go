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

package db

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
)

// NumericIndexUpgradeScript upgrades existing databases to the numeric
// equality covering indexes. CREATE INDEX IF NOT EXISTS in schema.sql cannot
// widen an index that already exists under the same name.
const NumericIndexUpgradeScript = "scripts/upgrade-numeric-search-indexes.sql"

// numericEqualityIndexes lists the indexes widened for the numeric eq/ne
// value check and the columns that identify the new definition. Keep it in
// sync with the upgrade script.
var numericEqualityIndexes = []struct {
	name    string
	columns []string
}{
	{"idx_sp_num_range", []string{"value"}},
	{"idx_sp_num_source", []string{"value"}},
	{"idx_sp_num_recent", []string{"value"}},
	{"idx_sp_num_value", []string{"value"}},
	{"idx_sp_num_high", []string{"value"}},
	{"idx_sp_qty_raw", []string{"value"}},
	{"idx_sp_qty_source", []string{"value"}},
	{"idx_sp_qty_recent", []string{"value"}},
	{"idx_sp_qty_range_gist", []string{"value_low", "value_high", "value", "resource_id", "last_updated", "system", "code"}},
	{"idx_sp_comp_tokqty_code_value", []string{"value"}},
	{"idx_sp_comp_tokqty_range_gist", []string{"value_low", "value_high", "value", "resource_id", "last_updated", "system", "qty_system", "qty_code"}},
	{"idx_sp_comp_tokqty_recent", []string{"value"}},
	{"idx_sp_comp_tokqty_source", []string{"value", "system", "qty_system", "qty_code"}},
}

// OutdatedNumericIndexes returns the numeric equality indexes that are
// missing, invalid or still use the definition without the stored value.
// It only reads the catalog, so the runtime role can run it.
func OutdatedNumericIndexes(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	var outdated []string
	for _, idx := range numericEqualityIndexes {
		var current bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_index i
			WHERE i.indexrelid = to_regclass($1) AND i.indisvalid
			  AND $2::text[] <@ ARRAY(
			      SELECT attname::text FROM pg_attribute
			      WHERE attrelid = i.indexrelid AND attnum > 0 AND NOT attisdropped))`,
			idx.name, idx.columns).Scan(&current)
		if err != nil {
			return nil, fmt.Errorf("inspect index %s: %w", idx.name, err)
		}
		if !current {
			outdated = append(outdated, idx.name)
		}
	}
	return outdated, nil
}

// WarnOutdatedNumericIndexes logs a startup warning when an existing
// database still has the numeric indexes from before the equality fix.
// Searches stay correct, but eq/ne number and quantity searches read the
// heap for the exact value until the upgrade script is run.
func WarnOutdatedNumericIndexes(ctx context.Context, pool *pgxpool.Pool) {
	outdated, err := OutdatedNumericIndexes(ctx, pool)
	if err != nil {
		slog.Warn("could not check numeric search indexes", "err", err)
		return
	}
	if len(outdated) == 0 {
		return
	}
	slog.Warn("numeric search indexes are outdated; eq/ne number and quantity searches stay correct "+
		"but cannot use index-only scans. Run the upgrade script as the table owner "+
		"(see DESIGN.md, section 16)",
		"script", NumericIndexUpgradeScript, "indexes", outdated)
}
