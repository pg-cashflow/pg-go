-- 168_mfa_bootstrap_maint_functions.sql
--
-- Purpose:
--   1. C2-AUTH-01-E-DB: Provide narrowly scoped SECURITY DEFINER functions owned by
--      pgapp_auth_writer and executable only by pgapp_maint so cmd/mfa-bootstrap
--      operates strictly under pgapp_maint without BYPASSRLS or direct table access.
--   2. C2-AUTH-01-E-SECRET: Support token revocation and structured audit logging
--      when secure token delivery fails.
--   3. Concurrency: Enforce at most one active (unconsumed, unrevoked) bootstrap
--      token per user across both admin CLI and owner manager issuance.

SET LOCAL lock_timeout = '5s';

-- Allow pgapp_auth_writer to revoke prior active tokens and record bootstrap audits.
GRANT SELECT, INSERT, UPDATE ON public.user_mfa_bootstrap_tokens TO pgapp_auth_writer;
GRANT INSERT ON public.auth_audit_events TO pgapp_auth_writer;

-- Revoke any duplicate active tokens before creating the partial unique index.
WITH ranked AS (
    SELECT id,
           ROW_NUMBER() OVER (PARTITION BY user_id ORDER BY created_at DESC, id DESC) AS rn
    FROM public.user_mfa_bootstrap_tokens
    WHERE consumed_at IS NULL AND revoked_at IS NULL
)
UPDATE public.user_mfa_bootstrap_tokens t
SET revoked_at = NOW()
FROM ranked r
WHERE t.id = r.id AND r.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS uq_user_mfa_bootstrap_tokens_one_active_per_user
    ON public.user_mfa_bootstrap_tokens (user_id)
    WHERE consumed_at IS NULL AND revoked_at IS NULL;

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
SET LOCAL ROLE pgapp_auth_writer;

