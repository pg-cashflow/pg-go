-- 173_fix_mfa_resolve_firebase_identity_email_cast.sql
--
-- Purpose (C2-TEST-01 defect fix):
--   Migration 170 declared public.mfa_resolve_firebase_identity(...) with
--   RETURNS TABLE (..., email TEXT, ...), but returned COALESCE(u.email, '')
--   without casting u.email (VARCHAR) to TEXT. PostgreSQL rejects this at
--   runtime with SQLSTATE 42804 ("structure of query does not match function
--   result type"), breaking MFA admin lookup and bootstrap token creation.
--
--   Replace the function preserving pgapp_auth_writer ownership, SECURITY DEFINER,
--   pinned search_path, and existing EXECUTE grants.

SET LOCAL lock_timeout = '5s';

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
SET LOCAL ROLE pgapp_auth_writer;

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
               COALESCE(u.email, '')::text,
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
               COALESCE(u.email, '')::text,
               u.role::text,
               (u.disabled_at IS NULL)
        FROM public.users u
        WHERE u.firebase_uid = p_firebase_uid
        LIMIT 1;
    END IF;
END;
$$;

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;
