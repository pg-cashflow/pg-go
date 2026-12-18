-- 171_mfa_initial_owner_state_machine.sql
--
-- Purpose:
--   1. C2-AUTH-01-INITIAL-01: Replace permanent issuance-time lockout in mfa_bootstrap_state
--      with a recoverable state machine ('pending', 'completed', 'expired', 'revoked',
--      and fail-closed 'reconcile_required' for ambiguous historical rows).
--   2. C2-AUTH-01-INITIAL-02: Reject registered issuers from using the unregistered
--      initial-owner bootstrap exception in SQL as well as CLI.
--   3. Completion atomicity: Mark 'completed' only inside mfa_complete_initial_owner_bootstrap
--      within the same transaction as TOTP activation and recovery-code persistence.

SET LOCAL lock_timeout = '5s';

-- Allow pgapp_auth_writer to verify TOTP and recovery-code state inside SECURITY DEFINER functions.
GRANT SELECT (user_id, enabled) ON public.user_mfa_totp TO pgapp_auth_writer;
GRANT SELECT (user_id) ON public.user_mfa_recovery_codes TO pgapp_auth_writer;

ALTER TABLE public.mfa_bootstrap_state
    ADD COLUMN IF NOT EXISTS status           TEXT,
    ADD COLUMN IF NOT EXISTS pending_token_id UUID REFERENCES public.user_mfa_bootstrap_tokens(id) ON DELETE SET NULL;

-- Carefully classify any pre-existing migration 170 row from actual token + TOTP + recovery records.
-- Never mark ambiguous rows as completed.
DO $$
DECLARE
    v_target_id   UUID;
    v_has_totp    BOOLEAN;
    v_has_codes   BOOLEAN;
    v_has_cons    BOOLEAN;
    v_active_tok  UUID;
    v_has_revoked BOOLEAN;
    v_has_expired BOOLEAN;
BEGIN
    SELECT target_user_id
    INTO v_target_id
    FROM public.mfa_bootstrap_state
    WHERE id = 1 AND status IS NULL;

    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT EXISTS (SELECT 1 FROM public.user_mfa_totp t WHERE t.user_id = v_target_id AND t.enabled = TRUE),
           EXISTS (SELECT 1 FROM public.user_mfa_recovery_codes rc WHERE rc.user_id = v_target_id),
           EXISTS (SELECT 1 FROM public.user_mfa_bootstrap_tokens bt WHERE bt.user_id = v_target_id AND bt.consumed_at IS NOT NULL)
    INTO v_has_totp, v_has_codes, v_has_cons;

    IF v_has_totp AND v_has_codes AND v_has_cons THEN
        UPDATE public.mfa_bootstrap_state
        SET status = 'completed'
        WHERE id = 1;
        RETURN;
    END IF;

    SELECT bt.id
    INTO v_active_tok
    FROM public.user_mfa_bootstrap_tokens bt
    WHERE bt.user_id = v_target_id
      AND bt.consumed_at IS NULL
      AND bt.revoked_at IS NULL
      AND bt.expires_at > NOW()
    ORDER BY bt.created_at DESC
    LIMIT 1;

    IF v_active_tok IS NOT NULL AND NOT v_has_totp THEN
        UPDATE public.mfa_bootstrap_state
        SET status = 'pending',
            pending_token_id = v_active_tok,
            initial_owner_bootstrapped_at = NULL
        WHERE id = 1;
        RETURN;
    END IF;

    SELECT EXISTS (SELECT 1 FROM public.user_mfa_bootstrap_tokens bt WHERE bt.user_id = v_target_id AND bt.revoked_at IS NOT NULL),
           EXISTS (SELECT 1 FROM public.user_mfa_bootstrap_tokens bt WHERE bt.user_id = v_target_id AND bt.consumed_at IS NULL AND bt.revoked_at IS NULL AND bt.expires_at <= NOW())
    INTO v_has_revoked, v_has_expired;

    IF NOT v_has_totp AND NOT v_has_cons AND v_has_revoked THEN
        UPDATE public.mfa_bootstrap_state
        SET status = 'revoked',
            initial_owner_bootstrapped_at = NULL
        WHERE id = 1;
    ELSIF NOT v_has_totp AND NOT v_has_cons AND v_has_expired THEN
        UPDATE public.mfa_bootstrap_state
        SET status = 'expired',
            initial_owner_bootstrapped_at = NULL
        WHERE id = 1;
    ELSE
        -- Ambiguous historical state: fail closed and require manual reconciliation.
        UPDATE public.mfa_bootstrap_state
        SET status = 'reconcile_required'
        WHERE id = 1;
    END IF;
