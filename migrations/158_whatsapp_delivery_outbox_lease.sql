-- Lease, per-claim fencing token, and retry scheduling columns for durable outbox polling
-- on notification_deliveries. Enables concurrency-safe claiming (FOR UPDATE SKIP LOCKED +
-- claimed_until + claim_token) and crash recovery without holding DB transactions open
-- during external HTTP calls.

SET lock_timeout = '5s';

ALTER TABLE notification_deliveries
  ADD COLUMN IF NOT EXISTS claimed_by    TEXT,
  ADD COLUMN IF NOT EXISTS claim_token   UUID,
  ADD COLUMN IF NOT EXISTS claimed_until TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS next_retry_at TIMESTAMPTZ;

ALTER TABLE notification_deliveries
  DROP CONSTRAINT IF EXISTS notification_deliveries_status_check;

ALTER TABLE notification_deliveries
  ADD CONSTRAINT notification_deliveries_status_check
  CHECK (status IN ('pending', 'sent', 'failed', 'skipped_pref', 'skipped_no_contact'));

CREATE INDEX IF NOT EXISTS idx_notification_deliveries_whatsapp_outbox
  ON notification_deliveries (updated_at ASC)
  WHERE channel = 'whatsapp' AND status IN ('pending', 'failed');
