-- 152_auth_audit_events.sql
--
-- Standard: ASD-STE100
-- Purpose:
--   Create an append-only authentication security audit ledger
--   (auth_audit_events) for login, refresh rotation, replay detection,
--   logout, and session revocation outcomes.
--   Historical records survive user or property deletion (no cascading FKs).

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS auth_audit_events (
    id                    UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    event_type            TEXT        NOT NULL,
    outcome               TEXT        NOT NULL CHECK (outcome IN ('success', 'failure', 'blocked', 'not_found')),
    reason_code           TEXT,
    actor_id              UUID,
    subject_user_id       UUID,
    property_id           UUID,
    session_family_id     UUID,
    auth_method           TEXT,
    request_id            UUID,
    identity_fingerprint  TEXT,
    client_ip_fingerprint TEXT,
    metadata              JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_auth_audit_events_created_at
    ON auth_audit_events (created_at DESC);

CREATE INDEX IF NOT EXISTS idx_auth_audit_events_actor_created
    ON auth_audit_events (actor_id, created_at DESC)
    WHERE actor_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_auth_audit_events_family_created
    ON auth_audit_events (session_family_id, created_at DESC)
    WHERE session_family_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_auth_audit_events_type_created
    ON auth_audit_events (event_type, created_at DESC);

-- Append-only mutation guard (blocks UPDATE/DELETE even if grants are misconfigured).
CREATE OR REPLACE FUNCTION prevent_auth_audit_events_mutation()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'auth_audit_events is append-only; % is not allowed', TG_OP;
END;
$$;

DROP TRIGGER IF EXISTS trg_auth_audit_events_append_only ON auth_audit_events;
CREATE TRIGGER trg_auth_audit_events_append_only
    BEFORE UPDATE OR DELETE ON auth_audit_events
    FOR EACH ROW
    EXECUTE FUNCTION prevent_auth_audit_events_mutation();

-- Least-privilege grants and forced RLS.
REVOKE ALL ON auth_audit_events FROM PUBLIC;
REVOKE UPDATE, DELETE, TRUNCATE ON auth_audit_events FROM pgapp_app, pgapp_maint, pgapp_worker, pgapp_platform_ops;

GRANT INSERT, SELECT ON auth_audit_events TO pgapp_app;
GRANT SELECT ON auth_audit_events TO pgapp_maint, pgapp_platform_ops;

ALTER TABLE auth_audit_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE auth_audit_events FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS auth_audit_app_insert_only ON auth_audit_events;
CREATE POLICY auth_audit_app_insert_only
    ON auth_audit_events
    FOR INSERT
    TO pgapp_app
    WITH CHECK (true);

DROP POLICY IF EXISTS auth_audit_app_select ON auth_audit_events;
CREATE POLICY auth_audit_app_select
    ON auth_audit_events
    FOR SELECT
    TO pgapp_app
    USING (true);

DROP POLICY IF EXISTS auth_audit_maint_select ON auth_audit_events;
CREATE POLICY auth_audit_maint_select
    ON auth_audit_events
    FOR SELECT
    TO pgapp_maint
    USING (true);

DROP POLICY IF EXISTS auth_audit_platform_ops_select ON auth_audit_events;
CREATE POLICY auth_audit_platform_ops_select
    ON auth_audit_events
    FOR SELECT
    TO pgapp_platform_ops
    USING (true);
