# 10x-Team Handoff — pg-go

## Current Handoff

**From:** Phase 4 Slice T4 Executor (SDE + Senior Engineer)
**To:** User Review Gate → Phase 4 Slice T5 (Pending Explicit Authorization)
**Feature:** `bulk-mark-paid`
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md` (**Accepted**, `65a54dd`)
**Status:** **T4 COMPLETE — PAUSED BEFORE T5.** All T4 exit gates passed (TDD RED→GREEN; `TestBulkCashService_` `-count=2` live PG 17.4 `REQUIRE_DB=1` PASS `7.321s`; `./internal/payment/...` PASS; `go build ./internal/...` PASS). **T5–T6 remain unauthorized** until user reviews T4. Production remains **HOLD**.

### T4 Deliverables & Evidence
- `internal/payment/bulk_cash.go`: Implemented `BulkCashService` (`Preview`, `StepUp`, `Confirm`) with zero `internal/apierr` imports and all 11 dedicated sentinel errors (`ErrBulkInvalidDueCount`, `ErrBulkInvalidDueID`, `ErrBulkDuplicateDue`, `ErrBulkInvalidDueSelection`, `ErrBulkBatchNotFound`, `ErrBulkBatchForbidden`, `ErrBulkStalePreview`, `ErrBulkGatewayIntentInFlight`, `ErrBulkIdempotencyConflict`, `ErrBulkBatchAlreadyConfirmed`, `ErrBulkPreviewExpired`).
  - **Preview:** pre-DB `[]string` UUID parsing & duplicate/count validation (`1..50`), generic `ErrBulkInvalidDueSelection` on missing/cross-property dues, Cashfree/quarantine skip filtering, canonical SHA-256 `payload_hash`, durable `previewed` snapshot (10m TTL), zero OTPs sent.
  - **StepUp:** explicit `payload_hash == batch.PayloadHash` + owner + property + `status='previewed'` + `now < expires_at` validation, issues OTP via `auth.PurposeBulkMarkPaid` bound to `batch.ID` (5m TTL, does not consume OTP).
  - **Confirm:** single `pgapp_app` tx (`SET LOCAL lock_timeout = '5s'`), exact C1 sequence (`AcquireIdempotencyLock` → `LockByIdempotencyKeyForUpdate` pre-OTP replay / `ErrBulkIdempotencyConflict` → `LockByBatchRefForUpdate` → `LockTenantsAndDues` → authoritative balance/status drift check → `FindBlockingDueIDs` → `ContextWithTx` + `VerifyStepUpOTPSpecific` → `due.ApplyPayment` + `DueRepo.Update` + `PaymentRepo.Create` [with `batch_ref`, allocations, `ledger_outbox_events`] + `events.NewPostgresPublisher` + `OutboxRepo.InsertOutboxEventTx` [`DedupKey="bulk_due_paid:"+p.ID`] + `MarkConfirmed` → `COMMIT` → post-commit `onSettle` fast path). Request fingerprint hashes `{actor_user_id, batch_ref, note, property_id}`, excluding raw OTP and `Idempotency-Key`.
- `internal/payment/bulk_cash_test.go`, `internal/payment/bulk_cash_live_test.go`, and `internal/payment/bulk_cash_recovery_live_test.go`: Unit pre-DB validation & canonical hash tests + `-count=2` repeatable live PG 17.4 (`REQUIRE_DB=1`) tests covering cross-property/missing `404`, atomic commit + outbox + pre-OTP replay + changed fingerprint `409` + different key on confirmed batch `409`, rollback preserving `otp_requests.used = FALSE` + retry with same OTP, Confirm `payload_hash` integrity + cross-snapshot/owner/property OTP rejection, partial due balance drift `ErrBulkStalePreview`, real `finance.LedgerOutboxWorker.ProcessBatch` + `notification.Dispatcher.Run` crash-recovery & idempotent repeat/restart dispatch alongside Replica B same-key replay, and HA concurrent Replica A + Replica B + Cashfree `ClaimInitiatingIntent` race with zero deadlocks.

## Handoff History

- 2026-12-30: Phase 4 Slice T4 completed (`BulkCashService` + unit & `-count=2` live PG 17.4 `REQUIRE_DB=1` tests); paused at T4 review gate before T5.
- 2026-12-29: Phase 4 Slice T3 accepted (`f636b12`, preserving `6e25436`, `c641600`, `6e85682`).

- 2026-12-29: Phase 4 Slice T3 verification gaps 1–3 closed (single isolated follow-up commit preserving `6e25436`, `c641600`, `6e85682`); paused at T3 review gate before T4.

- 2026-12-29: Phase 4 Slice T3 completed (`6e25436`, `c641600`) and verified on unit suites + disposable local PG 17.4 (`REQUIRE_DB=1`); paused at T3 review gate before T4.
- 2026-12-29: Phase 4 Slice T2 completed (`4c7e08c`, `3e54ca9`, `933db47`) and accepted by user.
- 2026-12-29: Phase 4 Slice T1 completed (`2395661`, `72ea269`) and accepted by user.
- 2026-12-29: Design baseline `d1115ef` approved; ADR-038 promoted to `Accepted` (`65a54dd`); Phase 4 Slice T1 only authorized (T2–T6 paused pending T1 exit gates).

- 2026-12-29: Phase 3 Planning complete (`engineering-manager/bulk-mark-paid.md`, `senior-engineer/bulk-mark-paid.md`); paused at user approval gate prior to Sixth Sense Phase 4 execution.
- 2026-12-29: Phase 2 Design complete — canonical ADR-038 (`docs/adr/038-bulk-mark-paid-atomic-batch.md`), Architect, Staff Engineer, DBA, and Security records written; handing off to Phase 3 Planning.
- 2026-12-29: Phase 1 Strategy complete (`cto/bulk-mark-paid.md`, `product-manager/bulk-mark-paid.md`); handing off to Phase 2 Design.

- 2026-12-29: Phase 0 brainstorming completed and spec written (`.10x/specs/2026-12-29-bulk-mark-paid-design.md`); handing off to Phase 1 Strategy.
- 2026-12-29: Discovery baseline verified against live `div_dev` (`07cd5d6`) and accepted by user (Commit 4 `68cda4c`); ready for Phase 0 / task routing.
- 2026-12-29: C1–C5 reconciliation committed locally on `div_dev` as Commit 3 (`07cd5d6`).
- 2026-12-29: Initial repository discovery completed and committed locally on `div_dev` as Commit 1 (`f1f0071`) and Commit 2 (`eda45e7`).
