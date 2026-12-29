-- Migration 195: Persist provider cf_batch_transfer_id on public.payout_batches (F-P2-13).
--
-- Purpose:
--   Durably record Cashfree's cf_batch_transfer_id on payout_batches immediately after
--   successful RequestBatchTransfer submission (fenced by dispatch_fence_generation)
--   for auditability and reconciliation.

SET LOCAL lock_timeout = '5s';

ALTER TABLE public.payout_batches
  ADD COLUMN IF NOT EXISTS cf_batch_transfer_id TEXT;
