-- 177_auth_audit_spool_receipts_rls.sql
--
-- Purpose (C2-DB-02):
--   Harden public.auth_audit_spool_receipts created in 170_auth_audit_spool_receipts.sql:
--   1. Revoke unintended default runtime DML privileges inherited from earlier
--      ALTER DEFAULT PRIVILEGES (057/058/069) from PUBLIC, pgapp_worker, and pgapp_platform_ops.
--   2. Re-assert minimal SELECT, INSERT, DELETE grants only for pgapp_app and pgapp_maint.
--   3. Enable and FORCE ROW LEVEL SECURITY with explicit policies for pgapp_app and pgapp_maint.
--
--   Note: 170_auth_audit_spool_receipts.sql is intentionally left untouched so already-applied
--   migration checksums and migration_gate_test.go references remain valid.

SET LOCAL lock_timeout = '5s';

REVOKE ALL PRIVILEGES ON TABLE public.auth_audit_spool_receipts
    FROM PUBLIC, pgapp_worker, pgapp_platform_ops;

REVOKE ALL PRIVILEGES ON TABLE public.auth_audit_spool_receipts
    FROM pgapp_app, pgapp_maint;

GRANT SELECT, INSERT, DELETE ON TABLE public.auth_audit_spool_receipts
    TO pgapp_app, pgapp_maint;

ALTER TABLE public.auth_audit_spool_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.auth_audit_spool_receipts FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS auth_audit_spool_receipts_app ON public.auth_audit_spool_receipts;
CREATE POLICY auth_audit_spool_receipts_app ON public.auth_audit_spool_receipts
    FOR ALL
    TO pgapp_app
    USING (true)
    WITH CHECK (true);

DROP POLICY IF EXISTS auth_audit_spool_receipts_maint ON public.auth_audit_spool_receipts;
CREATE POLICY auth_audit_spool_receipts_maint ON public.auth_audit_spool_receipts
    FOR ALL
    TO pgapp_maint
    USING (true)
    WITH CHECK (true);
