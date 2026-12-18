-- 153_users_rls_and_auth_lookup.sql
--
-- Standard: ASD-STE100
-- Purpose:
--   1. Enable and FORCE Row Level Security on users, closing the final entry
--      in scripts/sql/rls_coverage_test.sql.
--   2. Introduce a dedicated non-login BYPASSRLS function-owner role
--      (pgapp_auth_lookup) and narrowly scoped SECURITY DEFINER lookup
--      functions for pre-authentication identity resolution.
--   3. Define explicit RLS policies for pgapp_app (self or current property),
--      pgapp_maint / pgapp_worker (fail-closed property-scoped; no unscoped
--      fallback), and pgapp_platform_ops (read-only).
--   4. Introduce pgapp_auth_writer (NOLOGIN BYPASSRLS) for narrowly scoped
--      pre-property account creation and auth lifecycle mutations.

SET LOCAL lock_timeout = '5s';

-- ── 1. Dedicated non-login lookup owner role ─────────────────────────────────

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_auth_lookup') THEN
        CREATE ROLE pgapp_auth_lookup NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE;
    ELSE
        ALTER ROLE pgapp_auth_lookup NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
END $$;

-- PG 16/17 CREATEROLE grants ADMIN OPTION to the creator, not SET ROLE;
-- SET TRUE enables ALTER FUNCTION ... OWNER TO without inheriting BYPASSRLS.
GRANT pgapp_auth_lookup TO CURRENT_USER
    WITH SET TRUE, INHERIT FALSE;

GRANT USAGE ON SCHEMA public TO pgapp_auth_lookup;
REVOKE ALL ON users FROM pgapp_auth_lookup;
GRANT SELECT (
    id, phone, email, role, tenant_id, property_id,
    firebase_uid, token_version, created_at, last_login_at, disabled_at, profile
) ON users TO pgapp_auth_lookup;

DO $$
BEGIN
    IF to_regclass('public.user_identities') IS NOT NULL THEN
        REVOKE ALL ON user_identities FROM pgapp_auth_lookup;
        GRANT SELECT (
            user_id, firebase_project_id, firebase_uid, status, created_at
        ) ON user_identities TO pgapp_auth_lookup;
    END IF;
END $$;

-- ── 2. Narrowly scoped SECURITY DEFINER pre-authentication lookup functions ──

CREATE OR REPLACE FUNCTION auth_lookup_user_by_phone(p_phone TEXT)
RETURNS TABLE (
    id            UUID,
    phone         TEXT,
    email         TEXT,
    role          TEXT,
    tenant_id     UUID,
    property_id   UUID,
    firebase_uid  TEXT,
    token_version INT,
    created_at    TIMESTAMPTZ,
    last_login_at TIMESTAMPTZ,
    disabled_at   TIMESTAMPTZ,
    profile       TEXT
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT u.id, u.phone::text, u.email::text, u.role::text, u.tenant_id, u.property_id,
           u.firebase_uid::text, u.token_version, u.created_at, u.last_login_at,
           u.disabled_at, COALESCE(u.profile, 'custom')::text
    FROM public.users u
    WHERE u.phone = btrim(p_phone)
    LIMIT 1;
$$;

CREATE OR REPLACE FUNCTION auth_lookup_user_by_email(p_email TEXT)
RETURNS TABLE (
    id            UUID,
    phone         TEXT,
    email         TEXT,
    role          TEXT,
    tenant_id     UUID,
    property_id   UUID,
    firebase_uid  TEXT,
    token_version INT,
    created_at    TIMESTAMPTZ,
    last_login_at TIMESTAMPTZ,
    disabled_at   TIMESTAMPTZ,
    profile       TEXT
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT u.id, u.phone::text, u.email::text, u.role::text, u.tenant_id, u.property_id,
           u.firebase_uid::text, u.token_version, u.created_at, u.last_login_at,
           u.disabled_at, COALESCE(u.profile, 'custom')::text
    FROM public.users u
    WHERE LOWER(u.email) = LOWER(btrim(p_email))
    LIMIT 1;
$$;

CREATE OR REPLACE FUNCTION auth_lookup_user_by_firebase_uid(p_firebase_uid TEXT)
RETURNS TABLE (
    id            UUID,
    phone         TEXT,
    email         TEXT,
    role          TEXT,
    tenant_id     UUID,
    property_id   UUID,
    firebase_uid  TEXT,
    token_version INT,
    created_at    TIMESTAMPTZ,
    last_login_at TIMESTAMPTZ,
    disabled_at   TIMESTAMPTZ,
    profile       TEXT
)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_status TEXT;
BEGIN
    SELECT ui.status::text
    INTO v_status
    FROM public.user_identities ui
    WHERE ui.firebase_uid = p_firebase_uid
    ORDER BY (ui.status = 'active') DESC, ui.created_at DESC
    LIMIT 1;

    IF FOUND THEN
        -- Revoked identity must not fall back to legacy users.firebase_uid.
        IF v_status <> 'active' THEN
            RETURN;
        END IF;

        RETURN QUERY
        SELECT u.id, u.phone::text, u.email::text, u.role::text, u.tenant_id, u.property_id,
               u.firebase_uid::text, u.token_version, u.created_at, u.last_login_at,
               u.disabled_at, COALESCE(u.profile, 'custom')::text
        FROM public.user_identities ui
        JOIN public.users u ON u.id = ui.user_id
        WHERE ui.firebase_uid = p_firebase_uid
          AND ui.status = 'active'
        ORDER BY ui.created_at DESC
        LIMIT 1;
        RETURN;
    END IF;

    RETURN QUERY
    SELECT u.id, u.phone::text, u.email::text, u.role::text, u.tenant_id, u.property_id,
           u.firebase_uid::text, u.token_version, u.created_at, u.last_login_at,
           u.disabled_at, COALESCE(u.profile, 'custom')::text
    FROM public.users u
    WHERE u.firebase_uid = p_firebase_uid
    LIMIT 1;
END;
$$;

DROP FUNCTION IF EXISTS auth_lookup_user_by_id(UUID);
DROP FUNCTION IF EXISTS auth_lookup_user_by_tenant_id(UUID);

GRANT CREATE ON SCHEMA public TO pgapp_auth_lookup;
ALTER FUNCTION auth_lookup_user_by_phone(TEXT) OWNER TO pgapp_auth_lookup;
ALTER FUNCTION auth_lookup_user_by_email(TEXT) OWNER TO pgapp_auth_lookup;
ALTER FUNCTION auth_lookup_user_by_firebase_uid(TEXT) OWNER TO pgapp_auth_lookup;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_lookup;

REVOKE ALL ON FUNCTION auth_lookup_user_by_phone(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_lookup_user_by_email(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_lookup_user_by_firebase_uid(TEXT) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION auth_lookup_user_by_phone(TEXT) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_lookup_user_by_email(TEXT) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_lookup_user_by_firebase_uid(TEXT) TO pgapp_app, pgapp_maint;

-- ── 2b. Dedicated non-login auth-writer role and SECURITY DEFINER functions ──

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_auth_writer') THEN
        CREATE ROLE pgapp_auth_writer NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE;
    ELSE
        ALTER ROLE pgapp_auth_writer NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
END $$;

-- PG 16/17 CREATEROLE grants ADMIN OPTION to the creator, not SET ROLE;
-- SET TRUE enables ALTER FUNCTION ... OWNER TO without inheriting BYPASSRLS.
GRANT pgapp_auth_writer TO CURRENT_USER
    WITH SET TRUE, INHERIT FALSE;

GRANT USAGE ON SCHEMA public TO pgapp_auth_writer;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO pgapp_auth_writer;
REVOKE ALL ON users FROM pgapp_auth_writer;
GRANT SELECT (id, phone, email, role, tenant_id, property_id, firebase_uid, token_version) ON users TO pgapp_auth_writer;
GRANT INSERT (phone, email, role, tenant_id, property_id, firebase_uid, created_at, last_login_at, disabled_at, profile) ON users TO pgapp_auth_writer;
GRANT UPDATE (last_login_at, token_version, property_id, tenant_id, phone, firebase_uid) ON users TO pgapp_auth_writer;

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
    v_id UUID;
BEGIN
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
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    UPDATE public.users SET last_login_at = NOW() WHERE id = p_user_id;
$$;

CREATE OR REPLACE FUNCTION auth_increment_token_version(p_user_id UUID)
RETURNS INT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_rows INT;
BEGIN
    UPDATE public.users SET token_version = token_version + 1 WHERE id = p_user_id;
    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN v_rows;
END;
$$;

CREATE OR REPLACE FUNCTION auth_set_user_property_id(p_user_id UUID, p_property_id UUID)
RETURNS VOID
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    UPDATE public.users SET property_id = p_property_id WHERE id = p_user_id;
$$;

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
ALTER FUNCTION auth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) OWNER TO pgapp_auth_writer;
ALTER FUNCTION auth_touch_login(UUID) OWNER TO pgapp_auth_writer;
ALTER FUNCTION auth_increment_token_version(UUID) OWNER TO pgapp_auth_writer;
ALTER FUNCTION auth_set_user_property_id(UUID, UUID) OWNER TO pgapp_auth_writer;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;

REVOKE ALL ON FUNCTION auth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_touch_login(UUID) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_increment_token_version(UUID) FROM PUBLIC;
REVOKE ALL ON FUNCTION auth_set_user_property_id(UUID, UUID) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION auth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_touch_login(UUID) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_increment_token_version(UUID) TO pgapp_app, pgapp_maint;
GRANT EXECUTE ON FUNCTION auth_set_user_property_id(UUID, UUID) TO pgapp_app, pgapp_maint;

-- ── 3. Enable & FORCE Row Level Security on users ────────────────────────────

ALTER TABLE users ENABLE ROW LEVEL SECURITY;
ALTER TABLE users FORCE ROW LEVEL SECURITY;

REVOKE DELETE ON users FROM pgapp_app;

DROP POLICY IF EXISTS users_app_select ON users;
CREATE POLICY users_app_select ON users
    FOR SELECT TO pgapp_app
    USING (
        id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR (
            property_id IS NOT NULL
            AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        )
    );

DROP POLICY IF EXISTS users_app_insert ON users;
CREATE POLICY users_app_insert ON users
    FOR INSERT TO pgapp_app
    WITH CHECK (
        property_id IS NOT NULL
        AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS users_app_update ON users;
CREATE POLICY users_app_update ON users
    FOR UPDATE TO pgapp_app
    USING (
        property_id IS NOT NULL
        AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        property_id IS NOT NULL
        AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS users_maint_all ON users;
DROP POLICY IF EXISTS users_maint_scoped ON users;
CREATE POLICY users_maint_scoped ON users
    FOR ALL TO pgapp_maint, pgapp_worker
    USING (
        property_id IS NOT NULL
        AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    )
    WITH CHECK (
        property_id IS NOT NULL
        AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS users_platform_ops_select ON users;
CREATE POLICY users_platform_ops_select ON users
    FOR SELECT TO pgapp_platform_ops
    USING (true);
