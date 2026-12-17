-- Migration 161: Add optional dedup_key on outbox_events for idempotent domain-to-outbox enqueueing.
SET lock_timeout = '5s';

ALTER TABLE outbox_events
  ADD COLUMN IF NOT EXISTS dedup_key TEXT;

CREATE UNIQUE INDEX IF NOT EXISTS uq_outbox_events_dedup_key
  ON outbox_events (dedup_key)
  WHERE dedup_key IS NOT NULL;
