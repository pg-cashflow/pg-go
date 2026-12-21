SET lock_timeout = '5s';

-- Migration 176: Platform Operations Payout Batch Maker-Checker Approval Cases
-- Purpose: Separate owner financial intent/submission from Platform Operations two-person
-- release authority. Mirrors Migration 124's separate-case pattern using Migration 145's
-- dedicated pgapp_platform_ops RLS role (no app.is_platform_ops bypass for pgapp_app).

-- 1. Extend payout_batches status CHECK constraint to include 'pending_approval'.
ALTER TABLE payout_batches
    DROP CONSTRAINT IF EXISTS payout_batches_status_check;

ALTER TABLE payout_batches
    ADD CONSTRAINT payout_batches_status_check
    CHECK (status IN (
        'draft',
        'pending_approval',
        'approved',
        'processing',
        'dispatch_unknown',
        'completed',
        'partially_failed',
        'failed',
        'cancelled'
    ));

-- 2. Create immutable approval-case table (rejected cases retained permanently).
CREATE TABLE IF NOT EXISTS platform_payout_batch_approval_cases (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    payout_batch_id UUID NOT NULL REFERENCES payout_batches(id) ON DELETE RESTRICT,
    property_id UUID NOT NULL REFERENCES properties(id) ON DELETE RESTRICT,
    maker_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    checker_id UUID REFERENCES users(id) ON DELETE RESTRICT,
    status VARCHAR(32) NOT NULL DEFAULT 'pending',
    batch_snapshot JSONB NOT NULL,
    snapshot_hash TEXT NOT NULL,
    schema_version INT NOT NULL DEFAULT 1,
    notes TEXT NOT NULL,
    evidence_ref TEXT NOT NULL,
    evidence_hash TEXT NOT NULL,
    rejection_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reviewed_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_batch_approval_case_status
        CHECK (status IN ('pending', 'approved', 'rejected')),
    CONSTRAINT chk_batch_approval_maker_checker_distinct
        CHECK (checker_id IS NULL OR maker_id <> checker_id),
    CONSTRAINT chk_batch_approval_rejection_reason
        CHECK (status <> 'rejected' OR (rejection_reason IS NOT NULL AND length(btrim(rejection_reason)) > 0))
);

-- At most one active pending case and at most one approved case per batch.
CREATE UNIQUE INDEX IF NOT EXISTS idx_payout_batch_approval_cases_one_pending
    ON platform_payout_batch_approval_cases (payout_batch_id)
    WHERE status = 'pending';

CREATE UNIQUE INDEX IF NOT EXISTS idx_payout_batch_approval_cases_one_approved
    ON platform_payout_batch_approval_cases (payout_batch_id)
    WHERE status = 'approved';

CREATE INDEX IF NOT EXISTS idx_payout_batch_approval_cases_batch
    ON platform_payout_batch_approval_cases (payout_batch_id);
CREATE INDEX IF NOT EXISTS idx_payout_batch_approval_cases_status
    ON platform_payout_batch_approval_cases (status);
CREATE INDEX IF NOT EXISTS idx_payout_batch_approval_cases_maker
    ON platform_payout_batch_approval_cases (maker_id);
CREATE INDEX IF NOT EXISTS idx_payout_batch_approval_cases_checker
    ON platform_payout_batch_approval_cases (checker_id)
    WHERE checker_id IS NOT NULL;

-- 3. Strict RLS isolation following Migration 145 (pgapp_platform_ops only).
ALTER TABLE platform_payout_batch_approval_cases ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_payout_batch_approval_cases FORCE ROW LEVEL SECURITY;

REVOKE ALL ON platform_payout_batch_approval_cases FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_maint;
GRANT SELECT, INSERT, UPDATE ON platform_payout_batch_approval_cases TO pgapp_platform_ops;
GRANT SELECT ON platform_payout_batch_approval_cases TO pgapp_maint;

DROP POLICY IF EXISTS payout_batch_approval_cases_platform_ops ON platform_payout_batch_approval_cases;
CREATE POLICY payout_batch_approval_cases_platform_ops ON platform_payout_batch_approval_cases
    FOR ALL TO pgapp_platform_ops
    USING (true)
    WITH CHECK (true);

DROP POLICY IF EXISTS payout_batch_approval_cases_maint_select ON platform_payout_batch_approval_cases;
CREATE POLICY payout_batch_approval_cases_maint_select ON platform_payout_batch_approval_cases
    FOR SELECT TO pgapp_maint
    USING (true);
