//go:build integration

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

package db_test

import (
	"context"
	"slices"
	"testing"

	"github.com/wso2/fhir-server/internal/db"
	"github.com/wso2/fhir-server/internal/testutil"
)

func TestCreateTables_CreatesExpectedTables(t *testing.T) {
	pool := testutil.MustDB(t) // MustDB already runs CreateTables
	ctx := context.Background()

	tables := []string{
		"resources",
		"resource_history",
		"search_param_definitions",
		"sp_string",
		"sp_token",
		"sp_date",
		"sp_number",
		"sp_quantity",
		"sp_uri",
		"sp_reference",
		"ig_packages",
		"ig_profiles",
	}

	for _, tbl := range tables {
		var exists bool
		err := pool.QueryRow(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)`, tbl,
		).Scan(&exists)
		if err != nil {
			t.Fatalf("query table %q: %v", tbl, err)
		}
		if !exists {
			t.Errorf("table %q not created by CreateTables", tbl)
		}
	}
}

func TestCreateTables_Idempotent(t *testing.T) {
	pool := testutil.MustDB(t)
	ctx := context.Background()

	// MustDB already ran CreateTables once; query to confirm tables are usable.
	var n int
	err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM resources`).Scan(&n)
	if err != nil {
		t.Fatalf("query after table creation: %v", err)
	}
}

// Check coverage directly. A small fixture can legitimately get a sequential
// or bitmap scan even when the planner can use an index-only scan.
func TestCreateTables_NumericEqualityIndexes(t *testing.T) {
	pool := testutil.MustDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		indexes []string
		columns []string
	}{
		{
			[]string{"idx_sp_num_range", "idx_sp_num_high", "idx_sp_num_recent", "idx_sp_num_value"},
			[]string{"value", "value_low", "value_high", "resource_id", "last_updated"},
		},
		{
			[]string{"idx_sp_qty_raw", "idx_sp_qty_recent", "idx_sp_qty_range_gist"},
			[]string{"value", "value_low", "value_high", "resource_id", "last_updated", "system", "code"},
		},
		{
			[]string{"idx_sp_comp_tokqty_code_value", "idx_sp_comp_tokqty_recent", "idx_sp_comp_tokqty_range_gist"},
			[]string{"value", "value_low", "value_high", "resource_id", "last_updated", "system", "code", "qty_system", "qty_code"},
		},
		{
			[]string{"idx_sp_num_source", "idx_sp_qty_source", "idx_sp_comp_tokqty_source"},
			[]string{"value", "value_low", "value_high", "resource_id"},
		},
	} {
		for _, index := range tc.indexes {
			var missing []string
			err := pool.QueryRow(ctx, `SELECT ARRAY(
				SELECT unnest($2::text[])
				EXCEPT
				SELECT attname::text FROM pg_attribute
				WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped
			)`, index, tc.columns).Scan(&missing)
			if err != nil {
				t.Fatalf("%s: %v", index, err)
			}
			if len(missing) > 0 {
				t.Errorf("%s does not cover %v", index, missing)
			}
		}
	}
}

// An existing database keeps its old numeric indexes because the schema uses
// CREATE INDEX IF NOT EXISTS. Reapplying the schema must not build
// idx_sp_num_value non-concurrently there, and the startup check must report
// the indexes that still need the upgrade script.
func TestCreateTables_OutdatedNumericIndexes(t *testing.T) {
	pool := testutil.MustDB(t)
	ctx := context.Background()

	outdated, err := db.OutdatedNumericIndexes(ctx, pool)
	if err != nil {
		t.Fatalf("check fresh schema: %v", err)
	}
	if len(outdated) > 0 {
		t.Fatalf("fresh schema reports outdated indexes %v", outdated)
	}

	if _, err := pool.Exec(ctx, `
		DROP INDEX idx_sp_num_value;
		DROP INDEX idx_sp_num_range;
		CREATE INDEX idx_sp_num_range ON sp_number (tenant_id, resource_type, param_name, value_low, value_high) INCLUDE (resource_id, last_updated);`); err != nil {
		t.Fatalf("restore previous index definition: %v", err)
	}
	if err := db.CreateTables(ctx, pool); err != nil {
		t.Fatalf("reapply schema: %v", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('idx_sp_num_value') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("reapplying the schema built idx_sp_num_value on a database that has not been upgraded")
	}
	outdated, err = db.OutdatedNumericIndexes(ctx, pool)
	if err != nil {
		t.Fatalf("check previous schema: %v", err)
	}
	if !slices.Equal(outdated, []string{"idx_sp_num_range", "idx_sp_num_value"}) {
		t.Fatalf("outdated indexes = %v, want idx_sp_num_range and idx_sp_num_value", outdated)
	}

	if _, err := pool.Exec(ctx, `
		DROP INDEX idx_sp_num_range;
		CREATE INDEX idx_sp_num_range ON sp_number (tenant_id, resource_type, param_name, value_low, value_high) INCLUDE (resource_id, last_updated, value);`); err != nil {
		t.Fatalf("upgrade range index: %v", err)
	}
	if err := db.CreateTables(ctx, pool); err != nil {
		t.Fatalf("reapply schema after upgrade: %v", err)
	}
	outdated, err = db.OutdatedNumericIndexes(ctx, pool)
	if err != nil {
		t.Fatalf("check upgraded schema: %v", err)
	}
	if len(outdated) > 0 {
		t.Fatalf("upgraded schema reports outdated indexes %v", outdated)
	}
}

func TestCreateTables_SearchParamDefinitions_HasColumns(t *testing.T) {
	pool := testutil.MustDB(t)
	ctx := context.Background()

	cols := []string{"resource_type", "param_name", "param_type", "fhirpath_expr", "is_custom", "ig_source"}
	for _, col := range cols {
		var exists bool
		err := pool.QueryRow(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'search_param_definitions' AND column_name = $1
			)`, col,
		).Scan(&exists)
		if err != nil {
			t.Fatalf("query column %q: %v", col, err)
		}
		if !exists {
			t.Errorf("column %q missing from search_param_definitions", col)
		}
	}
}
