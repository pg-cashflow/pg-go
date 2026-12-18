-- 167_mfa_bootstrap_hardening.sql
--
-- Purpose:
--   1. C2-AUTH-01-E: Persist authoritative Firebase UIDs and verified email snapshots
--      for bootstrap token issuers and two-person approvers.
--   2. C2-AUTH-01-G: Restrict user_mfa_bootstrap_tokens RLS strictly to the target user
--      (removing same-property cross-user access) and provide a narrowly-scoped
--      SECURITY DEFINER function for MFA-verified owners to issue manager bootstrap tokens.

SET LOCAL lock_timeout = '5s';

ALTER TABLE user_mfa_bootstrap_tokens
    ADD COLUMN IF NOT EXISTS issuer_uid     TEXT,
    ADD COLUMN IF NOT EXISTS issuer_email   TEXT,
    ADD COLUMN IF NOT EXISTS approver_uid   TEXT,
    ADD COLUMN IF NOT EXISTS approver_email TEXT;

-- Narrow RLS strictly to target user_id (no property_id OR clause).
DROP POLICY IF EXISTS user_mfa_bootstrap_tokens_app_scope ON user_mfa_bootstrap_tokens;
CREATE POLICY user_mfa_bootstrap_tokens_app_scope ON user_mfa_bootstrap_tokens
    FOR ALL TO pgapp_app
    USING (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid)
    WITH CHECK (user_id = NULLIF(current_setting('app.current_user_id', true), '')::uuid);

-- Allow pgapp_auth_writer to insert manager bootstrap tokens on behalf of an authenticated owner.
GRANT INSERT ON user_mfa_bootstrap_tokens TO pgapp_auth_writer;

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
SET LOCAL ROLE pgapp_auth_writer;

CREATE OR REPLACE FUNCTION mfa_create_manager_bootstrap_token(
    p_manager_id  UUID,
    p_property_id UUID,
    p_token_hash  TEXT,
    p_issued_by   TEXT,
    p_expires_at  TIMESTAMPTZ
)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_actor_id   UUID := NULLIF(current_setting('app.current_user_id', true), '')::uuid;
    v_actor_role TEXT := NULLIF(current_setting('app.current_role', true), '');
    v_actor_prop UUID := NULLIF(current_setting('app.current_property_id', true), '')::uuid;
    v_mgr_role   TEXT;
    v_mgr_prop   UUID;
BEGIN
    IF v_actor_id IS NULL OR v_actor_role IS DISTINCT FROM 'owner' THEN
        RAISE EXCEPTION 'mfa_create_manager_bootstrap_token: owner role required'
            USING ERRCODE = '42501';
    END IF;
    IF p_property_id IS NULL OR v_actor_prop IS NULL OR p_property_id <> v_actor_prop THEN
        RAISE EXCEPTION 'mfa_create_manager_bootstrap_token: property scope mismatch'
            USING ERRCODE = '42501';
    END IF;

    SELECT role::text, property_id
    INTO v_mgr_role, v_mgr_prop
    FROM public.users
    WHERE id = p_manager_id;

    IF NOT FOUND OR v_mgr_role <> 'manager' OR v_mgr_prop IS DISTINCT FROM p_property_id THEN
        RAISE EXCEPTION 'mfa_create_manager_bootstrap_token: target user is not a manager of property %', p_property_id
            USING ERRCODE = '42501';
    END IF;

    INSERT INTO public.user_mfa_bootstrap_tokens (
        user_id, target_role, property_id, token_hash, issued_by, issuer_uid, expires_at
    ) VALUES (
        p_manager_id, 'manager', p_property_id, p_token_hash, p_issued_by, v_actor_id::text, p_expires_at
    );
END;
$$;

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;

REVOKE ALL ON FUNCTION mfa_create_manager_bootstrap_token(UUID, UUID, TEXT, TEXT, TIMESTAMPTZ) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION mfa_create_manager_bootstrap_token(UUID, UUID, TEXT, TEXT, TIMESTAMPTZ) TO pgapp_app;
