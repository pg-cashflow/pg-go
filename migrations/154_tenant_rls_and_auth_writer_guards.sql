SET lock_timeout = '5s';

-- Migration 154: Tenant-Level Restrictive RLS and SECURITY DEFINER Auth Writer Guards
-- Standard: ASD-STE100
-- Purpose:
--   1. Enforce tenant-level isolation in PostgreSQL for tenant-role callers on
--      tenant-scoped financial and KYC tables within the same property.
--   2. Constrain SECURITY DEFINER auth_writer functions inside the database boundary
--      so pgapp_app cannot escalate roles, switch to unowned properties, or
--      revoke unrelated users.

-- ── 1. Restrictive tenant-scope RLS on tenant-bearing tables ──────────────────
-- When app.current_role = 'tenant', pgapp_app must provide a matching
-- app.current_tenant_id; an empty or mismatched value fails closed (0 rows).
-- Owner, manager, and non-tenant callers remain governed by existing property RLS.

DO $$
DECLARE
    tbl TEXT;
    pol TEXT;
    target_tables TEXT[] := ARRAY[
        'dues',
        'payments',
        'kyc_consent',
        'kyc_verification',
        'tenant_streaks',
        'tenant_departures',
        'refund_approval_requests'
    ];
BEGIN
    FOREACH tbl IN ARRAY target_tables LOOP
        IF to_regclass('public.' || tbl) IS NOT NULL THEN
            pol := tbl || '_tenant_scope_restrictive';
            EXECUTE format('DROP POLICY IF EXISTS %I ON %I', pol, tbl);
            EXECUTE format(
                'CREATE POLICY %I ON %I AS RESTRICTIVE FOR ALL TO pgapp_app ' ||
                'USING (' ||
                '  COALESCE(current_setting(''app.current_role'', true), '''') <> ''tenant'' ' ||
                '  OR tenant_id = NULLIF(current_setting(''app.current_tenant_id'', true), '''')::uuid' ||
                ') ' ||
                'WITH CHECK (' ||
                '  COALESCE(current_setting(''app.current_role'', true), '''') <> ''tenant'' ' ||
                '  OR tenant_id = NULLIF(current_setting(''app.current_tenant_id'', true), '''')::uuid' ||
                ')',
                pol, tbl
            );
        END IF;
    END LOOP;

    -- payment_intents has due_id rather than tenant_id; enforce tenant scope via dues.tenant_id.
    IF to_regclass('public.payment_intents') IS NOT NULL THEN
        DROP POLICY IF EXISTS payment_intents_tenant_scope_restrictive ON payment_intents;
        CREATE POLICY payment_intents_tenant_scope_restrictive ON payment_intents AS RESTRICTIVE FOR ALL TO pgapp_app
        USING (
            COALESCE(current_setting('app.current_role', true), '') <> 'tenant'
            OR EXISTS (
                SELECT 1 FROM public.dues d
                WHERE d.id = payment_intents.due_id
                  AND d.tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
            )
        )
        WITH CHECK (
            COALESCE(current_setting('app.current_role', true), '') <> 'tenant'
            OR EXISTS (
                SELECT 1 FROM public.dues d
                WHERE d.id = payment_intents.due_id
                  AND d.tenant_id = NULLIF(current_setting('app.current_tenant_id', true), '')::uuid
            )
        );
    END IF;
END $$;

-- ── 2. Constrain SECURITY DEFINER auth_writer functions ──────────────────────

CREATE OR REPLACE FUNCTION auth_create_user(
    p_phone         TEXT,
    p_email         TEXT,
    p_role          TEXT,
    p_tenant_id     UUID,
    p_property_id   UUID,
    p_firebase_uid  TEXT,
    p_created_at    TIMESTAMPTZ,
    p_last_login_at TIMESTAMPTZ,
    p_disabled_at   TIMESTAMPTZ,
    p_profile       TEXT
)
RETURNS UUID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_id          UUID;
    v_actor_id    UUID := NULLIF(current_setting('app.current_user_id', true), '')::uuid;
    v_actor_prop  UUID := NULLIF(current_setting('app.current_property_id', true), '')::uuid;
