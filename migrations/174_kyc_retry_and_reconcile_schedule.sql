-- 174_kyc_retry_and_reconcile_schedule.sql
-- C3-RETRY-02 / C3-REC-02: Durable provider retry scheduling and fair reconciliation ordering.
-- Keeps existing rows compatible (attempt_count defaults to 0; nullable scheduling columns).
-- Never store raw provider error bodies in last_failure_code or last_provider_status.

ALTER TABLE kyc_verification
    ADD COLUMN IF NOT EXISTS attempt_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_provider_status TEXT,
    ADD COLUMN IF NOT EXISTS last_failure_code TEXT,
    ADD COLUMN IF NOT EXISTS last_retry_after TIMESTAMPTZ;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'chk_kyc_verification_attempt_count_nonneg'
    ) THEN
        ALTER TABLE kyc_verification
            ADD CONSTRAINT chk_kyc_verification_attempt_count_nonneg
            CHECK (attempt_count >= 0);
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'chk_kyc_verification_last_failure_code_allowlist'
    ) THEN
        ALTER TABLE kyc_verification
            ADD CONSTRAINT chk_kyc_verification_last_failure_code_allowlist
            CHECK (
                last_failure_code IS NULL OR last_failure_code IN (
                    'provider_rate_limited',
                    'provider_timeout',
                    'provider_5xx',
                    'provider_pending',
                    'provider_auth_error',
                    'reconcile_error',
                    'max_attempts_exceeded'
                )
            );
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_kyc_verification_reconcile_schedule
    ON kyc_verification (next_attempt_at ASC NULLS FIRST, created_at ASC, id ASC)
    WHERE status IN ('pending', 'request_unknown');
