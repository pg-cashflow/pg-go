-- 170_mfa_bootstrap_canonical_identity.sql
--
-- Purpose:
--   1. C2-AUTH-01-E-ID-01: Resolve maintenance CLI Firebase identities through canonical
--      public.user_identities (matching firebase_project_id, rejecting revoked identities
--      before any legacy users.firebase_uid fallback, and rejecting ambiguous matches).
--   2. C2-AUTH-01-E-FAILOPEN: Enforce atomic one-time initial-owner bootstrap eligibility
--      in PostgreSQL via advisory lock + public.mfa_bootstrap_state.

SET LOCAL lock_timeout = '5s';

-- Grant narrow column-level SELECT on user_identities to pgapp_auth_writer.
GRANT SELECT (user_id, firebase_project_id, firebase_uid, status, created_at)
    ON public.user_identities TO pgapp_auth_writer;

-- One-time initial-owner bootstrap marker (prevents concurrent or repeated initial bootstrap).
CREATE TABLE IF NOT EXISTS public.mfa_bootstrap_state (
    id                            INTEGER PRIMARY KEY CHECK (id = 1),
    initial_owner_bootstrapped_at TIMESTAMPTZ,
    target_user_id                UUID REFERENCES public.users(id) ON DELETE SET NULL,
    issuer_firebase_uid           TEXT
);

REVOKE ALL ON public.mfa_bootstrap_state FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON public.mfa_bootstrap_state TO pgapp_auth_writer;

-- Drop old signatures so pgapp_maint cannot invoke un-scoped variants.
DROP FUNCTION IF EXISTS public.mfa_lookup_admin_by_firebase_uid(TEXT);
DROP FUNCTION IF EXISTS public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ);

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
SET LOCAL ROLE pgapp_auth_writer;

