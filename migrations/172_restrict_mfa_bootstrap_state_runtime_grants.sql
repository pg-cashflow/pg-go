-- 172_restrict_mfa_bootstrap_state_runtime_grants.sql
--
-- Purpose (C2-DB-01):
--   Explicitly revoke unintended runtime-role privileges on public.mfa_bootstrap_state.
--   Earlier migrations (057, 058, 069) configured ALTER DEFAULT PRIVILEGES granting DML
--   to pgapp_app, pgapp_maint, and pgapp_worker. Migration 170 revoked only PUBLIC when
--   creating public.mfa_bootstrap_state, leaving those three runtime roles with direct
--   SELECT, INSERT, UPDATE, and DELETE privileges.
--
--   Only pgapp_auth_writer (NOLOGIN SECURITY DEFINER owner of the MFA bootstrap helpers)
--   needs SELECT, INSERT, and UPDATE on public.mfa_bootstrap_state.

SET LOCAL lock_timeout = '5s';

REVOKE ALL PRIVILEGES ON TABLE public.mfa_bootstrap_state
    FROM pgapp_app, pgapp_maint, pgapp_worker;

REVOKE ALL PRIVILEGES ON TABLE public.mfa_bootstrap_state
    FROM PUBLIC;

-- Re-assert the minimal required grants for the NOLOGIN definer owner.
GRANT SELECT, INSERT, UPDATE ON TABLE public.mfa_bootstrap_state
    TO pgapp_auth_writer;
