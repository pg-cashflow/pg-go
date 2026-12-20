-- 175_kyc_digilocker_doc_fetch_state.sql
-- KYC-02: Durable, concurrency-safe, at-most-once DigiLocker document retrieval state machine.
-- Guarantees that repeated callbacks, concurrent webhook deliveries, or browser polling can
-- never issue a second billed GET /digilocker/document/AADHAAR request for the same session.
--
-- States:
--   not_started       - No retrieval attempt has been claimed.
--   in_flight         - One caller holds the atomic retrieval claim.
--   fetched           - Cashfree returned HTTP 200 with valid document data (terminal).
--   awaiting_provider - Cashfree returned HTTP 202; claim stays consumed, no second request.
--   failed            - Definitive failure (e.g. AADHAAR_NOT_LINKED, consent missing, provider 4xx) (terminal).
--   outcome_unknown   - Timeout, transport failure, or stale in_flight claim (terminal for this session).
--
-- Invariant: No transition returns to 'not_started' after a retrieval claim succeeds.

SET lock_timeout = '5s';

ALTER TABLE kyc_verification
    ADD COLUMN IF NOT EXISTS digilocker_doc_fetch_status TEXT NOT NULL DEFAULT 'not_started',
    ADD COLUMN IF NOT EXISTS digilocker_doc_fetch_claim_id UUID,
    ADD COLUMN IF NOT EXISTS digilocker_doc_fetch_claimed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS digilocker_doc_fetch_completed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS digilocker_doc_fetch_failure_code TEXT;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'chk_kyc_verification_doc_fetch_status'
    ) THEN
        ALTER TABLE kyc_verification
            ADD CONSTRAINT chk_kyc_verification_doc_fetch_status
            CHECK (
                digilocker_doc_fetch_status IN (
                    'not_started',
                    'in_flight',
                    'fetched',
                    'awaiting_provider',
                    'failed',
                    'outcome_unknown'
                )
            );
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'chk_kyc_verification_doc_fetch_failure_code_allowlist'
    ) THEN
        ALTER TABLE kyc_verification
            ADD CONSTRAINT chk_kyc_verification_doc_fetch_failure_code_allowlist
            CHECK (
                digilocker_doc_fetch_failure_code IS NULL OR digilocker_doc_fetch_failure_code IN (
                    'eaadhaar_not_available',
                    'aadhaar_consent_missing',
                    'not_authenticated',
                    'aadhaar_not_linked',
                    'provider_pending_202',
                    'provider_error',
                    'provider_timeout',
                    'stale_claim_timeout',
                    'status_check_failed'
                )
            );
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_kyc_verification_doc_fetch_in_flight
    ON kyc_verification (digilocker_doc_fetch_claimed_at ASC, id ASC)
    WHERE method = 'digilocker' AND digilocker_doc_fetch_status = 'in_flight';
