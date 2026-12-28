-- Migration 190: Explicit opt-in flag on budgets for scheduled recurring expense generation (F-P0-01).
-- Budgets default to auto_accrue = FALSE so planning targets never fabricate ledger expenses.
SET LOCAL lock_timeout = '5s';

ALTER TABLE budgets
  ADD COLUMN IF NOT EXISTS auto_accrue BOOLEAN NOT NULL DEFAULT FALSE;
