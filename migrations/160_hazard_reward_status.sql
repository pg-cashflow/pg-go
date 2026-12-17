-- Migration 160: Track explicit hazard reward_status for crash-safe reward recovery and DPDP eligibility holds.
SET lock_timeout = '5s';

ALTER TABLE hazards
  ADD COLUMN IF NOT EXISTS reward_status VARCHAR(32) NOT NULL DEFAULT 'pending';

UPDATE hazards
SET reward_status = CASE
  WHEN points_awarded THEN 'awarded'
  WHEN status = 'rejected' THEN 'skipped_rejected'
  ELSE 'pending'
END
WHERE reward_status = 'pending';

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'chk_hazards_reward_status'
  ) THEN
    ALTER TABLE hazards
      ADD CONSTRAINT chk_hazards_reward_status
      CHECK (reward_status IN (
        'pending',
        'awarded',
        'skipped_minor',
        'skipped_opt_out',
        'skipped_rejected',
        'held_age_verification'
      ));
  END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_hazards_reward_held
  ON hazards (property_id, reported_by_tenant_id)
  WHERE status = 'resolved' AND reward_status = 'held_age_verification';