-- 1. Lookup an administrator account by Firebase UID (for CLI issuer/approver verification).
CREATE OR REPLACE FUNCTION public.mfa_lookup_admin_by_firebase_uid(
    p_firebase_uid TEXT
)
RETURNS TABLE (
    user_id   UUID,
    email     TEXT,
    role      TEXT,
    is_active BOOLEAN
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_firebase_uid IS NULL OR BTRIM(p_firebase_uid) = '' THEN
        RETURN;
    END IF;

    RETURN QUERY
    SELECT u.id,
           COALESCE(u.email, ''),
           u.role::text,
           (u.disabled_at IS NULL)
    FROM public.users u
    WHERE u.firebase_uid = p_firebase_uid
    LIMIT 1;
END;
$$;

-- 2. Lookup an active bootstrap target user and its role/property scope.
CREATE OR REPLACE FUNCTION public.mfa_lookup_bootstrap_target(
    p_user_id UUID
)
RETURNS TABLE (
    user_id     UUID,
    role        TEXT,
    property_id UUID
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_user_id IS NULL THEN
        RETURN;
    END IF;

    RETURN QUERY
    SELECT u.id,
           u.role::text,
           u.property_id
    FROM public.users u
    WHERE u.id = p_user_id
      AND u.disabled_at IS NULL
    LIMIT 1;
END;
$$;

-- 3. Create an owner or platform_ops bootstrap token atomically, revoking any prior active token.
CREATE OR REPLACE FUNCTION public.mfa_create_admin_bootstrap_token(
    p_user_id        UUID,
    p_target_role    TEXT,
    p_property_id    UUID,
    p_token_hash     TEXT,
    p_issuer_uid     TEXT,
    p_issuer_email   TEXT,
    p_approver_uid   TEXT,
    p_approver_email TEXT,
    p_expires_at     TIMESTAMPTZ
)
RETURNS UUID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_db_role  TEXT;
    v_db_prop  UUID;
    v_token_id UUID;
BEGIN
    IF p_target_role NOT IN ('owner', 'platform_ops') THEN
        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: restricted to owner and platform_ops'
            USING ERRCODE = '42501';
    END IF;
    IF p_issuer_uid IS NULL OR BTRIM(p_issuer_uid) = '' THEN
        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: issuer_uid is required'
            USING ERRCODE = '42501';
    END IF;
    IF p_token_hash IS NULL OR BTRIM(p_token_hash) = '' THEN
        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: token_hash is required'
            USING ERRCODE = '22023';
    END IF;
    IF p_target_role = 'platform_ops' THEN
        IF p_approver_uid IS NULL OR BTRIM(p_approver_uid) = '' OR p_approver_uid = p_issuer_uid THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: distinct approver_uid required for platform_ops'
                USING ERRCODE = '42501';
        END IF;
    END IF;

    PERFORM pg_advisory_xact_lock(hashtext(p_user_id::text));

    SELECT u.role::text, u.property_id
    INTO v_db_role, v_db_prop
    FROM public.users u
    WHERE u.id = p_user_id
      AND u.disabled_at IS NULL;

    IF NOT FOUND OR v_db_role IS DISTINCT FROM p_target_role OR v_db_prop IS DISTINCT FROM p_property_id THEN
        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: active target user mismatch'
            USING ERRCODE = '42501';
    END IF;

    UPDATE public.user_mfa_bootstrap_tokens
    SET revoked_at = NOW()
    WHERE user_id = p_user_id
      AND consumed_at IS NULL
      AND revoked_at IS NULL;

    INSERT INTO public.user_mfa_bootstrap_tokens (
        user_id, target_role, property_id, token_hash,
        issued_by, approved_by, issuer_uid, issuer_email, approver_uid, approver_email, expires_at
    ) VALUES (
        p_user_id, p_target_role, p_property_id, p_token_hash,
        p_issuer_uid, NULLIF(p_approver_uid, ''), p_issuer_uid, NULLIF(p_issuer_email, ''),
        NULLIF(p_approver_uid, ''), NULLIF(p_approver_email, ''), p_expires_at
    )
    RETURNING id INTO v_token_id;

    INSERT INTO public.auth_audit_events (
        event_type, outcome, subject_user_id, property_id, auth_method, metadata
    ) VALUES (
        'auth.mfa.bootstrap_admin_issue',
        'success',
        p_user_id,
        p_property_id,
        'firebase_cli',
        jsonb_build_object(
            'issuance_id', v_token_id,
            'target_user', p_user_id,
            'target_role', p_target_role,
            'issuer_uid', p_issuer_uid,
            'approver_uid', NULLIF(p_approver_uid, ''),
            'expires_at', p_expires_at
        )
    );

    RETURN v_token_id;
END;
$$;

-- 4. Revoke an unconsumed admin bootstrap token (e.g. when secure delivery fails).
CREATE OR REPLACE FUNCTION public.mfa_revoke_admin_bootstrap_token(
    p_token_id UUID,
    p_reason   TEXT
)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_user_id      UUID;
    v_target_role  TEXT;
    v_property_id  UUID;
    v_issuer_uid   TEXT;
    v_approver_uid TEXT;
    v_expires_at   TIMESTAMPTZ;
BEGIN
    UPDATE public.user_mfa_bootstrap_tokens
    SET revoked_at = COALESCE(revoked_at, NOW())
    WHERE id = p_token_id
      AND consumed_at IS NULL
    RETURNING user_id, target_role, property_id, issuer_uid, approver_uid, expires_at
    INTO v_user_id, v_target_role, v_property_id, v_issuer_uid, v_approver_uid, v_expires_at;

    IF NOT FOUND THEN
        RETURN FALSE;
    END IF;

    INSERT INTO public.auth_audit_events (
        event_type, outcome, reason_code, subject_user_id, property_id, auth_method, metadata
    ) VALUES (
        'auth.mfa.bootstrap_admin_revoke',
        'success',
        COALESCE(NULLIF(BTRIM(p_reason), ''), 'delivery_failed'),
        v_user_id,
        v_property_id,
        'firebase_cli',
        jsonb_build_object(
            'issuance_id', p_token_id,
            'target_user', v_user_id,
            'target_role', v_target_role,
            'issuer_uid', v_issuer_uid,
            'approver_uid', v_approver_uid,
            'expires_at', v_expires_at
        )
    );

    RETURN TRUE;
END;
$$;

-- 5. Record the delivery outcome for an admin bootstrap token (never contains plaintext token).
CREATE OR REPLACE FUNCTION public.mfa_record_bootstrap_delivery_audit(
    p_token_id           UUID,
    p_delivery_method    TEXT,
    p_delivery_outcome   TEXT,
    p_revocation_outcome TEXT
)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_user_id      UUID;
    v_target_role  TEXT;
    v_property_id  UUID;
    v_issuer_uid   TEXT;
    v_approver_uid TEXT;
    v_expires_at   TIMESTAMPTZ;
BEGIN
    SELECT user_id, target_role, property_id, issuer_uid, approver_uid, expires_at
    INTO v_user_id, v_target_role, v_property_id, v_issuer_uid, v_approver_uid, v_expires_at
    FROM public.user_mfa_bootstrap_tokens
    WHERE id = p_token_id;

    INSERT INTO public.auth_audit_events (
        event_type, outcome, subject_user_id, property_id, auth_method, metadata
    ) VALUES (
        'auth.mfa.bootstrap_delivery',
        CASE WHEN p_delivery_outcome = 'success' THEN 'success' ELSE 'failure' END,
        v_user_id,
        v_property_id,
        'firebase_cli',
        jsonb_build_object(
            'issuance_id', p_token_id,
            'target_user', v_user_id,
            'target_role', v_target_role,
            'issuer_uid', v_issuer_uid,
            'approver_uid', v_approver_uid,
            'expires_at', v_expires_at,
            'delivery_method', COALESCE(NULLIF(BTRIM(p_delivery_method), ''), 'unknown'),
            'delivery_outcome', COALESCE(NULLIF(BTRIM(p_delivery_outcome), ''), 'unknown'),
            'revocation_outcome', COALESCE(NULLIF(BTRIM(p_revocation_outcome), ''), 'not_applicable')
        )
    );
END;
$$;

-- 6. Harden mfa_create_manager_bootstrap_token to atomically revoke any prior active token for the manager.
CREATE OR REPLACE FUNCTION public.mfa_create_manager_bootstrap_token(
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

    PERFORM pg_advisory_xact_lock(hashtext(p_manager_id::text));

    SELECT u.role::text, u.property_id
    INTO v_mgr_role, v_mgr_prop
    FROM public.users u
    WHERE u.id = p_manager_id
      AND u.disabled_at IS NULL;

    IF NOT FOUND OR v_mgr_role <> 'manager' OR v_mgr_prop IS DISTINCT FROM p_property_id THEN
        RAISE EXCEPTION 'mfa_create_manager_bootstrap_token: target user is not an active manager of property %', p_property_id
            USING ERRCODE = '42501';
    END IF;

    UPDATE public.user_mfa_bootstrap_tokens
    SET revoked_at = NOW()
    WHERE user_id = p_manager_id
      AND consumed_at IS NULL
      AND revoked_at IS NULL;

    INSERT INTO public.user_mfa_bootstrap_tokens (
        user_id, target_role, property_id, token_hash, issued_by, issuer_uid, expires_at
    ) VALUES (
        p_manager_id, 'manager', p_property_id, p_token_hash, p_issued_by, v_actor_id::text, p_expires_at
    );
END;
$$;

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;

REVOKE ALL ON FUNCTION public.mfa_lookup_admin_by_firebase_uid(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_lookup_admin_by_firebase_uid(TEXT) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_lookup_bootstrap_target(UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_lookup_bootstrap_target(UUID) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_revoke_admin_bootstrap_token(UUID, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_revoke_admin_bootstrap_token(UUID, TEXT) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_record_bootstrap_delivery_audit(UUID, TEXT, TEXT, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_record_bootstrap_delivery_audit(UUID, TEXT, TEXT, TEXT) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_create_manager_bootstrap_token(UUID, UUID, TEXT, TEXT, TIMESTAMPTZ) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_create_manager_bootstrap_token(UUID, UUID, TEXT, TEXT, TIMESTAMPTZ) TO pgapp_app;
