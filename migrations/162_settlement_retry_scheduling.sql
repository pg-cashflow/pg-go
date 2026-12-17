-- Migration 162: Durable settlement retry scheduling and fair candidate selection on payment_intents.
SET lock_timeout = '5s';

ALTER TABLE payment_intents
  ADD COLUMN IF NOT EXISTS settlement_sync_attempts INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS settlement_next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  ADD COLUMN IF NOT EXISTS settlement_last_attempt_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS settlement_last_error_code TEXT;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'chk_payment_intents_settlement_sync_attempts_nonneg'
  ) THEN
    ALTER TABLE payment_intents
      ADD CONSTRAINT chk_payment_intents_settlement_sync_attempts_nonneg
      CHECK (settlement_sync_attempts >= 0);
  END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_payment_intents_settlement_retry
  ON payment_intents (settlement_next_attempt_at, created_at)
  WHERE provider = 'cashfree' AND status = 'paid';
