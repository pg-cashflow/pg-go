-- 146_platform_ops_owner_set_option.sql
--
-- In PostgreSQL 16+, CREATEROLE grants the creating role ADMIN OPTION with
-- INHERIT FALSE, SET FALSE by default. Grant SET TRUE (keeping INHERIT FALSE)
-- on pgapp_platform_ops to CURRENT_USER when CURRENT_USER is the DB owner/migrator
-- so WithinPlatformOpsTx can execute SET LOCAL ROLE pgapp_platform_ops when
-- sharing a pool in non-production/test environments.
-- Never grants membership to pgapp_app, pgapp_maint, or pgapp_worker.

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    can_set BOOLEAN;
BEGIN
    IF CURRENT_USER IN ('pgapp_app', 'pgapp_maint', 'pgapp_worker', 'pgapp_platform_ops') THEN
        RAISE EXCEPTION 'migration 146 must run as database owner/migrator, not %', CURRENT_USER;
    END IF;

    EXECUTE format('GRANT pgapp_platform_ops TO %I WITH INHERIT FALSE, SET TRUE', CURRENT_USER);

    SELECT bool_or(m.set_option) INTO can_set
    FROM pg_auth_members m
    JOIN pg_roles r ON r.oid = m.roleid
    JOIN pg_roles g ON g.oid = m.member
    WHERE r.rolname = 'pgapp_platform_ops' AND g.rolname = CURRENT_USER;

    IF can_set IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'migration 146 verification failed: % lacks set_option on pgapp_platform_ops', CURRENT_USER;
    END IF;
END $$;
