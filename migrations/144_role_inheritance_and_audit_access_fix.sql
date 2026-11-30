-- 144_role_inheritance_and_audit_access_fix.sql
--
-- Corrective migration for verified historical omissions in migration 138
-- (which referenced 'pgapp_maintenance' instead of the actual 'pgapp_maint' role):
--   1. Enforce INHERIT FALSE, SET TRUE on pgapp_app membership for pgapp_maint
--      and pgapp_worker so neither role passively inherits pgapp_app privileges.
--   2. Grant direct read-only SELECT on user_identity_audit_events to pgapp_maint
--      and create the audit_maintenance_select RLS policy for pgapp_maint.
--   3. Fail loudly if any expected role, membership attribute, or privilege
--      invariant is not satisfied after execution.

SET LOCAL lock_timeout = '5s';

-- ── 1. Pre-flight: verify all expected roles exist ──────────────────────────

DO $$
DECLARE
    missing_roles TEXT[];
BEGIN
    SELECT array_agg(r) INTO missing_roles
    FROM unnest(ARRAY['pgapp_app', 'pgapp_maint', 'pgapp_worker']) AS r
    WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r);

    IF missing_roles IS NOT NULL AND array_length(missing_roles, 1) > 0 THEN
        RAISE EXCEPTION 'migration 144 aborted: missing required roles: %', missing_roles;
    END IF;
END $$;

-- ── 2. Enforce INHERIT FALSE, SET TRUE on pgapp_app memberships ─────────────

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_auth_members m
        JOIN pg_roles r ON r.oid = m.roleid
        JOIN pg_roles g ON g.oid = m.member
        WHERE r.rolname = 'pgapp_app' AND g.rolname = 'pgapp_maint'
    ) THEN
        REVOKE pgapp_app FROM pgapp_maint;
    END IF;

    EXECUTE 'GRANT pgapp_app TO pgapp_maint WITH INHERIT FALSE, SET TRUE';

    IF EXISTS (
        SELECT 1 FROM pg_auth_members m
        JOIN pg_roles r ON r.oid = m.roleid
        JOIN pg_roles g ON g.oid = m.member
        WHERE r.rolname = 'pgapp_app' AND g.rolname = 'pgapp_worker'
    ) THEN
        REVOKE pgapp_app FROM pgapp_worker;
    END IF;

    EXECUTE 'GRANT pgapp_app TO pgapp_worker WITH INHERIT FALSE, SET TRUE';
END $$;

-- ── 3. Read-only audit access and RLS policy for pgapp_maint ────────────────

REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON user_identity_audit_events FROM pgapp_maint;
GRANT SELECT ON user_identity_audit_events TO pgapp_maint;

DROP POLICY IF EXISTS audit_maintenance_select ON user_identity_audit_events;
CREATE POLICY audit_maintenance_select
    ON user_identity_audit_events
    FOR SELECT
    TO pgapp_maint
    USING (true);

-- ── 4. Post-condition verification (fail closed if repair did not take effect) ─

DO $$
DECLARE
    maint_inherit  BOOLEAN;
    maint_set      BOOLEAN;
    worker_inherit BOOLEAN;
    worker_set     BOOLEAN;
    rls_enabled    BOOLEAN;
    rls_forced     BOOLEAN;
    pol_exists     BOOLEAN;
BEGIN
    SELECT m.inherit_option, m.set_option
    INTO maint_inherit, maint_set
    FROM pg_auth_members m
    JOIN pg_roles r ON r.oid = m.roleid
    JOIN pg_roles g ON g.oid = m.member
    WHERE r.rolname = 'pgapp_app' AND g.rolname = 'pgapp_maint';

    IF maint_inherit IS DISTINCT FROM FALSE OR maint_set IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'migration 144 verification failed: pgapp_maint membership in pgapp_app has inherit_option=%, set_option=% (expected false, true)',
            maint_inherit, maint_set;
    END IF;

    SELECT m.inherit_option, m.set_option
    INTO worker_inherit, worker_set
    FROM pg_auth_members m
    JOIN pg_roles r ON r.oid = m.roleid
    JOIN pg_roles g ON g.oid = m.member
    WHERE r.rolname = 'pgapp_app' AND g.rolname = 'pgapp_worker';

    IF worker_inherit IS DISTINCT FROM FALSE OR worker_set IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'migration 144 verification failed: pgapp_worker membership in pgapp_app has inherit_option=%, set_option=% (expected false, true)',
            worker_inherit, worker_set;
    END IF;

    SELECT relrowsecurity, relforcerowsecurity
    INTO rls_enabled, rls_forced
    FROM pg_class
    WHERE oid = 'public.user_identity_audit_events'::regclass;

    IF rls_enabled IS DISTINCT FROM TRUE OR rls_forced IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'migration 144 verification failed: user_identity_audit_events RLS enabled=%, forced=%',
            rls_enabled, rls_forced;
    END IF;

    SELECT EXISTS (
        SELECT 1 FROM pg_policies
        WHERE schemaname = 'public'
          AND tablename = 'user_identity_audit_events'
          AND policyname = 'audit_maintenance_select'
          AND cmd = 'SELECT'
          AND 'pgapp_maint' = ANY(roles)
    ) INTO pol_exists;

    IF NOT pol_exists THEN
        RAISE EXCEPTION 'migration 144 verification failed: policy audit_maintenance_select for pgapp_maint was not created';
    END IF;

    IF NOT has_table_privilege('pgapp_maint', 'public.user_identity_audit_events', 'SELECT') THEN
        RAISE EXCEPTION 'migration 144 verification failed: pgapp_maint lacks SELECT on user_identity_audit_events';
    END IF;

    IF has_table_privilege('pgapp_maint', 'public.user_identity_audit_events', 'INSERT')
       OR has_table_privilege('pgapp_maint', 'public.user_identity_audit_events', 'UPDATE')
       OR has_table_privilege('pgapp_maint', 'public.user_identity_audit_events', 'DELETE') THEN
        RAISE EXCEPTION 'migration 144 verification failed: pgapp_maint retains write/delete privilege on user_identity_audit_events';
    END IF;
END $$;