-- Canonical Firebase identity resolver shared by lookup, issuer, and approver checks.
CREATE OR REPLACE FUNCTION public.mfa_resolve_firebase_identity(
    p_firebase_project_id TEXT,
    p_firebase_uid        TEXT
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
DECLARE
    v_proj           TEXT := BTRIM(COALESCE(p_firebase_project_id, ''));
    v_has_revoked    BOOLEAN := FALSE;
    v_active_count   INTEGER := 0;
    v_legacy_count   INTEGER := 0;
BEGIN
    IF p_firebase_uid IS NULL OR BTRIM(p_firebase_uid) = '' THEN
        RETURN;
    END IF;

    -- 1. Check canonical user_identities within the configured Firebase project (or legacy '' project).
    SELECT EXISTS (
               SELECT 1
               FROM public.user_identities ui
               WHERE ui.firebase_uid = p_firebase_uid
                 AND (v_proj = '' OR ui.firebase_project_id = v_proj OR ui.firebase_project_id = '')
                 AND ui.status <> 'active'
           ),
           COUNT(DISTINCT ui.user_id) FILTER (WHERE ui.status = 'active')
    INTO v_has_revoked, v_active_count
    FROM public.user_identities ui
    WHERE ui.firebase_uid = p_firebase_uid
      AND (v_proj = '' OR ui.firebase_project_id = v_proj OR ui.firebase_project_id = '');

    -- Revoked identity must never fall back to legacy users.firebase_uid.
    IF v_has_revoked THEN
        RETURN;
    END IF;

    IF v_active_count > 1 THEN
        RAISE EXCEPTION 'mfa_resolve_firebase_identity: ambiguous active identity for firebase_uid'
            USING ERRCODE = '42501';
    END IF;

    IF v_active_count = 1 THEN
        RETURN QUERY
        SELECT u.id,
               COALESCE(u.email, ''),
               u.role::text,
               (u.disabled_at IS NULL)
        FROM public.user_identities ui
        JOIN public.users u ON u.id = ui.user_id
        WHERE ui.firebase_uid = p_firebase_uid
          AND ui.status = 'active'
          AND (v_proj = '' OR ui.firebase_project_id = v_proj OR ui.firebase_project_id = '')
        ORDER BY (ui.firebase_project_id = v_proj) DESC, ui.created_at DESC
        LIMIT 1;
        RETURN;
    END IF;

    -- 2. Legacy fallback only when no canonical user_identities record exists for this project/UID.
    --    If any user_identities record exists for another project only, do NOT fall back if ambiguous.
    IF EXISTS (SELECT 1 FROM public.user_identities ui WHERE ui.firebase_uid = p_firebase_uid) THEN
        RETURN;
    END IF;

    SELECT COUNT(*)
    INTO v_legacy_count
    FROM public.users u
    WHERE u.firebase_uid = p_firebase_uid;

    IF v_legacy_count > 1 THEN
        RAISE EXCEPTION 'mfa_resolve_firebase_identity: ambiguous legacy users.firebase_uid'
            USING ERRCODE = '42501';
    END IF;

    IF v_legacy_count = 1 THEN
        RETURN QUERY
        SELECT u.id,
               COALESCE(u.email, ''),
               u.role::text,
               (u.disabled_at IS NULL)
        FROM public.users u
        WHERE u.firebase_uid = p_firebase_uid
        LIMIT 1;
    END IF;
END;
$$;

-- 1. Project-scoped canonical admin lookup for cmd/mfa-bootstrap.
CREATE OR REPLACE FUNCTION public.mfa_lookup_admin_by_firebase_uid(
    p_firebase_project_id TEXT,
    p_firebase_uid        TEXT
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
    RETURN QUERY
    SELECT r.user_id, r.email, r.role, r.is_active
    FROM public.mfa_resolve_firebase_identity(p_firebase_project_id, p_firebase_uid) r;
END;
$$;

-- 2. Create an owner or platform_ops bootstrap token with canonical identity resolution
--    and atomic one-time initial-owner bootstrap enforcement.
CREATE OR REPLACE FUNCTION public.mfa_create_admin_bootstrap_token(
    p_user_id                 UUID,
    p_target_role             TEXT,
    p_property_id             UUID,
    p_token_hash              TEXT,
    p_firebase_project_id     TEXT,
    p_issuer_uid              TEXT,
    p_issuer_email            TEXT,
    p_approver_uid            TEXT,
    p_approver_email          TEXT,
    p_expires_at              TIMESTAMPTZ,
    p_initial_owner_bootstrap BOOLEAN DEFAULT FALSE
)
RETURNS UUID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_proj             TEXT := BTRIM(COALESCE(p_firebase_project_id, ''));
    v_db_role          TEXT;
    v_db_prop          UUID;
    v_token_id         UUID;
    v_issuer_user_id   UUID;
    v_issuer_role      TEXT;
    v_issuer_active    BOOLEAN;
    v_approver_user_id UUID;
    v_approver_role    TEXT;
    v_approver_active  BOOLEAN;
    v_boot_at          TIMESTAMPTZ;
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
        IF p_initial_owner_bootstrap THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: initial_owner_bootstrap not permitted for platform_ops'
                USING ERRCODE = '42501';
        END IF;
        IF p_approver_uid IS NULL OR BTRIM(p_approver_uid) = '' OR p_approver_uid = p_issuer_uid THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: distinct approver_uid required for platform_ops'
                USING ERRCODE = '42501';
        END IF;
    END IF;

    -- Resolve issuer through canonical user_identities (rejects revoked or ambiguous identities).
    SELECT r.user_id, r.role, r.is_active
    INTO v_issuer_user_id, v_issuer_role, v_issuer_active
    FROM public.mfa_resolve_firebase_identity(v_proj, p_issuer_uid) r;

    IF FOUND AND NOT v_issuer_active THEN
        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: issuer account is disabled'
            USING ERRCODE = '42501';
    END IF;

    -- Explicitly reject if issuer_uid is revoked in user_identities (even if initial_owner_bootstrap is requested).
    IF EXISTS (
        SELECT 1
        FROM public.user_identities ui
        WHERE ui.firebase_uid = p_issuer_uid
          AND (v_proj = '' OR ui.firebase_project_id = v_proj OR ui.firebase_project_id = '')
          AND ui.status <> 'active'
    ) THEN
        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: issuer firebase identity is revoked'
            USING ERRCODE = '42501';
    END IF;

    IF p_initial_owner_bootstrap THEN
        IF p_target_role <> 'owner' THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: initial bootstrap restricted to owner'
                USING ERRCODE = '42501';
        END IF;

        PERFORM pg_advisory_xact_lock(hashtext('mfa_initial_owner_bootstrap'));

        SELECT s.initial_owner_bootstrapped_at
        INTO v_boot_at
        FROM public.mfa_bootstrap_state s
        WHERE s.id = 1
        FOR UPDATE;

        IF v_boot_at IS NOT NULL THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: initial owner bootstrap already completed'
                USING ERRCODE = '42501';
        END IF;

        IF EXISTS (
            SELECT 1
            FROM public.users u
            WHERE u.role = 'owner'
              AND u.disabled_at IS NULL
              AND u.id <> p_user_id
        ) THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: existing active owner prevents initial bootstrap'
                USING ERRCODE = '42501';
        END IF;

        IF EXISTS (
            SELECT 1
            FROM public.user_mfa_totp t
            JOIN public.users u ON u.id = t.user_id
            WHERE u.role = 'owner'
              AND t.enabled = TRUE
        ) THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: owner MFA already enrolled'
                USING ERRCODE = '42501';
        END IF;

        INSERT INTO public.mfa_bootstrap_state (id, initial_owner_bootstrapped_at, target_user_id, issuer_firebase_uid)
        VALUES (1, NOW(), p_user_id, p_issuer_uid)
        ON CONFLICT (id) DO UPDATE
        SET initial_owner_bootstrapped_at = EXCLUDED.initial_owner_bootstrapped_at,
            target_user_id = EXCLUDED.target_user_id,
            issuer_firebase_uid = EXCLUDED.issuer_firebase_uid;
    ELSE
        IF v_issuer_user_id IS NULL THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: registered active admin issuer required'
                USING ERRCODE = '42501';
        END IF;
        IF p_target_role = 'platform_ops' AND v_issuer_role <> 'platform_ops' THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: active platform_ops issuer required'
                USING ERRCODE = '42501';
        END IF;
    END IF;

    IF NULLIF(BTRIM(p_approver_uid), '') IS NOT NULL THEN
        SELECT r.user_id, r.role, r.is_active
        INTO v_approver_user_id, v_approver_role, v_approver_active
        FROM public.mfa_resolve_firebase_identity(v_proj, p_approver_uid) r;

        IF NOT FOUND OR NOT v_approver_active OR v_approver_role <> 'platform_ops' THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: active platform_ops approver required'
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
            'initial_owner_bootstrap', p_initial_owner_bootstrap,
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

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;

REVOKE ALL ON FUNCTION public.mfa_resolve_firebase_identity(TEXT, TEXT) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.mfa_lookup_admin_by_firebase_uid(TEXT, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_lookup_admin_by_firebase_uid(TEXT, TEXT) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ, BOOLEAN) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ, BOOLEAN) TO pgapp_maint;
