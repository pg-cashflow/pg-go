# M7 Go-Live Checklist (Payouts & Payroll)

Use this list before enabling payouts in production.

1. Set `CF_PAYOUT_CLIENT_ID`, `CF_PAYOUT_CLIENT_SECRET`, `CF_PAYOUT_FUNDSOURCE_ID`, and `CF_PAYOUT_WEBHOOK_SECRET`.
2. Set `PAYOUT_ENCRYPTION_SECRET` and `PAYOUT_CHECKSUM_SECRET` (distinct from `JWT_SECRET`).
3. Confirm `property_settings.active_modules["payouts"]` is true for the property.
4. Enforce Platform Operations two-person maker-checker control for payout batch approval and release:
   - Property owner creates and attests the payout batch (with step-up authentication).
   - Manager cannot approve or release payout batches.
   - Platform Operations maker proposes approval; a distinct Platform Operations checker approves release (no owner-only release bypass, including solo-owner properties).
5. Preserve Platform Operations two-person control on payout reconciliation (`migrations/124_platform_payout_reconciliation_cases.sql`); require Cashfree or bank evidence and fail closed when missing.
6. Verify `pgapp_worker` jobs use `DATABASE_WORKER_URL`.
7. [x] Complete R9-F3 and R9-F4 from `RLS_D1_STATUS.md` before multi-property production (completed: migrations 087, ScopedDB wiring, and isolation tests).
8. Verify encrypted custom-format backup recovery using `scripts/restore-test.sh` with `BACKUP_AGE_IDENTITY` against a real `.dump.age` artifact before enabling production payouts.
