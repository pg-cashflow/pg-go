-- Additive migration: allow terminal 'order_not_found' status on
-- payment_intent_quarantine and exclude it from the retry scheduler index.
--
-- Does not rewrite any historical rows. Existing statuses ('pending',
-- 'termination_requested', 'needs_review', 'resolved') keep their exact
-- semantics and retry behavior.

ALTER TABLE payment_intent_quarantine
    DROP CONSTRAINT IF EXISTS chk_payment_intent_quarantine_status;

ALTER TABLE payment_intent_quarantine
    ADD CONSTRAINT chk_payment_intent_quarantine_status
    CHECK (status IN ('pending', 'termination_requested', 'needs_review', 'order_not_found', 'resolved'));

DROP INDEX IF EXISTS idx_payment_intent_quarantine_next_check;

CREATE INDEX idx_payment_intent_quarantine_next_check
    ON payment_intent_quarantine (next_check_at, created_at)
    WHERE status NOT IN ('resolved', 'order_not_found');
