-- Migration 186: Expand unmatched_gateway_receipts.failure_reason CHECK constraint (P-2)
--
-- Forward-only expansion (historical migration 020 untouched).
-- Preserves all 6 existing failure_reason values and adds the 5 production quarantine
-- reasons emitted by OrderSettlementService and Cashfree refund webhook handlers:
--   - currency_mismatch
--   - currency_missing
--   - missing_required_identity_fields
--   - refund_payment_mismatch
--   - refund_amount_mismatch

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    v_conname TEXT;
BEGIN
    -- Drop any existing CHECK constraint on unmatched_gateway_receipts referencing failure_reason
    -- (handles both default PostgreSQL naming and custom names idempotently).
    FOR v_conname IN
        SELECT conname
        FROM pg_constraint
        WHERE conrelid = 'public.unmatched_gateway_receipts'::regclass
          AND contype = 'c'
          AND pg_get_constraintdef(oid) LIKE '%failure_reason%'
    LOOP
        EXECUTE format('ALTER TABLE public.unmatched_gateway_receipts DROP CONSTRAINT %I', v_conname);
    END LOOP;

    ALTER TABLE public.unmatched_gateway_receipts
        ADD CONSTRAINT unmatched_gateway_receipts_failure_reason_check
        CHECK (failure_reason IN (
            'amount_mismatch',
            'unknown_order',
            'due_already_settled',
            'session_superseded',
            'duplicate_payment',
            'payment_not_found',
            'currency_mismatch',
            'currency_missing',
            'missing_required_identity_fields',
            'refund_payment_mismatch',
            'refund_amount_mismatch'
        ));
END $$;
