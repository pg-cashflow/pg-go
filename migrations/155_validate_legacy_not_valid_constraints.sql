SET lock_timeout = '5s';

-- Migration 155 (C6-02): Preflight cleanup and VALIDATE CONSTRAINT for the 7 legacy
-- NOT VALID check constraints introduced in migrations 064 and 093.
-- Idempotent: each VALIDATE CONSTRAINT only runs if convalidated IS FALSE.

-- ─── 1. property_finance_settings preflight & validation (migration 064) ───────

UPDATE property_finance_settings
SET fiscal_month_start_day = LEAST(GREATEST(fiscal_month_start_day, 1), 28)
WHERE fiscal_month_start_day < 1 OR fiscal_month_start_day > 28;

UPDATE property_finance_settings
SET tdr_effective_bps = LEAST(GREATEST(tdr_effective_bps, 0), 10000)
WHERE tdr_effective_bps < 0 OR tdr_effective_bps > 10000;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'chk_property_finance_settings_fiscal_day' AND NOT convalidated
    ) THEN
        ALTER TABLE property_finance_settings
            VALIDATE CONSTRAINT chk_property_finance_settings_fiscal_day;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'chk_property_finance_settings_tdr_bps' AND NOT convalidated
    ) THEN
        ALTER TABLE property_finance_settings
            VALIDATE CONSTRAINT chk_property_finance_settings_tdr_bps;
    END IF;
END $$;

-- ─── 2. approval_policies preflight & validation (migration 064) ───────────────

UPDATE approval_policies
SET single_expense_limit_paise     = LEAST(GREATEST(single_expense_limit_paise, 0), 100000000000),
    manager_daily_limit_paise      = LEAST(GREATEST(manager_daily_limit_paise, 0), 100000000000),
    manager_monthly_limit_paise    = LEAST(GREATEST(manager_monthly_limit_paise, 0), 100000000000),
    owner_approval_threshold_paise = LEAST(GREATEST(owner_approval_threshold_paise, 0), 100000000000),
    reimbursement_threshold_paise  = LEAST(GREATEST(reimbursement_threshold_paise, 0), 100000000000)
WHERE single_expense_limit_paise < 0 OR single_expense_limit_paise > 100000000000
   OR manager_daily_limit_paise < 0 OR manager_daily_limit_paise > 100000000000
   OR manager_monthly_limit_paise < 0 OR manager_monthly_limit_paise > 100000000000
   OR owner_approval_threshold_paise < 0 OR owner_approval_threshold_paise > 100000000000
   OR reimbursement_threshold_paise < 0 OR reimbursement_threshold_paise > 100000000000;

UPDATE approval_policies
SET manager_daily_limit_paise   = GREATEST(manager_daily_limit_paise, single_expense_limit_paise),
    manager_monthly_limit_paise = GREATEST(manager_monthly_limit_paise, GREATEST(manager_daily_limit_paise, single_expense_limit_paise))
WHERE single_expense_limit_paise > manager_daily_limit_paise
   OR manager_daily_limit_paise > manager_monthly_limit_paise;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'chk_approval_policies_non_negative' AND NOT convalidated
    ) THEN
        ALTER TABLE approval_policies
            VALIDATE CONSTRAINT chk_approval_policies_non_negative;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'chk_approval_policies_max_ceiling' AND NOT convalidated
    ) THEN
        ALTER TABLE approval_policies
            VALIDATE CONSTRAINT chk_approval_policies_max_ceiling;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'chk_approval_policies_ordering' AND NOT convalidated
    ) THEN
        ALTER TABLE approval_policies
            VALIDATE CONSTRAINT chk_approval_policies_ordering;
    END IF;
END $$;

-- ─── 3. unmatched_gateway_receipts preflight & validation (migration 093) ──────

UPDATE unmatched_gateway_receipts
SET resolution_action = 'written_off',
    resolution_notes  = COALESCE(NULLIF(resolution_notes, ''), 'backfilled legacy resolved receipt action during constraint validation')
WHERE status = 'resolved' AND resolution_action IS NULL;

-- Fail closed if any legacy row claims resolution_action='refunded' without a refund FK.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM unmatched_gateway_receipts
        WHERE resolution_action = 'refunded' AND resolution_refund_id IS NULL
    ) THEN
        RAISE EXCEPTION 'migration 155 blocked: unmatched_gateway_receipts has refunded rows with NULL resolution_refund_id; reconcile before validating chk_unmatched_refund_link';
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'chk_unmatched_action_when_resolved' AND NOT convalidated
    ) THEN
        ALTER TABLE unmatched_gateway_receipts
            VALIDATE CONSTRAINT chk_unmatched_action_when_resolved;
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'chk_unmatched_refund_link' AND NOT convalidated
    ) THEN
        ALTER TABLE unmatched_gateway_receipts
            VALIDATE CONSTRAINT chk_unmatched_refund_link;
    END IF;
END $$;
