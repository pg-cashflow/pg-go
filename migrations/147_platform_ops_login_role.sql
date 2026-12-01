-- 147_platform_ops_login_role.sql
--
-- Create dedicated least-privilege login identity `pgapp_platform_ops_login`
-- (LOGIN, NOINHERIT, NOSUPERUSER, NOCREATEDB, NOCREATEROLE, NOREPLICATION, NOBYPASSRLS)
-- with SET TRUE, INHERIT FALSE membership in `pgapp_platform_ops`.
-- Password must be provisioned out-of-band by the environment/DBA; no password
-- is stored in migration SQL.

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    v_can_login  BOOLEAN;
    v_inherit    BOOLEAN;
    v_super      BOOLEAN;
    v_bypass     BOOLEAN;
    v_mem_inh    BOOLEAN;
    v_mem_set    BOOLEAN;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_platform_ops') THEN
        RAISE EXCEPTION 'migration 147 aborted: pgapp_platform_ops role does not exist';
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_platform_ops_login') THEN
        CREATE ROLE pgapp_platform_ops_login
            WITH LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        ALTER ROLE pgapp_platform_ops_login
            WITH LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_auth_members m
        JOIN pg_roles r ON r.oid = m.roleid
        JOIN pg_roles g ON g.oid = m.member
        WHERE r.rolname = 'pgapp_platform_ops' AND g.rolname = 'pgapp_platform_ops_login'
    ) THEN
        REVOKE pgapp_platform_ops FROM pgapp_platform_ops_login;
    END IF;

    GRANT pgapp_platform_ops TO pgapp_platform_ops_login WITH INHERIT FALSE, SET TRUE;

    SELECT rolcanlogin, rolinherit, rolsuper, rolbypassrls
    INTO v_can_login, v_inherit, v_super, v_bypass
    FROM pg_roles
    WHERE rolname = 'pgapp_platform_ops_login';

    IF v_can_login IS DISTINCT FROM TRUE OR v_inherit IS DISTINCT FROM FALSE OR v_super IS DISTINCT FROM FALSE OR v_bypass IS DISTINCT FROM FALSE THEN
        RAISE EXCEPTION 'migration 147 verification failed: pgapp_platform_ops_login attributes invalid (login=%, inherit=%, super=%, bypass=%)',
            v_can_login, v_inherit, v_super, v_bypass;
    END IF;

    SELECT m.inherit_option, m.set_option
    INTO v_mem_inh, v_mem_set
    FROM pg_auth_members m
    JOIN pg_roles r ON r.oid = m.roleid
    JOIN pg_roles g ON g.oid = m.member
    WHERE r.rolname = 'pgapp_platform_ops' AND g.rolname = 'pgapp_platform_ops_login';

    IF v_mem_inh IS DISTINCT FROM FALSE OR v_mem_set IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'migration 147 verification failed: pgapp_platform_ops_login membership invalid (inherit_option=%, set_option=%)',
            v_mem_inh, v_mem_set;
    END IF;
END $$;
