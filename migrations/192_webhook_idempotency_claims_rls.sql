-- Migration 192: Harden public.webhook_idempotency_claims privileges and RLS (F-P1-04).
--
-- Purpose:
--   1. Revoke unintended default runtime DML privileges inherited from earlier
--      ALTER DEFAULT PRIVILEGES (057/058/069) from PUBLIC, pgapp_app, pgapp_worker,
--      and pgapp_platform_ops.
--   2. Grant minimal SELECT, INSERT, UPDATE privileges only to pgapp_maint
--      (WebhookIdempotencyRepo runs on maintPool in internal/app/bootstrap.go and never DELETEs).
--   3. Enable and FORCE ROW LEVEL SECURITY with an explicit pgapp_maint-only policy.
--
--   Migration 179_webhook_idempotency_claims.sql remains untouched to preserve
--   schema_migrations checksum immutability.

SET LOCAL lock_timeout = '5s';

REVOKE ALL PRIVILEGES ON TABLE public.webhook_idempotency_claims
    FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint;

GRANT SELECT, INSERT, UPDATE ON TABLE public.webhook_idempotency_claims
    TO pgapp_maint;

ALTER TABLE public.webhook_idempotency_claims ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.webhook_idempotency_claims FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS webhook_idempotency_claims_maint ON public.webhook_idempotency_claims;
CREATE POLICY webhook_idempotency_claims_maint ON public.webhook_idempotency_claims
    FOR ALL
    TO pgapp_maint
    USING (true)
    WITH CHECK (true);
