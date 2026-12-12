-- Run with psql -X -f on an existing database as the table owner.
-- Run outside a transaction with the application's schema first in search_path.
\set ON_ERROR_STOP on

-- Serialize runs of this upgrade. The session lock is released if psql exits.
SELECT pg_advisory_lock(hashtextextended(current_schema() || ':numeric-search-indexes', 0));

CREATE TEMP TABLE numeric_search_indexes (
    name text PRIMARY KEY,
    definition text NOT NULL,
    required_columns text[] NOT NULL,
    rebuild boolean NOT NULL DEFAULT true
);

INSERT INTO numeric_search_indexes (name, definition, required_columns) VALUES
    ('idx_sp_num_range', 'ON sp_number (tenant_id, resource_type, param_name, value_low, value_high) INCLUDE (resource_id, last_updated, value)', ARRAY['value']),
    ('idx_sp_num_source', 'ON sp_number (tenant_id, resource_id, resource_type, param_name, value_low, value_high) INCLUDE (value)', ARRAY['value']),
    ('idx_sp_num_recent', 'ON sp_number (tenant_id, resource_type, param_name, last_updated DESC) INCLUDE (value_low, value_high, resource_id, value)', ARRAY['value']),
    ('idx_sp_num_value', 'ON sp_number (tenant_id, resource_type, param_name, value) INCLUDE (resource_id, last_updated, value_low, value_high)', ARRAY['value']),
    ('idx_sp_num_high', 'ON sp_number (tenant_id, resource_type, param_name, value_high) INCLUDE (value_low, resource_id, last_updated, value)', ARRAY['value']),
    ('idx_sp_qty_raw', 'ON sp_quantity (tenant_id, resource_type, param_name, value_low, value_high, system, code) INCLUDE (resource_id, last_updated, value)', ARRAY['value']),
    ('idx_sp_qty_source', 'ON sp_quantity (tenant_id, resource_id, resource_type, param_name, value_low, value_high, system, code) INCLUDE (value)', ARRAY['value']),
    ('idx_sp_qty_recent', 'ON sp_quantity (tenant_id, resource_type, param_name, last_updated DESC) INCLUDE (value_low, value_high, resource_id, system, code, value)', ARRAY['value']),
    ('idx_sp_qty_range_gist', $$ON sp_quantity USING gist (tenant_id, resource_type, param_name, numrange(value_low, value_high, '[]'))
        INCLUDE (value_low, value_high, value, resource_id, last_updated, system, code)$$,
        ARRAY['value_low', 'value_high', 'value', 'resource_id', 'last_updated', 'system', 'code']),
    ('idx_sp_comp_tokqty_code_value', 'ON sp_composite_token_quantity (tenant_id, resource_type, param_name, code, value_low, value_high) INCLUDE (resource_id, system, qty_system, qty_code, last_updated, value)', ARRAY['value']),
    ('idx_sp_comp_tokqty_range_gist', $$ON sp_composite_token_quantity USING gist (tenant_id, resource_type, param_name, code, numrange(value_low, value_high, '[]'))
        INCLUDE (value_low, value_high, value, resource_id, last_updated, system, qty_system, qty_code)$$,
        ARRAY['value_low', 'value_high', 'value', 'resource_id', 'last_updated', 'system', 'qty_system', 'qty_code']),
    ('idx_sp_comp_tokqty_recent', 'ON sp_composite_token_quantity (tenant_id, resource_type, param_name, code, last_updated DESC) INCLUDE (value_low, value_high, resource_id, system, qty_system, qty_code, value)', ARRAY['value']),
    ('idx_sp_comp_tokqty_source', 'ON sp_composite_token_quantity (tenant_id, resource_id, resource_type, param_name, code, value_low, value_high) INCLUDE (value, system, qty_system, qty_code)', ARRAY['value', 'system', 'qty_system', 'qty_code']);

-- Keep upgraded indexes on re-runs, including after an interrupted cleanup.
UPDATE numeric_search_indexes target
SET rebuild = false
FROM pg_index existing
WHERE existing.indexrelid = to_regclass(format('%I', target.name))
  AND existing.indisvalid
  AND target.required_columns <@ ARRAY(
      SELECT attname::text FROM pg_attribute
      WHERE attrelid = existing.indexrelid AND attnum > 0 AND NOT attisdropped
  );

-- An interrupted concurrent build can leave an invalid staged index. It is
-- safe to remove it because the original index has not been renamed yet.
SELECT format('DROP INDEX CONCURRENTLY IF EXISTS %I', name || '_eq_stage')
FROM numeric_search_indexes WHERE rebuild ORDER BY name
\gexec

SELECT format('CREATE INDEX CONCURRENTLY %I %s', name || '_eq_stage', definition)
FROM numeric_search_indexes WHERE rebuild ORDER BY name
\gexec

-- Keep the old indexes until all replacements have built successfully.
BEGIN;
SET LOCAL lock_timeout = '5s';
SELECT format('ALTER INDEX IF EXISTS %I RENAME TO %I', name, name || '_pre_eq')
FROM numeric_search_indexes WHERE rebuild ORDER BY name
\gexec
SELECT format('ALTER INDEX %I RENAME TO %I', name || '_eq_stage', name)
FROM numeric_search_indexes WHERE rebuild ORDER BY name
\gexec
COMMIT;

SELECT format('DROP INDEX CONCURRENTLY IF EXISTS %I', name || '_pre_eq')
FROM numeric_search_indexes ORDER BY name
\gexec

SELECT pg_advisory_unlock(hashtextextended(current_schema() || ':numeric-search-indexes', 0));
