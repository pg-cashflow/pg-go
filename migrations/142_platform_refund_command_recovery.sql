SET lock_timeout = '5s';

-- Migration 142: Platform Refund Dead-Letter Command Recovery, Restricted RLS & Append-Only Audit
-- Standard: ASD-STE100

-- 1. Extend payment_commands with recovery metadata (non-rewriting, safe defaults)
ALTER TABLE payment_commands
    ADD COLUMN IF NOT EXISTS requeue_count INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_requeued_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_requeued_by UUID REFERENCES users(id) ON DELETE RESTRICT,
    ADD COLUMN IF NOT EXISTS last_requeue_reason TEXT,
    ADD COLUMN IF NOT EXISTS last_reconciled_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_reconciled_by UUID REFERENCES users(id) ON DELETE RESTRICT,
    ADD COLUMN IF NOT EXISTS last_reconcile_outcome TEXT,
    ADD COLUMN IF NOT EXISTS last_provider_status TEXT;

-- Partial index for platform refund dead-letter queue listing
CREATE INDEX IF NOT EXISTS idx_payment_commands_refund_dead_letter
    ON payment_commands (failed_at DESC NULLS LAST, id DESC)
    WHERE command_type = 'cashfree_refund_dispatch' AND status = 'dead_letter';

-- 2. Restrict app.is_platform_ops = 'true' on payment_commands strictly to command_type = 'cashfree_refund_dispatch' on SELECT/UPDATE.
--    Keep INSERT/DELETE and linked financial tables strictly property-scoped.
ALTER TABLE payment_commands ENABLE ROW LEVEL SECURITY;
ALTER TABLE payment_commands FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS payment_commands_app ON payment_commands;
DROP POLICY IF EXISTS payment_commands_app_select ON payment_commands;
DROP POLICY IF EXISTS payment_commands_app_insert ON payment_commands;
DROP POLICY IF EXISTS payment_commands_app_update ON payment_commands;
DROP POLICY IF EXISTS payment_commands_app_delete ON payment_commands;

CREATE POLICY payment_commands_app_select ON payment_commands
    FOR SELECT TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        OR (
            current_setting('app.is_platform_ops', true) = 'true'
            AND command_type = 'cashfree_refund_dispatch'
        )
    );

CREATE POLICY payment_commands_app_insert ON payment_commands
    FOR INSERT TO pgapp_app
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

CREATE POLICY payment_commands_app_update ON payment_commands
    FOR UPDATE TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        OR (
            current_setting('app.is_platform_ops', true) = 'true'
            AND command_type = 'cashfree_refund_dispatch'
        )
    )
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        OR (
            current_setting('app.is_platform_ops', true) = 'true'
            AND command_type = 'cashfree_refund_dispatch'
        )
    );

CREATE POLICY payment_commands_app_delete ON payment_commands
    FOR DELETE TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

-- Preserve full worker/maintenance access
DROP POLICY IF EXISTS payment_commands_maint ON payment_commands;
CREATE POLICY payment_commands_maint ON payment_commands
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (true)
    WITH CHECK (true);

-- 3. Append-only audit table for every refund dead-letter recovery action
CREATE TABLE IF NOT EXISTS platform_refund_recovery_audit (
    id BIGSERIAL PRIMARY KEY,
    command_id BIGINT NOT NULL REFERENCES payment_commands(id) ON DELETE RESTRICT,
    property_id UUID NOT NULL REFERENCES properties(id) ON DELETE RESTRICT,
    refund_id UUID NOT NULL REFERENCES gateway_refunds(id) ON DELETE RESTRICT,
    actor_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    action TEXT NOT NULL CHECK (action IN ('reconcile', 'requeue')),
    outcome TEXT NOT NULL CHECK (outcome IN (
        'succeeded', 'failed', 'cancelled', 'pending', 'on_hold',
        'needs_review', 'inconclusive_404', 'requeued', 'rejected'
    )),
    reason TEXT NOT NULL CHECK (char_length(trim(reason)) >= 3),
    previous_command_status TEXT NOT NULL,
    new_command_status TEXT NOT NULL,
    previous_refund_status TEXT NOT NULL,
    new_refund_status TEXT NOT NULL,
    previous_fence_token BIGINT NOT NULL,
    new_fence_token BIGINT NOT NULL,
    provider_status TEXT,
    cf_refund_id TEXT,
    refund_reference TEXT,
    x_idempotency_key TEXT,
    evidence_payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_platform_refund_recovery_audit_cmd
    ON platform_refund_recovery_audit (command_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_platform_refund_recovery_audit_refund
    ON platform_refund_recovery_audit (refund_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_platform_refund_recovery_audit_prop
    ON platform_refund_recovery_audit (property_id, created_at DESC);

CREATE OR REPLACE FUNCTION trg_platform_refund_recovery_audit_immutable()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'platform_refund_recovery_audit is append-only and cannot be updated or deleted';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_platform_refund_recovery_audit_no_mutate ON platform_refund_recovery_audit;
CREATE TRIGGER trg_platform_refund_recovery_audit_no_mutate
    BEFORE UPDATE OR DELETE ON platform_refund_recovery_audit
    FOR EACH ROW EXECUTE FUNCTION trg_platform_refund_recovery_audit_immutable();

ALTER TABLE platform_refund_recovery_audit ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_refund_recovery_audit FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS platform_refund_recovery_audit_app_select ON platform_refund_recovery_audit;
CREATE POLICY platform_refund_recovery_audit_app_select ON platform_refund_recovery_audit
    FOR SELECT TO pgapp_app
    USING (
        current_setting('app.is_platform_ops', true) = 'true'
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS platform_refund_recovery_audit_app_insert ON platform_refund_recovery_audit;
CREATE POLICY platform_refund_recovery_audit_app_insert ON platform_refund_recovery_audit
    FOR INSERT TO pgapp_app
    WITH CHECK (
        current_setting('app.is_platform_ops', true) = 'true'
        OR property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS platform_refund_recovery_audit_maint ON platform_refund_recovery_audit;
CREATE POLICY platform_refund_recovery_audit_maint ON platform_refund_recovery_audit
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (true)
    WITH CHECK (true);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_app') THEN
        REVOKE UPDATE, DELETE, TRUNCATE ON platform_refund_recovery_audit FROM pgapp_app;
        GRANT SELECT, INSERT ON platform_refund_recovery_audit TO pgapp_app;
        GRANT USAGE, SELECT ON SEQUENCE platform_refund_recovery_audit_id_seq TO pgapp_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_maint') THEN
        REVOKE UPDATE, DELETE, TRUNCATE ON platform_refund_recovery_audit FROM pgapp_maint;
        GRANT SELECT, INSERT ON platform_refund_recovery_audit TO pgapp_maint;
        GRANT USAGE, SELECT ON SEQUENCE platform_refund_recovery_audit_id_seq TO pgapp_maint;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_worker') THEN
        REVOKE UPDATE, DELETE, TRUNCATE ON platform_refund_recovery_audit FROM pgapp_worker;
        GRANT SELECT, INSERT ON platform_refund_recovery_audit TO pgapp_worker;
        GRANT USAGE, SELECT ON SEQUENCE platform_refund_recovery_audit_id_seq TO pgapp_worker;
    END IF;
END $$;
