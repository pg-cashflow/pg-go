# 10x-Team Handoff — pg-go

## Current Handoff

**From:** Phase 4 Slice T3 Executor (SDE + DBA)
**To:** User Review Gate → Phase 4 Slice T4 (Pending Explicit Authorization)
**Feature:** `bulk-mark-paid`
**Canonical ADR:** `docs/adr/038-bulk-mark-paid-atomic-batch.md` (**Accepted**, `65a54dd`)
**Status:** **T3 COMPLETE — PAUSED BEFORE T4.** All T3 exit gates passed (package builds green; unit tests PASS; `REQUIRE_DB=1` disposable local PG 17.4 live integration suite PASS). **T4–T6 remain unauthorized** until user reviews T3. Production remains **HOLD**.

### T3 Deliverables & Evidence (`6e25436`, `c641600`, `6e85682` + T3 verification-gap closure)
- `internal/domain/payment.go` + `internal/postgres/payment_repo.go` (`Payment.BatchRef *string`, `BulkMarkPaidSnapshotItem`, `BulkMarkPaidBatch`, persisted/scanned `batch_ref` in `PaymentRepo.Create` preserving payment allocations and `ledger_outbox_events`)
- `internal/postgres/bulk_mark_paid_repo.go` + `internal/postgres/bulk_mark_paid_repo_test.go` (`BulkMarkPaidRepo`, C1 deterministic tenant/due/quarantine/intent lock ordering, fail-closed `FindBlockingDueIDs` via `IsBlockingManualSettlement()`, strict `chk_bulk_mark_paid_preview_not_expired` -> `ErrBulkPreviewExpired` translation 5/5 PASS, and `ExpireAndCleanup` via `WithinMaintTx` as `pgapp_maint`)
- `internal/postgres/intent_repo.go` (C8 fix at BOTH `payment_intent_quarantine` call sites — initial inspection and post-supersession verification — locking ALL matching unresolved rows in `ORDER BY created_at ASC, id ASC FOR UPDATE` with no `LIMIT 1`)
- `internal/app/bootstrap.go` + `internal/app/bulk_mark_paid_daily_cleanup_live_test.go` (Gap 2: extracted single-path `runDailyCleanup(ctx, bg)` invoked by `runDaily`; live PG 17.4 `REQUIRE_DB=1` `-count=2` repeatable PASS with unique `runID` + safeguarded transactional `t.Cleanup`, proving fenced `daily_cleanup` lease contention across 2 replicas, pre-lease and post-lease/pre-cleanup cancellation with 0 mutations, next-holder recovery via `pgapp_maint`, full 6-case retention matrix verified against DB rows, and isolated SQLSTATE `23503` `fk_payments_bulk_batch` `ON DELETE RESTRICT` proof on an eligible >90d expired batch)
- `internal/postgres/bulk_mark_paid_repo_live_test.go` + `internal/postgres/intent_repo.go` (Gap 1: live PG 17.4 `REQUIRE_DB=1` `-count=2` PASS proving BOTH C8 quarantine paths — initial inspection `intent_repo.go:328` locks all tied-timestamp rows verified deterministically via `pg_stat_activity` + `pg_blocking_pids(pid)` on 2nd row + `SKIP LOCKED` probe + initial `LIMIT 1` negative check FAIL; post-supersession `intent_repo.go:500` starts with 0 quarantine rows, supersedes 2 `created` intents, invokes private nil-by-default `afterPostSupersessionQuarantineLock` hook while tx is open, independently queries both trigger-created quarantine row IDs, and asserts both `xmin = pg_current_xact_id()::xid` and `xmax = pg_current_xact_id()::xid` are true on **2/2** rows in deterministic `(created_at ASC, id ASC)` order + post-supersession `LIMIT 1` negative check FAIL; plus production crisis concurrency with 0 deadlocks; T1/T2 live PG regressions PASS)
- `internal/postgres/bulk_mark_paid_explain_live_test.go` (Gap 3: live PG 17.4 `EXPLAIN (ANALYZE, BUFFERS)` `-count=2` repeatable PASS with unique `runID` + safeguarded transactional `t.Cleanup` verifying 0 residual rows and `trg_bulk_mark_paid_batches_lifecycle` `tgenabled='O'` before/after commit, on 50 properties, 10,000 `bulk_mark_paid_batches`, 5,000 `payment_intents`, 1,000 `payment_intent_quarantine` after `ANALYZE`, existing indexes only, no new migrations/indexes):
  1. Stale-preview expiration (`UPDATE`, `role=pgapp_maint`, `app.current_property_id=""`): `Bitmap Heap Scan` via `idx_bulk_mark_paid_batches_prop_status_exp`, `Index Cond: ((status = 'previewed'::text) AND (expires_at < (statement_timestamp() - '01:00:00'::interval)))`, est=256 idx / 1 heap, act=3200 idx / 500 heap (`76` blocks), `shared hit=10308 dirtied=13 written=13` (scan `106`, idx `30`; temp I/O=0), `13.499 ms`. **Qualification:** leading `property_id` has no predicate, so PostgreSQL 17 filters later-column index entries without narrowing the scanned B-tree range (not a selective range scan; scales linearly with index size).
  2. Global 90d expired deletion (`DELETE`, `role=pgapp_maint`, `app.current_property_id=""`): `Bitmap Heap Scan` via `idx_bulk_mark_paid_batches_prop_status_exp`, `Index Cond: ((status = 'expired'::text) AND (expires_at <= (statement_timestamp() - '90 days'::interval)))`, est=434 idx / 1 heap, act=1500 idx / 1500 heap (`38` blocks), `shared hit=4568` (scan `68`, idx `30`; temp I/O=0), `14.147 ms` (`fk_payments`: `8.314 ms`, `trg_lifecycle`: `2.694 ms`). **Same qualification:** non-leading B-tree scan across all index pages without `property_id` predicate; monitor/index explicitly if batch volume scales toward millions of rows.
  3. Blocking payment-intent lookup (5 dues, `role=pgapp_app`, `app.current_property_id` set): `Bitmap Heap Scan` via `idx_payment_intents_property_created` (`property_id` RLS predicate), est=100 idx / 1 heap, act=100 idx / 1 heap (`99` filtered, `100` blocks), `Sort (quicksort 25kB)` + `LockRows`, `shared hit=103` (idx `2`, scan `102`; temp I/O=0), `0.168 ms`.
  4. Unresolved quarantine lookup (5 dues, `role=pgapp_app`, `app.current_property_id` set): `Bitmap Heap Scan` via `idx_payment_intent_quarantine_next_check` (partial `status <> 'resolved'`), est=50 idx / 1 heap, act=50 idx / 1 heap (`49` filtered, `2` blocks), `Sort (quicksort 25kB)` + `LockRows`, `shared hit=4` (idx `1`, scan `3`; temp I/O=0), `0.116 ms`.

## Handoff History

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