END $$;

ALTER TABLE public.mfa_bootstrap_state
    ALTER COLUMN status SET DEFAULT 'pending',
    ALTER COLUMN status SET NOT NULL;

ALTER TABLE public.mfa_bootstrap_state
    DROP CONSTRAINT IF EXISTS mfa_bootstrap_state_status_check;
ALTER TABLE public.mfa_bootstrap_state
    ADD CONSTRAINT mfa_bootstrap_state_status_check
    CHECK (status IN ('pending', 'completed', 'expired', 'revoked', 'reconcile_required'));

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
SET LOCAL ROLE pgapp_auth_writer;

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
    v_state_status     TEXT;
    v_pending_tok_id   UUID;
    v_tok_consumed_at  TIMESTAMPTZ;
    v_tok_revoked_at   TIMESTAMPTZ;
    v_tok_expires_at   TIMESTAMPTZ;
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
        IF v_issuer_user_id IS NOT NULL THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: registered issuer cannot use unregistered initial-owner bootstrap'
                USING ERRCODE = '42501';
        END IF;

        PERFORM pg_advisory_xact_lock(hashtext('mfa_initial_owner_bootstrap'));

        SELECT s.status, s.pending_token_id
        INTO v_state_status, v_pending_tok_id
        FROM public.mfa_bootstrap_state s
        WHERE s.id = 1
        FOR UPDATE;

        IF FOUND THEN
            IF v_state_status = 'completed' THEN
                RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: initial owner bootstrap already completed'
                    USING ERRCODE = '42501';
            END IF;
            IF v_state_status = 'reconcile_required' THEN
                RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: initial owner bootstrap requires manual reconciliation'
                    USING ERRCODE = '42501';
            END IF;
            IF v_state_status = 'pending' AND v_pending_tok_id IS NOT NULL THEN
                SELECT bt.consumed_at, bt.revoked_at, bt.expires_at
                INTO v_tok_consumed_at, v_tok_revoked_at, v_tok_expires_at
                FROM public.user_mfa_bootstrap_tokens bt
                WHERE bt.id = v_pending_tok_id;

                IF FOUND THEN
                    IF v_tok_consumed_at IS NOT NULL THEN
                        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: initial owner bootstrap token already consumed (enrollment pending)'
                            USING ERRCODE = '42501';
                    END IF;
                    IF v_tok_revoked_at IS NULL AND v_tok_expires_at > NOW() THEN
                        RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: active initial owner bootstrap token already pending'
                            USING ERRCODE = '42501';
                    END IF;
                    IF v_tok_revoked_at IS NULL AND v_tok_expires_at <= NOW() THEN
                        UPDATE public.mfa_bootstrap_state
                        SET status = 'expired'
                        WHERE id = 1;
                    END IF;
                END IF;
            END IF;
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
        ) THEN
            RAISE EXCEPTION 'mfa_create_admin_bootstrap_token: owner TOTP enrollment already initiated or enabled'
                USING ERRCODE = '42501';
        END IF;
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

    IF p_initial_owner_bootstrap THEN
        INSERT INTO public.mfa_bootstrap_state (
            id, status, pending_token_id, initial_owner_bootstrapped_at, target_user_id, issuer_firebase_uid
        ) VALUES (
            1, 'pending', v_token_id, NULL, p_user_id, p_issuer_uid
        )
        ON CONFLICT (id) DO UPDATE
        SET status = 'pending',
            pending_token_id = EXCLUDED.pending_token_id,
            initial_owner_bootstrapped_at = NULL,
            target_user_id = EXCLUDED.target_user_id,
            issuer_firebase_uid = EXCLUDED.issuer_firebase_uid;
    END IF;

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

