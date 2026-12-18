-- 165_privileged_totp_mfa.sql
--
-- Purpose:
--   Add TOTP MFA enrollment, single-use hashed recovery codes, cross-replica
--   TOTP replay protection (last_used_step), rate-limit lockout state, and
--   session-family MFA elevation persistence for privileged roles
--   (owner, manager, platform_ops).

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS user_mfa_totp (
    user_id           UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    secret_ciphertext BYTEA NOT NULL,
    enabled           BOOLEAN NOT NULL DEFAULT false,
    enrolled_at       TIMESTAMPTZ,
    last_used_step    BIGINT NOT NULL DEFAULT 0,
    failed_attempts   INT NOT NULL DEFAULT 0,
    locked_until      TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS user_mfa_recovery_codes (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash  TEXT NOT NULL,
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, code_hash)
);

CREATE INDEX IF NOT EXISTS idx_user_mfa_recovery_codes_user_unused
    ON user_mfa_recovery_codes (user_id)
    WHERE used_at IS NULL;

CREATE TABLE IF NOT EXISTS session_mfa_elevations (
    family_id   UUID PRIMARY KEY,
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    method      TEXT NOT NULL CHECK (method IN ('totp', 'recovery_code')),
    verified_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at  TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_session_mfa_elevations_user_id
    ON session_mfa_elevations (user_id);

-- Grants: pgapp_app needs CRUD within RLS; pgapp_worker needs no access to MFA secrets.
GRANT SELECT, INSERT, UPDATE, DELETE ON user_mfa_totp TO pgapp_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON user_mfa_recovery_codes TO pgapp_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON session_mfa_elevations TO pgapp_app;

REVOKE ALL ON user_mfa_totp FROM pgapp_worker, pgapp_platform_ops;
REVOKE ALL ON user_mfa_recovery_codes FROM pgapp_worker, pgapp_platform_ops;
REVOKE ALL ON session_mfa_elevations FROM pgapp_worker, pgapp_platform_ops;

-- Enable & FORCE Row Level Security (fail-closed on app.current_user_id).
ALTER TABLE user_mfa_totp ENABLE ROW LEVEL SECURITY;
ALTER TABLE user_mfa_totp FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS user_mfa_totp_app_self ON user_mfa_totp;
CREATE POLICY user_mfa_totp_app_self ON user_mfa_totp
    FOR ALL TO pgapp_app
    USING (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid)
    WITH CHECK (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid);

ALTER TABLE user_mfa_recovery_codes ENABLE ROW LEVEL SECURITY;
ALTER TABLE user_mfa_recovery_codes FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS user_mfa_recovery_codes_app_self ON user_mfa_recovery_codes;
CREATE POLICY user_mfa_recovery_codes_app_self ON user_mfa_recovery_codes
    FOR ALL TO pgapp_app
    USING (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid)
    WITH CHECK (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid);

ALTER TABLE session_mfa_elevations ENABLE ROW LEVEL SECURITY;
ALTER TABLE session_mfa_elevations FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS session_mfa_elevations_app_self ON session_mfa_elevations;
CREATE POLICY session_mfa_elevations_app_self ON session_mfa_elevations
    FOR ALL TO pgapp_app
    USING (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid)
    WITH CHECK (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid);
