-- Migration 184: Payment Reconciliation Exceptions RLS (P-3) & Hardened Correction-Link Trigger (C-2)
--
-- Forward-only remediation of Migration 180 without altering historical migrations 145 or 180:
--   P-3: Grant narrow property-scoped SELECT and INSERT (explicitly NO UPDATE, NO DELETE) on
--        public.payment_reconciliation_exceptions to pgapp_app with separate fail-closed RLS policies.
--        Unblocks Platform Ops refund recovery (WithinRefundRecoveryTx Phase 2) and owner manual
--        needs_review resolution (ReconcileRefundTransition), plus GetOpenReconciliationExceptionsBatch.
--   C-2: Create dedicated non-login, NOBYPASSRLS role pgapp_recon_trigger_validator with narrow
--        SELECT-only access on public.financial_corrections and public.payments (preserving FORCE RLS
--        and keeping zero direct financial_corrections access for pgapp_platform_ops). Redefine
--        public.trg_validate_pay_recon_exc_correction_link() as SECURITY DEFINER with hardened
--        search_path = pg_catalog, public, pg_temp, owned by pgapp_recon_trigger_validator, with
--        REVOKE ALL FROM PUBLIC, enforcing property, correction, tenant, immutability, and forward-only
--        status transition invariants.

SET lock_timeout = '5s';

-- ============================================================================
-- 1. P-3: Narrow property-scoped SELECT and INSERT for pgapp_app
-- ============================================================================
REVOKE UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON public.payment_reconciliation_exceptions FROM pgapp_app;
GRANT SELECT, INSERT ON public.payment_reconciliation_exceptions TO pgapp_app;

DROP POLICY IF EXISTS payment_reconciliation_exceptions_app_select ON public.payment_reconciliation_exceptions;
CREATE POLICY payment_reconciliation_exceptions_app_select ON public.payment_reconciliation_exceptions
    FOR SELECT TO pgapp_app
    USING (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
    );

DROP POLICY IF EXISTS payment_reconciliation_exceptions_app_insert ON public.payment_reconciliation_exceptions;
CREATE POLICY payment_reconciliation_exceptions_app_insert ON public.payment_reconciliation_exceptions
    FOR INSERT TO pgapp_app
    WITH CHECK (
        property_id = NULLIF(current_setting('app.current_property_id', true), '')::uuid
        AND status = 'open'
        AND resolved_by IS NULL
        AND resolved_at IS NULL
        AND resolution_note IS NULL
    );

-- ============================================================================
-- 2. C-2: Dedicated non-login, NOBYPASSRLS trigger validator role + RLS SELECT
-- ============================================================================
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgapp_recon_trigger_validator') THEN
        CREATE ROLE pgapp_recon_trigger_validator
            WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS NOLOGIN;
    ELSE
        ALTER ROLE pgapp_recon_trigger_validator
            WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS NOLOGIN;
    END IF;
    -- Ensure the migration runner role can transfer function ownership to pgapp_recon_trigger_validator.
    EXECUTE format('GRANT pgapp_recon_trigger_validator TO %I', current_user);
END $$;

GRANT USAGE ON SCHEMA public TO pgapp_recon_trigger_validator;
REVOKE ALL ON public.financial_corrections FROM pgapp_recon_trigger_validator;
REVOKE ALL ON public.payments FROM pgapp_recon_trigger_validator;
GRANT SELECT ON public.financial_corrections TO pgapp_recon_trigger_validator;
GRANT SELECT ON public.payments TO pgapp_recon_trigger_validator;

-- Narrow SELECT-only RLS policies for pgapp_recon_trigger_validator so FORCE RLS stays enforced
-- on financial_corrections and payments while SECURITY DEFINER trigger validation can read parent rows.
DROP POLICY IF EXISTS financial_corrections_recon_validator_select ON public.financial_corrections;
CREATE POLICY financial_corrections_recon_validator_select ON public.financial_corrections
    FOR SELECT TO pgapp_recon_trigger_validator
    USING (true);

DROP POLICY IF EXISTS payments_recon_validator_select ON public.payments;
CREATE POLICY payments_recon_validator_select ON public.payments
    FOR SELECT TO pgapp_recon_trigger_validator
    USING (true);

-- Explicitly reaffirm pgapp_platform_ops has zero privileges on public.financial_corrections.
REVOKE ALL ON public.financial_corrections FROM pgapp_platform_ops;

-- ============================================================================
-- 3. C-2: Hardened SECURITY DEFINER trigger function
-- ============================================================================
CREATE OR REPLACE FUNCTION public.trg_validate_pay_recon_exc_correction_link()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_matched BOOLEAN;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.property_id IS DISTINCT FROM OLD.property_id
           OR NEW.payment_id IS DISTINCT FROM OLD.payment_id
           OR NEW.refund_id IS DISTINCT FROM OLD.refund_id
           OR NEW.correction_id IS DISTINCT FROM OLD.correction_id
           OR NEW.exception_type IS DISTINCT FROM OLD.exception_type
           OR NEW.amount_paise IS DISTINCT FROM OLD.amount_paise THEN
            RAISE EXCEPTION 'payment_reconciliation_exceptions integrity violation: immutable exception identity fields cannot be modified'
                USING ERRCODE = '23514';
        END IF;

        IF OLD.status = 'resolved' AND NEW.status <> 'resolved' THEN
            RAISE EXCEPTION 'payment_reconciliation_exceptions integrity violation: resolved exception % cannot transition to %',
                OLD.id, NEW.status
                USING ERRCODE = '23514';
        END IF;

        IF OLD.status = 'investigating' AND NEW.status = 'open' THEN
            RAISE EXCEPTION 'payment_reconciliation_exceptions integrity violation: investigating exception % cannot revert to open',
                OLD.id
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT EXISTS (
        SELECT 1
        FROM public.financial_corrections fc
        JOIN public.payments p_orig
          ON p_orig.id = fc.original_payment_id
         AND p_orig.property_id = fc.property_id
        JOIN public.payments p_target
          ON p_target.id = NEW.payment_id
         AND p_target.property_id = NEW.property_id
        WHERE fc.id = NEW.correction_id
          AND fc.property_id = NEW.property_id
          AND NEW.payment_id IN (fc.original_payment_id, fc.reversal_payment_id, fc.corrected_payment_id)
          AND p_target.tenant_id IS NOT DISTINCT FROM p_orig.tenant_id
    ) INTO v_matched;

    IF NOT COALESCE(v_matched, FALSE) THEN
        RAISE EXCEPTION 'payment_reconciliation_exceptions integrity violation: payment % is not validly linked to correction % in property % with matching tenant',
            NEW.payment_id, NEW.correction_id, NEW.property_id
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;

REVOKE ALL ON FUNCTION public.trg_validate_pay_recon_exc_correction_link() FROM PUBLIC;
-- PostgreSQL requires the target owner to hold CREATE on the schema during ALTER FUNCTION ... OWNER TO.
-- Grant and immediately revoke within this single atomic migration transaction so zero CREATE privilege persists.
GRANT CREATE ON SCHEMA public TO pgapp_recon_trigger_validator;
ALTER FUNCTION public.trg_validate_pay_recon_exc_correction_link() OWNER TO pgapp_recon_trigger_validator;
REVOKE CREATE ON SCHEMA public FROM pgapp_recon_trigger_validator;