-- Update revocation to also transition mfa_bootstrap_state from 'pending' -> 'revoked'.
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
    PERFORM pg_advisory_xact_lock(hashtext('mfa_initial_owner_bootstrap'));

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

    UPDATE public.mfa_bootstrap_state
    SET status = 'revoked'
    WHERE id = 1
      AND pending_token_id = p_token_id
      AND status = 'pending';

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

-- Atomically mark initial-owner bootstrap completed inside the TOTP activation + recovery-code transaction.
CREATE OR REPLACE FUNCTION public.mfa_complete_initial_owner_bootstrap(
    p_user_id UUID
)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_actor_id       UUID := NULLIF(current_setting('app.current_user_id', true), '')::uuid;
    v_status         TEXT;
    v_target_id      UUID;
    v_pending_tok_id UUID;
    v_user_role      TEXT;
    v_disabled_at    TIMESTAMPTZ;
    v_tok_consumed   TIMESTAMPTZ;
    v_totp_enabled   BOOLEAN;
BEGIN
    IF v_actor_id IS NULL OR v_actor_id IS DISTINCT FROM p_user_id THEN
        RAISE EXCEPTION 'mfa_complete_initial_owner_bootstrap: actor mismatch'
            USING ERRCODE = '42501';
    END IF;

    PERFORM pg_advisory_xact_lock(hashtext('mfa_initial_owner_bootstrap'));

    SELECT s.status, s.target_user_id, s.pending_token_id
    INTO v_status, v_target_id, v_pending_tok_id
    FROM public.mfa_bootstrap_state s
    WHERE s.id = 1
    FOR UPDATE;

    IF NOT FOUND OR v_status <> 'pending' OR v_target_id IS DISTINCT FROM p_user_id THEN
        RETURN;
    END IF;

    SELECT u.role::text, u.disabled_at
    INTO v_user_role, v_disabled_at
    FROM public.users u
    WHERE u.id = p_user_id;

    IF NOT FOUND OR v_user_role <> 'owner' OR v_disabled_at IS NOT NULL THEN
        RAISE EXCEPTION 'mfa_complete_initial_owner_bootstrap: active owner required'
            USING ERRCODE = '42501';
    END IF;

    SELECT bt.consumed_at
    INTO v_tok_consumed
    FROM public.user_mfa_bootstrap_tokens bt
    WHERE bt.id = v_pending_tok_id
      AND bt.user_id = p_user_id;

    IF NOT FOUND OR v_tok_consumed IS NULL THEN
        RAISE EXCEPTION 'mfa_complete_initial_owner_bootstrap: pending bootstrap token was not consumed'
            USING ERRCODE = '42501';
    END IF;

    SELECT t.enabled
    INTO v_totp_enabled
    FROM public.user_mfa_totp t
    WHERE t.user_id = p_user_id;

    IF NOT FOUND OR NOT v_totp_enabled THEN
        RAISE EXCEPTION 'mfa_complete_initial_owner_bootstrap: TOTP is not enabled'
            USING ERRCODE = '42501';
    END IF;

    IF NOT EXISTS (SELECT 1 FROM public.user_mfa_recovery_codes rc WHERE rc.user_id = p_user_id) THEN
        RAISE EXCEPTION 'mfa_complete_initial_owner_bootstrap: recovery codes not persisted'
            USING ERRCODE = '42501';
    END IF;

    UPDATE public.mfa_bootstrap_state
    SET status = 'completed',
        initial_owner_bootstrapped_at = NOW()
    WHERE id = 1;
END;
$$;

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;

REVOKE ALL ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ, BOOLEAN) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_create_admin_bootstrap_token(UUID, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ, BOOLEAN) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_revoke_admin_bootstrap_token(UUID, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_revoke_admin_bootstrap_token(UUID, TEXT) TO pgapp_maint;

REVOKE ALL ON FUNCTION public.mfa_complete_initial_owner_bootstrap(UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.mfa_complete_initial_owner_bootstrap(UUID) TO pgapp_app;
