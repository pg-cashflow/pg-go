-- 179_webhook_idempotency_claims.sql
-- WEBHOOK-IDEMPOTENCY-02: Atomic, lease-backed webhook idempotency claims.
-- Stores payload SHA-256 hash, processing state, fencing token, and lease expiry
-- so concurrent duplicate webhook deliveries coordinate safely across replicas
-- and crashes without weakening the PAYMENT_SETTLED natural-key financial invariant.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS webhook_idempotency_claims (
    provider        TEXT        NOT NULL,
    idempotency_key TEXT        NOT NULL,
    payload_hash    TEXT        NOT NULL,
    status          TEXT        NOT NULL,
    fence_token     UUID        NOT NULL,
    lease_expires_at TIMESTAMPTZ NOT NULL,
    response_status INT,
    last_error      TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at    TIMESTAMPTZ,
    PRIMARY KEY (provider, idempotency_key),
    CONSTRAINT chk_webhook_idempotency_claims_status
        CHECK (status IN ('processing', 'completed', 'failed'))
);

CREATE INDEX IF NOT EXISTS idx_webhook_idempotency_claims_lease
    ON webhook_idempotency_claims (status, lease_expires_at)
    WHERE status = 'processing';
