-- Migration 185: Harden payment_reconciliation_exceptions trigger immutability & role membership
--
-- Forward-only hardening companion to Migration 184 (leaving 145, 180, and 184 untouched):
--   1. Enforce WITH INHERIT FALSE, SET TRUE on current_user's membership in
--      pgapp_recon_trigger_validator (with runtime-role guard per Migration 146) so non-BYPASSRLS
--      owners never inherit the validator's USING (true) RLS policies.
--   2. Lock down id, created_at, and post-resolution audit fields (resolved_by, resolved_at,
--      resolution_note when OLD.status = 'resolved') in public.trg_validate_pay_recon_exc_correction_link().
--   3. Wrap CREATE OR REPLACE FUNCTION in SET LOCAL ROLE pgapp_recon_trigger_validator inside an
--      atomic GRANT/REVOKE CREATE window so the migration is safely re-runnable with INHERIT FALSE.

SET LOCAL lock_timeout = '5s';

DO $$
BEGIN
    IF current_user IN ('pgapp_app', 'pgapp_maint', 'pgapp_worker', 'pgapp_platform_ops') THEN
        RAISE EXCEPTION 'migration 185 must not run as runtime role %', current_user;
    END IF;

    -- Replace default membership with explicit non-inheriting SET-only membership.
    EXECUTE format('REVOKE pgapp_recon_trigger_validator FROM %I', current_user);
    EXECUTE format('GRANT pgapp_recon_trigger_validator TO %I WITH INHERIT FALSE, SET TRUE', current_user);
END $$;

GRANT CREATE ON SCHEMA public TO pgapp_recon_trigger_validator;
SET LOCAL ROLE pgapp_recon_trigger_validator;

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
        IF NEW.id IS DISTINCT FROM OLD.id
           OR NEW.created_at IS DISTINCT FROM OLD.created_at
           OR NEW.property_id IS DISTINCT FROM OLD.property_id
           OR NEW.payment_id IS DISTINCT FROM OLD.payment_id
           OR NEW.refund_id IS DISTINCT FROM OLD.refund_id
           OR NEW.correction_id IS DISTINCT FROM OLD.correction_id
           OR NEW.exception_type IS DISTINCT FROM OLD.exception_type
           OR NEW.amount_paise IS DISTINCT FROM OLD.amount_paise THEN
            RAISE EXCEPTION 'payment_reconciliation_exceptions integrity violation: immutable exception identity fields cannot be modified'
                USING ERRCODE = '23514';
        END IF;

        IF OLD.status = 'resolved' THEN
            IF NEW.status <> 'resolved'
               OR NEW.resolved_by IS DISTINCT FROM OLD.resolved_by
               OR NEW.resolved_at IS DISTINCT FROM OLD.resolved_at
               OR NEW.resolution_note IS DISTINCT FROM OLD.resolution_note THEN
                RAISE EXCEPTION 'payment_reconciliation_exceptions integrity violation: resolved exception % is immutable',
                    OLD.id
                    USING ERRCODE = '23514';
            END IF;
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

RESET ROLE;
REVOKE CREATE ON SCHEMA public FROM pgapp_recon_trigger_validator;
