SET lock_timeout = '5s';

-- Migration 143: one-time requeue constraint + payout reconciliation case events
-- Phase 3 remediation (Findings 2 & 6).

BEGIN;

-- ─── Part A: One-time requeue CHECK constraint ────────────────────────────────
-- Prevents any UPDATE from ever setting requeue_count > 1 on a payment_command
-- row, enforcing the invariant at the database level in addition to the service
-- and SQL predicate guards added in Phase 3.

ALTER TABLE payment_commands
  ADD CONSTRAINT chk_payment_commands_requeue_count_max_once
  CHECK (requeue_count <= 1);

-- ─── Part B: Payout reconciliation case events (append-only audit) ────────────
-- Records the lifecycle of each payout reconciliation case as an ordered,
-- immutable sequence of events (proposal_created, approved, rejected).
-- INSERT is allowed for the application role; UPDATE and DELETE are blocked.

CREATE TABLE payout_reconciliation_case_events (
  id          BIGSERIAL    PRIMARY KEY,
  case_id     UUID         NOT NULL REFERENCES platform_payout_reconciliation_cases(id) ON DELETE RESTRICT,
  event_type  TEXT         NOT NULL CHECK (event_type IN ('proposal_created', 'approved', 'rejected')),
  actor_id    UUID         NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  reason      TEXT         NOT NULL CHECK (length(trim(reason)) >= 3),
  evidence_ref  TEXT,
  evidence_hash TEXT,
  metadata    JSONB,
  created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

-- Index for fast per-case event retrieval ordered by time.
CREATE INDEX idx_payout_case_events_case_id_created
  ON payout_reconciliation_case_events (case_id, created_at);

-- Append-only enforcement: prevent any UPDATE or DELETE via triggers that raise
-- an exception at the database level (compatible with both PostgreSQL 14-17).
CREATE OR REPLACE FUNCTION fn_payout_case_events_immutable()
  RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'payout_reconciliation_case_events rows are immutable; UPDATE and DELETE are not permitted';
END;
$$;

CREATE TRIGGER trg_payout_case_events_no_update
  BEFORE UPDATE ON payout_reconciliation_case_events
  FOR EACH ROW EXECUTE FUNCTION fn_payout_case_events_immutable();

CREATE TRIGGER trg_payout_case_events_no_delete
  BEFORE DELETE ON payout_reconciliation_case_events
  FOR EACH ROW EXECUTE FUNCTION fn_payout_case_events_immutable();

-- ─── Grants for the application role ─────────────────────────────────────────
-- The app role may INSERT and SELECT events (never UPDATE or DELETE).
GRANT SELECT, INSERT ON payout_reconciliation_case_events TO pgapp_app;
GRANT USAGE, SELECT ON SEQUENCE payout_reconciliation_case_events_id_seq TO pgapp_app;

COMMIT;
