-- Migration 194: Revoke UPDATE, DELETE, TRUNCATE on immutable audit tables
-- public.financial_corrections and public.ledger_control_overrides (F-P2-01).
--
-- Purpose:
--   Enforce least-privilege append-only grants for all five principals
--   (PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint)
--   while preserving SELECT and INSERT for legitimate application and
--   maintenance workflows (e.g. RecordCorrection, ReopenTieOut, ledger_log_override).

SET LOCAL lock_timeout = '5s';

REVOKE UPDATE, DELETE, TRUNCATE ON TABLE public.financial_corrections
  FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint;

REVOKE UPDATE, DELETE, TRUNCATE ON TABLE public.ledger_control_overrides
  FROM PUBLIC, pgapp_app, pgapp_worker, pgapp_platform_ops, pgapp_maint;
