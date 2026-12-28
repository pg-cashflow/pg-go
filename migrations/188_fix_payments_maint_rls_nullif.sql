-- Migration 188: Fix payments_maint RLS policy to wrap current_setting('app.current_property_id', true)
-- in NULLIF(..., '') before casting to uuid (same PG18 OR short-circuit fix as Migration 183).
--
-- Root cause (P-5 follow-up live PG18.7 verification):
-- Migration 069 wrote:
--   NULLIF(current_setting('app.current_property_id', true), '') IS NULL
--   OR property_id = current_setting('app.current_property_id', true)::uuid
-- PostgreSQL does not guarantee short-circuit evaluation of OR predicates; when WithinMaintTx
-- or WithinWorkerTx explicitly clears app.current_property_id = '', the planner evaluates
-- ''::uuid and raises SQLSTATE 22P02 (invalid input syntax for type uuid: "") during global
-- payments.cf_payment_id checks inside runQuarantineTx.

SET LOCAL lock_timeout = '5s';

DROP POLICY IF EXISTS payments_maint ON payments;
CREATE POLICY payments_maint ON payments
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (
        NULLIF(current_setting('app.current_property_id', true), '') IS NULL
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        NULLIF(current_setting('app.current_property_id', true), '') IS NULL
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );
