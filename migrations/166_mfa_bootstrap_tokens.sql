-- 166_mfa_bootstrap_tokens.sql
--
-- Purpose:
--   Add single-use, 15-minute, SHA-256-hashed MFA enrollment bootstrap tokens
--   bound to user_id, target_role, and (for managers) property_id so
--   first-factor-only sessions cannot self-authorize initial TOTP enrollment.

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS user_mfa_bootstrap_tokens (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    target_role TEXT NOT NULL CHECK (target_role IN ('owner', 'manager', 'platform_ops')),
    property_id UUID REFERENCES properties(id) ON DELETE CASCADE,
    token_hash  TEXT NOT NULL UNIQUE,
    issued_by   TEXT NOT NULL,
    approved_by TEXT,
    expires_at  TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ,
    revoked_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (target_role <> 'manager' OR property_id IS NOT NULL),
    CHECK (target_role <> 'platform_ops' OR (approved_by IS NOT NULL AND approved_by <> '' AND approved_by <> issued_by))
);

CREATE INDEX IF NOT EXISTS idx_user_mfa_bootstrap_tokens_user_active
    ON user_mfa_bootstrap_tokens (user_id)
    WHERE consumed_at IS NULL AND revoked_at IS NULL;

GRANT SELECT, INSERT, UPDATE ON user_mfa_bootstrap_tokens TO pgapp_app;
REVOKE ALL ON user_mfa_bootstrap_tokens FROM pgapp_worker, pgapp_platform_ops;

ALTER TABLE user_mfa_bootstrap_tokens ENABLE ROW LEVEL SECURITY;
ALTER TABLE user_mfa_bootstrap_tokens FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS user_mfa_bootstrap_tokens_app_scope ON user_mfa_bootstrap_tokens;
CREATE POLICY user_mfa_bootstrap_tokens_app_scope ON user_mfa_bootstrap_tokens
    FOR ALL TO pgapp_app
    USING (
        user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR (
            property_id IS NOT NULL
            AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
    )
    WITH CHECK (
        user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR (
            property_id IS NOT NULL
            AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
    );
