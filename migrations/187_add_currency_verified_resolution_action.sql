-- Migration 187: Add 'settled_after_currency_verified' to unmatched_gateway_receipts.resolution_action CHECK (P-5)
--
-- Forward-only expansion (historical migrations 020, 093, 155, 186 untouched).
-- Preserves all 3 existing resolution_action values ('refunded', 'applied_as_credit', 'written_off')
-- and adds 'settled_after_currency_verified' for automatic settlement after authoritative INR
-- currency verification on a held currency_missing (UNKNOWN) receipt.
--
-- Intentionally leaves chk_unmatched_action_when_resolved, chk_unmatched_resolved_coupling,
-- and chk_unmatched_refund_link intact.

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    v_conname TEXT;
BEGIN
    FOR v_conname IN
        SELECT conname
        FROM pg_constraint
        WHERE conrelid = 'public.unmatched_gateway_receipts'::regclass
          AND contype = 'c'
          AND pg_get_constraintdef(oid) LIKE '%applied_as_credit%'
    LOOP
        EXECUTE format('ALTER TABLE public.unmatched_gateway_receipts DROP CONSTRAINT %I', v_conname);
    END LOOP;

    ALTER TABLE public.unmatched_gateway_receipts
        ADD CONSTRAINT unmatched_gateway_receipts_resolution_action_check
        CHECK (resolution_action IS NULL OR resolution_action IN (
            'refunded',
            'applied_as_credit',
            'written_off',
            'settled_after_currency_verified'
        ));
END $$;
