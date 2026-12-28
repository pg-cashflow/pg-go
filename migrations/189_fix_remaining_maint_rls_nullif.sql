-- Migration 189: Fix the six remaining Migration 069 operational-table *_maint RLS policies
-- to wrap current_setting('app.current_property_id', true) in NULLIF(..., '') before casting to uuid.
--
-- Follows Migration 183 (payout_batches_maint) and Migration 188 (payments_maint).
-- Leaves historical migrations 069 and 188 and all *_app / *_platform_ops policies untouched.
--
-- Root cause:
-- Migration 069 wrote:
--   NULLIF(current_setting('app.current_property_id', true), '') IS NULL
--   OR property_id = current_setting('app.current_property_id', true)::uuid
-- PostgreSQL does not guarantee short-circuit evaluation of OR predicates; when
-- app.current_property_id is '' (empty string), the planner can evaluate ''::uuid and raise
-- SQLSTATE 22P02 (invalid input syntax for type uuid: "").
--
-- Preserves exact Migration 069 semantics:
--   - Unset (NULL) / empty ('') -> unscoped access permitted
--   - Valid UUID                -> strictly scoped to that property_id
--   - Malformed non-empty value -> fails closed with SQLSTATE 22P02

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    tbl TEXT;
    target_tables TEXT[] := ARRAY[
        'events',
        'dues',
        'tenants',
        'gateway_settlements',
        'gateway_refunds',
        'payment_reports'
    ];
BEGIN
    FOREACH tbl IN ARRAY target_tables LOOP
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I;', tbl || '_maint', tbl);
        EXECUTE format($p$
            CREATE POLICY %I ON %I
                FOR ALL TO pgapp_maint, pgapp_worker
                USING (
                    NULLIF(current_setting('app.current_property_id', true), '') IS NULL
                    OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
                )
                WITH CHECK (
                    NULLIF(current_setting('app.current_property_id', true), '') IS NULL
                    OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
                );
        $p$, tbl || '_maint', tbl);
    END LOOP;
END $$;