BEGIN
    IF p_role NOT IN ('owner', 'manager', 'tenant') THEN
        RAISE EXCEPTION 'auth_create_user: disallowed role %', p_role
            USING ERRCODE = '42501';
    END IF;

    IF v_actor_id IS NOT NULL AND p_property_id IS NOT NULL THEN
        IF v_actor_prop IS NULL OR p_property_id <> v_actor_prop THEN
            RAISE EXCEPTION 'auth_create_user: property_id % outside caller scope', p_property_id
                USING ERRCODE = '42501';
        END IF;
    END IF;

    INSERT INTO public.users (phone, email, role, tenant_id, property_id, firebase_uid, created_at, last_login_at, disabled_at, profile)
    VALUES (
        NULLIF(btrim(p_phone), ''),
        NULLIF(LOWER(btrim(p_email)), ''),
        p_role,
        p_tenant_id,
        p_property_id,
        NULLIF(p_firebase_uid, ''),
        COALESCE(p_created_at, NOW()),
        p_last_login_at,
        p_disabled_at,
        COALESCE(NULLIF(btrim(p_profile), ''), 'custom')
    )
    RETURNING id INTO v_id;
    RETURN v_id;
END;
$$;

CREATE OR REPLACE FUNCTION auth_touch_login(p_user_id UUID)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_actor_id UUID := NULLIF(current_setting('app.current_user_id', true), '')::uuid;
BEGIN
    IF v_actor_id IS NOT NULL AND p_user_id <> v_actor_id THEN
        RAISE EXCEPTION 'auth_touch_login: cannot touch login for another user'
            USING ERRCODE = '42501';
    END IF;

    UPDATE public.users SET last_login_at = NOW() WHERE id = p_user_id;
END;
$$;

CREATE OR REPLACE FUNCTION auth_increment_token_version(p_user_id UUID)
RETURNS INT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_rows       INT;
    v_actor_id   UUID := NULLIF(current_setting('app.current_user_id', true), '')::uuid;
    v_actor_prop UUID := NULLIF(current_setting('app.current_property_id', true), '')::uuid;
    v_allowed    BOOLEAN := FALSE;
BEGIN
    IF session_user IN ('pgapp_maint', 'postgres') AND current_user IN ('pgapp_maint', 'postgres') THEN
        v_allowed := TRUE;
    ELSIF v_actor_id IS NOT NULL THEN
        IF p_user_id = v_actor_id THEN
            v_allowed := TRUE;
        ELSIF v_actor_prop IS NOT NULL THEN
            SELECT EXISTS (
                SELECT 1
                FROM public.users target
                JOIN public.property_owners po
                  ON po.property_id = v_actor_prop
                 AND po.user_id = v_actor_id
                WHERE target.id = p_user_id
                  AND target.property_id = v_actor_prop
                  AND target.role IN ('tenant', 'manager')
            ) INTO v_allowed;
        END IF;
    END IF;

    IF NOT v_allowed THEN
        RAISE EXCEPTION 'auth_increment_token_version: caller not authorized for target user %', p_user_id
            USING ERRCODE = '42501';
    END IF;

    UPDATE public.users SET token_version = token_version + 1 WHERE id = p_user_id;
    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN v_rows;
END;
$$;

CREATE OR REPLACE FUNCTION auth_set_user_property_id(p_user_id UUID, p_property_id UUID)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_actor_id UUID := NULLIF(current_setting('app.current_user_id', true), '')::uuid;
    v_owns     BOOLEAN := FALSE;
BEGIN
    IF NOT (session_user IN ('pgapp_maint', 'postgres') AND current_user IN ('pgapp_maint', 'postgres')) THEN
        IF v_actor_id IS NULL OR p_user_id <> v_actor_id THEN
            RAISE EXCEPTION 'auth_set_user_property_id: caller cannot update another user'
                USING ERRCODE = '42501';
        END IF;
        SELECT EXISTS (
            SELECT 1
            FROM public.property_owners po
            WHERE po.property_id = p_property_id
              AND po.user_id = p_user_id
        ) INTO v_owns;
        IF NOT v_owns THEN
            RAISE EXCEPTION 'auth_set_user_property_id: user % does not own property %', p_user_id, p_property_id
                USING ERRCODE = '42501';
        END IF;
    END IF;

    UPDATE public.users SET property_id = p_property_id WHERE id = p_user_id;
END;
$$;

ALTER FUNCTION auth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) OWNER TO pgapp_auth_writer;
ALTER FUNCTION auth_touch_login(UUID) OWNER TO pgapp_auth_writer;
ALTER FUNCTION auth_increment_token_version(UUID) OWNER TO pgapp_auth_writer;
ALTER FUNCTION auth_set_user_property_id(UUID, UUID) OWNER TO pgapp_auth_writer;

REVOKE ALL ON FUNCTION auth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_touch_login(UUID) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_increment_token_version(UUID) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_set_user_property_id(UUID, UUID) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION auth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_touch_login(UUID) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_increment_token_version(UUID) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_set_user_property_id(UUID, UUID) TO pgapp_app, pgapp_maint;
