-- Migration 151: Short-lived AEAD-encrypted grace recovery material on refresh_tokens.
-- Allows duplicate /auth/refresh requests within RefreshGraceWindow (30s) to
-- recover the exact same successor cookie if the original Set-Cookie response was
-- lost in transit, without minting a new token or storing plaintext at rest.

ALTER TABLE refresh_tokens
    ADD COLUMN IF NOT EXISTS grace_ciphertext BYTEA NULL,
    ADD COLUMN IF NOT EXISTS grace_expires_at TIMESTAMPTZ NULL;
