-- Migration 202: Provision dormant split login identities per ADR-040 (Chunk 4).
--
-- Declarative and credential-free:
--   - Creates pgapp_app_login, pgapp_worker_login, and pgapp_maint_login ONLY if absent,
--     as dormant NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS.
--   - Never stores passwords in SQL, never resets credentials, and never flips an already-active
--     existing wrapper's LOGIN flag off.
--   - Grants missing edges of the exact 5-edge ADR-040 membership matrix (INHERIT FALSE, SET TRUE,
--     ADMIN FALSE) and fails closed on any unexpected attribute, duplicate grant row (PG 16+
--     multi-grantor), inbound/outbound wrapper membership, or cross-privilege-role membership.
--   - Does NOT touch historical migrations 058, 069, or 201 (checksums remain immutable).
--   - Safe and idempotent on both fresh installs (post pre-201 bootstrap) and existing DB upgrades.

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    v_wrapper   TEXT;
    v_priv      TEXT;
    v_edge      RECORD;
    v_bad       TEXT;
    v_cnt       INT;
    v_inherit   BOOLEAN;
    v_super     BOOLEAN;
    v_createdb  BOOLEAN;
    v_createrole BOOLEAN;
    v_repl      BOOLEAN;
    v_bypass    BOOLEAN;
    v_owns_tbl  BOOLEAN;
