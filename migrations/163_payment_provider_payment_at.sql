-- Persist provider-reported payment completion timestamp (e.g. Cashfree payment_time)
-- so gateway refund eligibility checks use authoritative provider time rather than
-- local settlement/reconciliation time.
SET lock_timeout = '5s';

ALTER TABLE payments
    ADD COLUMN IF NOT EXISTS provider_payment_at TIMESTAMPTZ;
