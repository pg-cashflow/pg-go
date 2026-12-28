SET LOCAL lock_timeout = '5s';

-- Migration 181: Exclude corrected original payments from active allocation sums (M-1).
-- Forward-only update to fn_refund_allocation_due_cap_guard() introduced in migration 096.
-- Does not modify historical migration 096.
--
-- Rationale:
-- CorrectPayment inserts a negative reversal payment (provider = 'correction') and a
-- positive replacement payment, plus an immutable financial_corrections row. Because
-- payment_allocations enforces CHECK (amount_paise > 0), no negative allocation row is
-- created for the reversal, so the original payment's allocation row remains in
-- payment_allocations. Excluding financial_corrections.original_payment_id prevents
-- double-counting corrected payments in the per-due refund cap.

CREATE OR REPLACE FUNCTION fn_refund_allocation_due_cap_guard()
RETURNS TRIGGER AS $$
DECLARE
    v_total_paid BIGINT;
    v_departure_adjustments BIGINT;
    v_other_refunded BIGINT;
    v_max_refundable BIGINT;
BEGIN
    IF NEW.due_id IS NULL THEN
        RETURN NEW;
    END IF;

    -- Calculate total active payment allocations to this due (excluding corrected originals)
    SELECT COALESCE(SUM(amount_paise), 0)
    INTO v_total_paid
    FROM payment_allocations
    WHERE due_id = NEW.due_id
      AND NOT EXISTS (
          SELECT 1
          FROM financial_corrections fc
          WHERE fc.original_payment_id = payment_allocations.payment_id
      );

    -- Calculate departure due adjustments if any
    SELECT COALESCE(SUM(amount_paise), 0)
    INTO v_departure_adjustments
    FROM departure_due_adjustments
    WHERE due_id = NEW.due_id;

    -- Calculate all other active refund allocations for this due
    SELECT COALESCE(SUM(ra.amount_paise), 0)
    INTO v_other_refunded
    FROM refund_allocations ra
    JOIN gateway_refunds gr ON gr.id = ra.refund_id
    WHERE ra.due_id = NEW.due_id
      AND gr.status NOT IN ('failed', 'cancelled')
      AND ra.id IS DISTINCT FROM NEW.id;

    v_max_refundable := v_total_paid - v_departure_adjustments - v_other_refunded;
    IF v_max_refundable < 0 THEN
        v_max_refundable := 0;
    END IF;

    IF NEW.amount_paise > v_max_refundable THEN
        RAISE EXCEPTION
            'refund_allocation_due_cap_guard: refund allocation of % paise for due % exceeds remaining refundable limit of % paise (total_paid=%, adjustments=%, other_refunded=%)',
            NEW.amount_paise, NEW.due_id, v_max_refundable, v_total_paid, v_departure_adjustments, v_other_refunded
            USING ERRCODE = '23514'; -- check_violation
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
