-- 169_mfa_bootstrap_privs_and_audit_columns.sql
--
-- Purpose:
--   1. C2-AUTH-01-E-DB-01: Grant narrow column-level SELECT (disabled_at) on public.users
--      to pgapp_auth_writer so SECURITY DEFINER functions owned by pgapp_auth_writer can
--      check user active status without unrestricted SELECT on public.users.
--   2. C2-AUTH-01-AUDIT-01: Separate application user UUIDs (issuer_user_id, approver_user_id)
--      from Firebase UIDs (issuer_firebase_uid, approver_firebase_uid) on
--      public.user_mfa_bootstrap_tokens while preserving legacy columns.

SET LOCAL lock_timeout = '5s';

-- 1. Narrow column privilege for pgapp_auth_writer (C2-AUTH-01-E-DB-01).
GRANT SELECT (disabled_at) ON public.users TO pgapp_auth_writer;

-- 2. Typed issuer/approver identity columns (C2-AUTH-01-AUDIT-01).
ALTER TABLE public.user_mfa_bootstrap_tokens
    ADD COLUMN IF NOT EXISTS issuer_user_id        UUID REFERENCES public.users(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS issuer_firebase_uid   TEXT,
    ADD COLUMN IF NOT EXISTS approver_user_id      UUID REFERENCES public.users(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS approver_firebase_uid TEXT;

-- Backfill only where provenance is unambiguous:
--   - Manager tokens issued by an owner store a user UUID in issued_by / issuer_uid.
--   - Admin CLI tokens (owner / platform_ops) store Firebase UIDs in issuer_uid / approver_uid.
UPDATE public.user_mfa_bootstrap_tokens
SET issuer_user_id = issuer_uid::uuid
WHERE target_role = 'manager'
  AND issuer_user_id IS NULL
  AND issuer_uid ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
  AND EXISTS (SELECT 1 FROM public.users u WHERE u.id = issuer_uid::uuid);

UPDATE public.user_mfa_bootstrap_tokens
SET issuer_firebase_uid = COALESCE(issuer_firebase_uid, NULLIF(issuer_uid, '')),
    approver_firebase_uid = COALESCE(approver_firebase_uid, NULLIF(approver_uid, ''))
WHERE target_role IN ('owner', 'platform_ops')
  AND (issuer_firebase_uid IS NULL OR (approver_uid IS NOT NULL AND approver_firebase_uid IS NULL));

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
SET LOCAL ROLE pgapp_auth_writer;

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
    v_db_role          TEXT;
    v_db_prop          UUID;
    v_token_id         UUID;
    v_issuer_user_id   UUID;
    v_approver_user_id UUID;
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

    SELECT u.id INTO v_issuer_user_id
    FROM public.users u
    WHERE u.firebase_uid = p_issuer_uid
    LIMIT 1;

    IF NULLIF(BTRIM(p_approver_uid), '') IS NOT NULL THEN
        SELECT u.id INTO v_approver_user_id
        FROM public.users u
        WHERE u.firebase_uid = p_approver_uid
        LIMIT 1;
    END IF;

    UPDATE public.user_mfa_bootstrap_tokens
    SET revoked_at = NOW()
    WHERE user_id = p_user_id
      AND consumed_at IS NULL
      AND revoked_at IS NULL;

    INSERT INTO public.user_mfa_bootstrap_tokens (
        user_id, target_role, property_id, token_hash,
        issued_by, approved_by,
        issuer_uid, issuer_email, approver_uid, approver_email,
        issuer_user_id, issuer_firebase_uid, approver_user_id, approver_firebase_uid,
        expires_at
    ) VALUES (
        p_user_id, p_target_role, p_property_id, p_token_hash,
        p_issuer_uid, NULLIF(p_approver_uid, ''),
        p_issuer_uid, NULLIF(p_issuer_email, ''), NULLIF(p_approver_uid, ''), NULLIF(p_approver_email, ''),
        v_issuer_user_id, p_issuer_uid, v_approver_user_id, NULLIF(p_approver_uid, ''),
        p_expires_at
    )
    RETURNING id INTO v_token_id;

    INSERT INTO public.auth_audit_events (
        event_type, outcome, actor_id, subject_user_id, property_id, auth_method, metadata
    ) VALUES (
        'auth.mfa.bootstrap_admin_issue',
        'success',
        v_issuer_user_id,
        p_user_id,
        p_property_id,
        'firebase_cli',
        jsonb_build_object(
            'issuance_id', v_token_id,
            'target_user', p_user_id,
            'target_role', p_target_role,
            'issuer_user_id', v_issuer_user_id,
            'issuer_firebase_uid', p_issuer_uid,
            'approver_user_id', v_approver_user_id,
            'approver_firebase_uid', NULLIF(p_approver_uid, ''),
            'expires_at', p_expires_at
        )
    );

    RETURN v_token_id;
END;
$$;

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
    v_user_id               UUID;
    v_target_role           TEXT;
    v_property_id           UUID;
    v_issuer_user_id        UUID;
    v_issuer_firebase_uid   TEXT;
    v_approver_user_id      UUID;
    v_approver_firebase_uid TEXT;
    v_expires_at            TIMESTAMPTZ;
BEGIN
    UPDATE public.user_mfa_bootstrap_tokens
    SET revoked_at = COALESCE(revoked_at, NOW())
    WHERE id = p_token_id
      AND consumed_at IS NULL
    RETURNING user_id, target_role, property_id,
              issuer_user_id, issuer_firebase_uid, approver_user_id, approver_firebase_uid, expires_at
    INTO v_user_id, v_target_role, v_property_id,
         v_issuer_user_id, v_issuer_firebase_uid, v_approver_user_id, v_approver_firebase_uid, v_expires_at;

    IF NOT FOUND THEN
        RETURN FALSE;
    END IF;

    INSERT INTO public.auth_audit_events (
        event_type, outcome, reason_code, actor_id, subject_user_id, property_id, auth_method, metadata
    ) VALUES (
        'auth.mfa.bootstrap_admin_revoke',
        'success',
        COALESCE(NULLIF(BTRIM(p_reason), ''), 'delivery_failed'),
        v_issuer_user_id,
        v_user_id,
        v_property_id,
        'firebase_cli',
        jsonb_build_object(
            'issuance_id', p_token_id,
            'target_user', v_user_id,
            'target_role', v_target_role,
            'issuer_user_id', v_issuer_user_id,
            'issuer_firebase_uid', v_issuer_firebase_uid,
            'approver_user_id', v_approver_user_id,
            'approver_firebase_uid', v_approver_firebase_uid,
            'expires_at', v_expires_at
        )
    );

    RETURN TRUE;
END;
$$;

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
    v_user_id               UUID;
    v_target_role           TEXT;
    v_property_id           UUID;
    v_issuer_user_id        UUID;
    v_issuer_firebase_uid   TEXT;
    v_approver_user_id      UUID;
    v_approver_firebase_uid TEXT;
    v_expires_at            TIMESTAMPTZ;
BEGIN
    SELECT user_id, target_role, property_id,
           issuer_user_id, issuer_firebase_uid, approver_user_id, approver_firebase_uid, expires_at
    INTO v_user_id, v_target_role, v_property_id,
         v_issuer_user_id, v_issuer_firebase_uid, v_approver_user_id, v_approver_firebase_uid, v_expires_at
    FROM public.user_mfa_bootstrap_tokens
    WHERE id = p_token_id;

    INSERT INTO public.auth_audit_events (
        event_type, outcome, actor_id, subject_user_id, property_id, auth_method, metadata
    ) VALUES (
        'auth.mfa.bootstrap_delivery',
        CASE WHEN p_delivery_outcome = 'success' THEN 'success' ELSE 'failure' END,
        v_issuer_user_id,
        v_user_id,
        v_property_id,
        'firebase_cli',
        jsonb_build_object(
            'issuance_id', p_token_id,
            'target_user', v_user_id,
            'target_role', v_target_role,
            'issuer_user_id', v_issuer_user_id,
            'issuer_firebase_uid', v_issuer_firebase_uid,
            'approver_user_id', v_approver_user_id,
            'approver_firebase_uid', v_approver_firebase_uid,
            'expires_at', v_expires_at,
            'delivery_method', COALESCE(NULLIF(BTRIM(p_delivery_method), ''), 'unknown'),
            'delivery_outcome', COALESCE(NULLIF(BTRIM(p_delivery_outcome), ''), 'unknown'),
            'revocation_outcome', COALESCE(NULLIF(BTRIM(p_revocation_outcome), ''), 'not_applicable')
        )
    );
END;
$$;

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
        user_id, target_role, property_id, token_hash, issued_by, issuer_user_id, expires_at
    ) VALUES (
        p_manager_id, 'manager', p_property_id, p_token_hash, p_issued_by, v_actor_id, p_expires_at
    );
END;
$$;

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;

REVOKE ALL ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_revoke_admin_bootstrap_token(UUID, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_revoke_admin_bootstrap_token(UUID, TEXT) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_record_bootstrap_delivery_audit(UUID, TEXT, TEXT, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_record_bootstrap_delivery_audit(UUID, TEXT, TEXT, TEXT) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_create_manager_bootstrap_token(UUID, UUID, TEXT, TEXT, TIMESTAMPTZ) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_create_manager_bootstrap_token(UUID, UUID, TEXT, TEXT, TIMESTAMPTZ) TO pgapp_app;