BEGIN
    -- 1. Verify all 3 privilege roles exist and remain NOSUPERUSER NOBYPASSRLS NOLOGIN.
    FOREACH v_priv IN ARRAY ARRAY['pgapp_app', 'pgapp_worker', 'pgapp_maint'] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = v_priv) THEN
            RAISE EXCEPTION 'migration 202 aborted: privilege role % does not exist', v_priv;
        END IF;
    END LOOP;

    IF EXISTS (
        SELECT 1
          FROM pg_catalog.pg_roles
         WHERE rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
           AND (rolsuper OR rolbypassrls OR rolcanlogin)
    ) THEN
        RAISE EXCEPTION 'migration 202 aborted: pgapp_app/pgapp_worker/pgapp_maint must be NOSUPERUSER NOBYPASSRLS NOLOGIN';
    END IF;

    -- 2. Guarded idempotent creation of dormant login wrappers (never mutating active LOGIN flags).
    FOREACH v_wrapper IN ARRAY ARRAY['pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login'] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = v_wrapper) THEN
            EXECUTE format(
                'CREATE ROLE %I WITH NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS',
                v_wrapper
            );
        END IF;

        -- Assert immutable safety attributes regardless of whether rolcanlogin is dormant (false)
        -- or already activated out-of-band (true).
        SELECT rolinherit, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls
          INTO v_inherit, v_super, v_createdb, v_createrole, v_repl, v_bypass
          FROM pg_catalog.pg_roles
         WHERE rolname = v_wrapper;

        IF v_inherit IS DISTINCT FROM FALSE
           OR v_super IS DISTINCT FROM FALSE
           OR v_createdb IS DISTINCT FROM FALSE
           OR v_createrole IS DISTINCT FROM FALSE
           OR v_repl IS DISTINCT FROM FALSE
           OR v_bypass IS DISTINCT FROM FALSE THEN
            RAISE EXCEPTION
                'migration 202 aborted: wrapper % has invalid attributes (inherit=%, super=%, createdb=%, createrole=%, repl=%, bypassrls=%)',
                v_wrapper, v_inherit, v_super, v_createdb, v_createrole, v_repl, v_bypass;
        END IF;

        SELECT EXISTS (
            SELECT 1
              FROM pg_catalog.pg_tables
             WHERE schemaname = 'public'
               AND tableowner = v_wrapper
        ) INTO v_owns_tbl;

        IF v_owns_tbl THEN
            RAISE EXCEPTION 'migration 202 aborted: wrapper % must not own tables in public schema', v_wrapper;
        END IF;
    END LOOP;

    -- 3. Grant the 5 exact membership edges only if absent (never silently repair drift).
    FOR v_edge IN
        SELECT * FROM (VALUES
            ('pgapp_app',    'pgapp_app_login'),
            ('pgapp_worker', 'pgapp_worker_login'),
            ('pgapp_maint',  'pgapp_maint_login'),
            ('pgapp_app',    'pgapp_worker'),
            ('pgapp_app',    'pgapp_maint')
        ) AS t(target_role, member_role)
    LOOP
        IF NOT EXISTS (
            SELECT 1
              FROM pg_catalog.pg_auth_members m
              JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
              JOIN pg_catalog.pg_roles g ON g.oid = m.member
             WHERE r.rolname = v_edge.target_role
               AND g.rolname = v_edge.member_role
        ) THEN
            EXECUTE format(
                'GRANT %I TO %I WITH INHERIT FALSE, SET TRUE',
                v_edge.target_role, v_edge.member_role
            );
        END IF;
    END LOOP;

    -- 4. Verify all 5 exact membership edges: exactly 1 grant row AND exact options.
    FOR v_edge IN
        SELECT * FROM (VALUES
            ('pgapp_app',    'pgapp_app_login'),
            ('pgapp_worker', 'pgapp_worker_login'),
            ('pgapp_maint',  'pgapp_maint_login'),
            ('pgapp_app',    'pgapp_worker'),
            ('pgapp_app',    'pgapp_maint')
        ) AS t(target_role, member_role)
    LOOP
        SELECT COUNT(*)
          INTO v_cnt
          FROM pg_catalog.pg_auth_members m
          JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
          JOIN pg_catalog.pg_roles g ON g.oid = m.member
         WHERE r.rolname = v_edge.target_role
           AND g.rolname = v_edge.member_role;

        IF v_cnt <> 1 THEN
            RAISE EXCEPTION
                'migration 202 aborted: membership % -> % has % grant row(s) (expected exactly 1)',
                v_edge.member_role, v_edge.target_role, v_cnt;
        END IF;

        SELECT COUNT(*)
          INTO v_cnt
          FROM pg_catalog.pg_auth_members m
          JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
          JOIN pg_catalog.pg_roles g ON g.oid = m.member
         WHERE r.rolname = v_edge.target_role
           AND g.rolname = v_edge.member_role
           AND m.inherit_option = FALSE
           AND m.set_option = TRUE
           AND m.admin_option = FALSE;

        IF v_cnt <> 1 THEN
            RAISE EXCEPTION
                'migration 202 aborted: membership % -> % drifted (expected inherit=false, set=true, admin=false)',
                v_edge.member_role, v_edge.target_role;
        END IF;
    END LOOP;

    -- 5. Reject any unexpected outbound OR inbound membership involving the 3 login wrappers.
    --    Allow only PostgreSQL 16+'s automatic CREATEROLE admin row (current_user -> wrapper
    --    with admin_option=true, inherit_option=false, set_option=false) when current_user is
    --    not itself a pgapp_* runtime/privilege role.
    SELECT string_agg(g.rolname || '->' || r.rolname, ', ' ORDER BY g.rolname, r.rolname)
      INTO v_bad
      FROM pg_catalog.pg_auth_members m
      JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
      JOIN pg_catalog.pg_roles g ON g.oid = m.member
     WHERE (
           g.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
           OR r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
       )
       AND NOT (
           (g.rolname = 'pgapp_app_login'    AND r.rolname = 'pgapp_app') OR
           (g.rolname = 'pgapp_worker_login' AND r.rolname = 'pgapp_worker') OR
           (g.rolname = 'pgapp_maint_login'  AND r.rolname = 'pgapp_maint') OR
           (
               r.rolname IN ('pgapp_app_login', 'pgapp_worker_login', 'pgapp_maint_login')
               AND g.rolname = current_user
               AND g.rolname NOT LIKE 'pgapp\_%' ESCAPE '\'
               AND g.rolcreaterole = TRUE
               AND g.rolsuper = FALSE
               AND m.admin_option = TRUE
               AND m.inherit_option = FALSE
               AND m.set_option = FALSE
           )
       );

    IF v_bad IS NOT NULL THEN
        RAISE EXCEPTION 'migration 202 aborted: unexpected wrapper memberships: %', v_bad;
    END IF;

    -- 6. Reject any forbidden cross-role membership among privilege roles.
    SELECT string_agg(g.rolname || '->' || r.rolname, ', ' ORDER BY g.rolname, r.rolname)
      INTO v_bad
      FROM pg_catalog.pg_auth_members m
      JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
      JOIN pg_catalog.pg_roles g ON g.oid = m.member
     WHERE g.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
       AND r.rolname IN ('pgapp_app', 'pgapp_worker', 'pgapp_maint')
       AND NOT (
           (g.rolname = 'pgapp_worker' AND r.rolname = 'pgapp_app') OR
           (g.rolname = 'pgapp_maint'  AND r.rolname = 'pgapp_app')
       );

    IF v_bad IS NOT NULL THEN
        RAISE EXCEPTION 'migration 202 aborted: unexpected privilege-role memberships: %', v_bad;
    END IF;
END $$;
