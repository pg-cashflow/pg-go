# Bulk Mark-Paid — Staff Engineer Decision

**Date:** 2026-12-29
**Feature:** `bulk-mark-paid`
**Status:** Proposed (Phase 2 complete; awaiting Phase 3 package approval)
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md`

## Codebase Fit & Pattern Alignment

- **Reuse existing seams:** Do NOT invent a second OTP system, a second Cashfree status enum, or a second payment-event schema.
  - Reuse `domain.PaymentIntentStatus` (`internal/domain/join.go:73-83`) and define a single exported helper `IsBlockingManualSettlement()` covering `initiating`, `created`, `dispatch_unknown`, `needs_review`, `paid`.
  - Reuse `auth.Service.RequestStepUpOTPWithChannel` and `VerifyStepUpOTPSpecific` (`internal/auth/service.go:232, 383`) with a named constant `PurposeBulkMarkPaid = "bulk_mark_paid"`.
  - Reuse `postgres.TxFromContext` / `postgres.AddPostCommit` / `postgres.DetachedPostCommitContext` already used by `Service.MarkCashPaid` (`internal/payment/service.go:780-789`).
- **Keep `handlers_owner_dashboard.go` thin:** Extract bulk batch orchestration out of the HTTP handler into `internal/payment/bulk_cash.go` so business logic and concurrency invariants are directly unit- and integration-testable without Gin boilerplate.
- **Error taxonomy (`internal/apierr/error-codes.json` + `CONTRACT.md`):**
  - Register explicit machine-readable error codes (`bulk_mark_paid.invalid_request`, `bulk_mark_paid.batch_not_found`, `bulk_mark_paid.stale_preview`, `bulk_mark_paid.gateway_intent_in_flight`, `bulk_mark_paid.idempotency_conflict`, `bulk_mark_paid.preview_expired`).
  - Keep `CONTRACT.md` Rev 14 route parity tests (`router_auth_coverage_test.go`, error-code sync checks) green.
- **Logging & PII hygiene:** Never log raw owner phone numbers, OTP codes, or raw payment notes in error logs (consistent with `TestBatch1_C1004_StepUpErrorDoesNotLogRawPhone`). Log only `batch_ref`, `property_id`, `actor_user_id`, `settled_count`, and error code.
- **Surgical scope:** Do not refactor unrelated methods in `handlers_owner_dashboard.go` or `internal/payment/service.go`. Update existing tests in `handlers_owner_dashboard_test.go` to match the hardened contract rather than keeping insecure test assumptions.
