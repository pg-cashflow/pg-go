-- Migration 183: Fix payout_batches_maint RLS policy to wrap current_setting('app.current_property_id', true)
-- in NULLIF(..., '') before casting to uuid.
--
-- Root cause (C-1 live PG18.7 verification):
-- Migration 118 wrote:
--   NULLIF(current_setting('app.current_property_id', true), '') IS NULL
--   OR property_id = current_setting('app.current_property_id', true)::uuid
-- PostgreSQL does not guarantee short-circuit evaluation of OR predicates; when WithinMaintTx
-- or WithinWorkerTx explicitly clears app.current_property_id = '', the planner evaluates
-- ''::uuid and raises SQLSTATE 22P02 (invalid input syntax for type uuid: "").

DROP POLICY IF EXISTS payout_batches_maint ON payout_batches;
CREATE POLICY payout_batches_maint ON payout_batches
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (
        NULLIF(current_setting('app.current_property_id', true), '') IS NULL
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        NULLIF(current_setting('app.current_property_id', true), '') IS NULL
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );
