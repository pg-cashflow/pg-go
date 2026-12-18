-- Migration 157: Chunk 2 Auth & Access Control Hardening (C2-01, C2-02, C2-04)
--
-- C2-01: Role-aware users RLS (self-only for tenant/manager; property-scoped
--        manager/tenant access for owner) + column-level protection on identity
--        and privilege columns.
-- C2-02: Enforce caller-role in auth_create_user (authenticated owner only for
--        manager/tenant) and isolate pre-auth onboarding to auth_preauth_create_user
--        (granted only to pgapp_maint, never pgapp_app).
-- C2-04: Atomic session invalidation trigger on users (role, property_id, tenant_id)
--        that increments token_version, revokes all refresh_tokens, and clears
--        grace_ciphertext / grace_expires_at in the same transaction.

-- ── C2-01: Role-aware RLS on users ───────────────────────────────────────────

DROP POLICY IF EXISTS users_app_select ON users;
CREATE POLICY users_app_select ON users
    FOR SELECT TO pgapp_app
    USING (
        id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR (
            NULLIF(current_setting('app.current_role', true), '') = 'owner'
            AND property_id IS NOT NULL
            AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
            AND role IN ('manager', 'tenant')
        )
    );

DROP POLICY IF EXISTS users_app_update ON users;
CREATE POLICY users_app_update ON users
    FOR UPDATE TO pgapp_app
    USING (
        id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR (
            NULLIF(current_setting('app.current_role', true), '') = 'owner'
            AND property_id IS NOT NULL
            AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
            AND role IN ('manager', 'tenant')
        )
    )
    WITH CHECK (
        id = NULLIF(current_setting('app.current_user_id', true), '')::uuid
        OR (
            NULLIF(current_setting('app.current_role', true), '') = 'owner'
            AND property_id IS NOT NULL
            AND property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
            AND role IN ('manager', 'tenant')
        )
    );

-- Protect identity and privilege columns from direct SQL updates by pgapp_app
-- and restrict direct role updates from pgapp_maint (use auth_admin_set_user_role).
REVOKE UPDATE ON users FROM pgapp_app;
GRANT UPDATE (phone, email, last_login_at, disabled_at, profile) ON users TO pgapp_app;
REVOKE UPDATE (role) ON users FROM pgapp_maint;

CREATE OR REPLACE FUNCTION auth_admin_set_user_role(
    p_user_id UUID,
    p_role    TEXT
)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_role NOT IN ('owner', 'manager', 'tenant', 'platform_ops') THEN
        RAISE EXCEPTION 'auth_admin_set_user_role: disallowed role %', p_role
            USING ERRCODE = '42501';
    END IF;

    UPDATE public.users
    SET role = p_role
    WHERE id = p_user_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'auth_admin_set_user_role: user % not found', p_user_id
            USING ERRCODE = 'P0002';
    END IF;
END;
$$;

REVOKE ALL ON FUNCTION auth_admin_set_user_role(UUID, TEXT) FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops;
GRANT EXECUTE ON FUNCTION auth_admin_set_user_role(UUID, TEXT) TO pgapp_maint;

-- ── C2-02: Caller-role enforcement in auth_create_user + pre-auth isolation ──

GRANT CREATE ON SCHEMA public TO pgapp_auth_writer;
SET LOCAL ROLE pgapp_auth_writer;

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
    v_actor_role  TEXT := NULLIF(current_setting('app.current_role', true), '');
    v_actor_prop  UUID := NULLIF(current_setting('app.current_property_id', true), '')::uuid;
BEGIN
    IF v_actor_id IS NULL THEN
        RAISE EXCEPTION 'auth_create_user: authenticated actor required'
            USING ERRCODE = '42501';
    END IF;

    IF v_actor_role IS DISTINCT FROM 'owner' THEN
        RAISE EXCEPTION 'auth_create_user: caller role % cannot create users', COALESCE(v_actor_role, '<unset>')
            USING ERRCODE = '42501';
    END IF;

    IF p_role NOT IN ('manager', 'tenant') THEN
        RAISE EXCEPTION 'auth_create_user: owner may only create manager or tenant, got %', p_role
            USING ERRCODE = '42501';
    END IF;

    IF p_property_id IS NULL OR v_actor_prop IS NULL OR p_property_id <> v_actor_prop THEN
        RAISE EXCEPTION 'auth_create_user: property_id % outside caller scope', p_property_id
            USING ERRCODE = '42501';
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

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_auth_writer;

CREATE OR REPLACE FUNCTION auth_preauth_create_user(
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
    IF p_role NOT IN ('owner', 'tenant') THEN
        RAISE EXCEPTION 'auth_preauth_create_user: disallowed role %', p_role
            USING ERRCODE = '42501';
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

REVOKE ALL ON FUNCTION auth_preauth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops;
GRANT EXECUTE ON FUNCTION auth_preauth_create_user(TEXT, TEXT, TEXT, UUID, UUID, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TIMESTAMPTZ, TEXT) TO pgapp_maint;

-- ── C2-04: Atomic session invalidation trigger on users identity changes ─────

CREATE OR REPLACE FUNCTION users_invalidate_sessions_on_identity_change()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF NEW.role IS DISTINCT FROM OLD.role
       OR NEW.property_id IS DISTINCT FROM OLD.property_id
       OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id THEN
        NEW.token_version := GREATEST(COALESCE(OLD.token_version, 1), 1) + 1;

        UPDATE public.refresh_tokens
        SET revoked = TRUE,
            revoked_at = COALESCE(revoked_at, NOW()),
            grace_ciphertext = NULL,
            grace_expires_at = NULL
        WHERE user_id = OLD.id
          AND (revoked = FALSE OR grace_ciphertext IS NOT NULL OR grace_expires_at IS NOT NULL);
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_users_invalidate_sessions_on_identity_change ON users;
CREATE TRIGGER trg_users_invalidate_sessions_on_identity_change
    BEFORE UPDATE OF role, property_id, tenant_id ON users
    FOR EACH ROW
    EXECUTE FUNCTION users_invalidate_sessions_on_identity_change();
