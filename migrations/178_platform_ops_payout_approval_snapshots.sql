-- 178_platform_ops_payout_approval_snapshots.sql
--
-- Purpose (C5-PAY-01):
--   Allow pgapp_platform_ops to atomically write and read immutable HMAC-signed
--   payout_approval_snapshots rows inside ApprovePayoutBatchApprovalCaseSigned so
--   PayoutDispatcher.DispatchBatch can verify the cryptographic approval snapshot
--   binding payee bank instruments and provider verification status.
--
--   Grant is strictly SELECT, INSERT (no UPDATE or DELETE — snapshots remain append-only).

SET LOCAL lock_timeout = '5s';

GRANT SELECT, INSERT ON TABLE public.payout_approval_snapshots
    TO pgapp_platform_ops;

DROP POLICY IF EXISTS payout_approval_snapshots_platform_ops ON public.payout_approval_snapshots;
CREATE POLICY payout_approval_snapshots_platform_ops ON public.payout_approval_snapshots
    FOR ALL
    TO pgapp_platform_ops
    USING (true)
    WITH CHECK (true);
