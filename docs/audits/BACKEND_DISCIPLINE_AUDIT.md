# Backend Engineering Discipline Audit Report (`pg-go`)

- **Date:** 2026-12-28
- **Scope:** Full 11-discipline backend audit of `pg-go` (`internal/`, `cmd/`, `migrations/`, `scripts/`, `.github/workflows/ci.yml`, `go.mod`)
- **Contract Guardrail:** Strict backward compatibility with `CONTRACT.md` Rev 14 and `pg-react`
- **Database Verification Mode:** Static SQL/migration audit + Go unit/race test suites (no local `TEST_DATABASE_URL` or `psql` available; Docker was not provisioned; live PG17 checks marked **PENDING**)
- **Deployment Status:** **HOLD**

---

## Executive Summary

`pg-go` already exhibits strong backend fundamentals across all 11 disciplines: a lean modular monolith on Go 1.26 + PostgreSQL 17 (`pgx/v5`), 15m access JWT + 30d rotating `HttpOnly`/`SameSite=Strict` refresh tokens with `token_version` & replay family revocation, mandatory TOTP MFA for privileged roles, fail-closed RBAC + capability grants + Postgres RLS, constant-time Cashfree webhook HMAC verification with timestamp drift checks, transactional outboxes for refunds/payouts/notifications, bounded rate limiters, and 14 direct dependencies in `go.mod`.

- **P0 (Critical):** `0` confirmed
- **P1 (High, Non-Breaking):** `10` confirmed — scheduled for immediate TDD remediation in Phase 4
- **P2 (Medium):** `10` documented for backlog prioritization
- **P3 (Low / Hygiene):** `8` documented for backlog prioritization

---

## Prioritized Findings Matrix

### P0 — Critical

*None confirmed.* No unauthenticated admin routes, JWT algorithm/signature bypasses, wildcard CORS with credentials, unverified webhook handlers, or SQL/shell injection vulnerabilities were found.

---

### P1 — High (Scheduled for Phase 4 TDD Remediation)

| ID | Discipline | Summary | Location(s) | Confidence | Risk / Compat | Status |
|---|---|---|---|---|---|---|
| **P1-01** | Auth & Authorization / Security | `OwnerCreateManager` trusts `body.PropertyID` via legacy `OwnerPhone`/`OwnerEmail` match instead of canonical `property_owners` check and fails to update `requestscope` property ID for RLS | `internal/api/handlers_owner_managers.go:124-167` | High | Low / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_a_test.go`) |
| **P1-02** | Error Handling / Security | Raw DB/internal `err.Error()` leaked in HTTP responses and 5xx errors mapped to `400` (`OwnerDisburseDepartureCash`, `gamificationClientErr`, `TenantPayments`, `TenantPaymentReceipt`, `OwnerApplyUnappliedReceiptCredit`) | `internal/api/handlers_payouts.go:355-368`, `internal/api/apierr.go:167-173`, `internal/api/handlers_gamification.go`, `internal/api/handlers_tenant.go:400-404,483-487`, `internal/api/handlers_owner_unapplied.go:179-186` | High | Low / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_a_test.go`) |
| **P1-03** | Query Discipline | Missing `rows.Err()` checks after `rows.Next()` on financial/payout, settlement, attendance, gamification, and search queries (silent truncation on mid-stream `statement_timeout` or disconnect) | `internal/postgres/payout_repo.go:785-795,2201-2256`, `settlement_repo.go:324-332`, `settlement_balancer_repo.go:194-215`, `attendance_repo.go:133,337,382,574`, `gamification_repo.go:846-854`, `search_repo.go` | High | Low / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_b_test.go`) |
| **P1-04** | Performance & Scaling | `NewClusterFromEnv` parses `StatementTimeout`, `IdleInTransactionTimeout`, and `LockTimeout` into `opt` but omits them when constructing `ClusterConfig` | `internal/postgres/cluster.go:372-384` | High | Low / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_b_test.go`) |
| **P1-05** | Idempotency & Side Effects | Non-atomic check-then-act (`HasProcessedEvent` -> `RecordProcessedEvent`) on Settlement and Payout webhooks instead of atomic `WebhookIdempotency.Claim`, plus unrecorded dedup for `LOW_BALANCE_ALERT` | `internal/api/handlers_settlement.go:203-273`, `internal/api/handlers_payouts_webhook.go:255-269,379-409` | High | Medium / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_c_test.go`) |
| **P1-06** | Idempotency & Side Effects / Error Handling | `referral.EventConsumer.ProcessEventAsync` and `waitlist.EventConsumer.ProcessEventAsync` spawn inner goroutines with no `recover()` (bypassing `DispatchPublisher`'s `recover()` and crashing the server on panic) and unbounded `context.Background()` (no timeout) | `internal/referral/consumer.go:35-39`, `internal/waitlist/consumer.go:50-54` | High | Low / Non-breaking | **Remediated (TDD)** (`referral/consumer_discipline_test.go`, `waitlist/consumer_discipline_test.go`) |
| **P1-07** | Think Before Coding (Observability) | `GET /healthz` and `GET /api/healthz` only check in-memory `AuthAuditReadiness`, never pinging PostgreSQL (`Pool.Ping` with bounded timeout) when a pool is configured | `internal/api/router_public.go:33-50` | High | Low / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_d_test.go`) |
| **P1-08** | Debugging Discipline (Observability) | `RequestIDFromContext` is set at ingress (`middleware_request_id.go`) but unused in `respondErr`, Gin `redactingLogFormatter`, and `recordAuthAudit` (drops server-generated request IDs) | `internal/api/apierr.go:163-164`, `internal/api/router_middleware.go:19-28`, `internal/api/handlers_public.go:412` | High | Low / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_d_test.go`) |
| **P1-09** | Testing With Discernment | Unconditional `t.Skip` in `TestPlatformReconcilePayoutItem_Validations` breaks Gate 01 (`audit_skips.go`); live DB tests use mismatched env names (`TEST_WORKER_DATABASE_URL` vs `TEST_DATABASE_WORKER_URL`, `TEST_MAINT_DATABASE_URL` vs `TEST_DATABASE_MAINT_URL`) and bypass `testutil.RequireDB` / `ValidateTestURL` | `internal/api/handlers_platform_payouts_test.go:420-421`, `internal/postgres/c3_test02_retention_live_test.go:31`, `mfa_concurrency_live_test.go:175`, `internal/api/ha_crisis_live_test.go:34`, `mfa_bootstrap_privs_live_test.go:41`, `platform_ops_isolation_live_test.go:165` | High | Low / Non-breaking | **Remediated** (`handlers_platform_payouts_test.go` + 5 live tests) |
| **P1-10** | Migration Safety | `Migrate()` unconditionally wraps every migration in a transaction, preventing `CREATE INDEX CONCURRENTLY` on future hot-table migrations | `internal/postgres/db.go:257-305` | High | Low / Non-breaking | **Remediated (TDD)** (`backend_discipline_batch_b_test.go`) |

---

### P2 — Medium (Documented — Not Auto-Modified)

| ID | Discipline | Summary | Location(s) | Compat |
|---|---|---|---|---|
| **P2-01** | Security Discipline | Direct JSON binding onto domain structs (`domain.Budget`, `domain.MealPrepActual`, `domain.PropertyGamificationSettings`) & `PatchBudget` ignoring `:id` | `internal/api/handlers_finance.go:423-436,1104-1114`, `internal/api/handlers_gamification.go:922-938` | Non-breaking |
| **P2-02** | Auth & Authorization | `session_mfa_elevations` not explicitly revoked in `RevokeSessionWithDetails`, `RevokeOtherSessions`, `RevokeUserSessions` (mitigated today by `IsFamilyActive` fail-closed check) | `internal/auth/service.go:1343-1415,1482-1518` | Non-breaking |
| **P2-03** | Query Discipline | N+1 DB queries in `TenantInspections` (up to 41 queries/req), `OwnerListManagers`, and `OwnerAuditManagers` (ignores pre-fetched `capsByUser`) | `internal/api/handlers_gamification.go:114-133`, `internal/api/handlers_owner_managers.go:340-355,1024-1037` | Non-breaking |
| **P2-04** | Query Discipline | Unbounded list queries (missing `LIMIT`) on growing tables (`payment_repo`, `due_repo`, `property_repo`, `gamification_repo`, `join_repo`, `kyc_repo`) | `internal/postgres/payment_repo.go:313,756,783,2298`, `due_repo.go:168`, `property_repo.go:540`, `gamification_repo.go:694,1016,1050`, `join_repo.go:98`, `kyc_repo.go:1021,2388` | Non-breaking (with high cap) |
| **P2-05** | Query Discipline | Deep `OFFSET` pagination + `SELECT COUNT(*)` on `bank_transactions`, `gateway_settlements`, `payment_commands`, `gateway_refunds`, `payout_items`/`payout_batches`, `daily_settlement_balances` | `bank_transaction_repo.go:168,193`, `settlement_repo.go:284,312`, `platform_refund_repo.go:247,257`, `payment_repo.go:1217`, `payout_repo.go:2835` | Breaking if removing `offset`/`total` |
| **P2-06** | Query Discipline | Unindexed leading-wildcard `ILIKE '%...%'` columns in Search V2 (`payment_reports.note`, `gateway_settlements.order_id`, `payout_payees.account_number_last4`, `search_documents.title/body`) | `internal/postgres/search_repo.go:656,1064,1188,1258` | Non-breaking (new `CONCURRENTLY` GIN trgm indexes) |
| **P2-07** | Performance & Scaling | Up to 4 separate `pgxpool` instances per replica (default 85 max conns/instance); missing `singleflight` on `verifyAndClassifyOrder` Cashfree checkout verify | `internal/app/bootstrap.go:107,117,505,536`, `internal/api/handlers_pay_checkout.go:30-65,280` | Non-breaking |
| **P2-08** | Error Handling / Timeouts | Missing HTTP/dial timeouts on `webpush.SendNotificationWithContext` (uses `http.DefaultClient`) and `SMTPMailer.Send` (ignores `ctx`); swallowed DB error in `ListAdvances` returning `0`; missing retry jitter in `whatsapp_poller`, `ledger_worker`, `notification/dispatcher` | `internal/push/service.go:126-131`, `internal/mailer/smtp.go:20-34`, `internal/api/handlers_finance.go:361`, `whatsapp_poller.go:175`, `ledger_worker.go:195`, `dispatcher.go:300` | Non-breaking |
| **P2-09** | Testing With Discernment | 12 no-op `cmd/*/main_test.go` tests with zero assertions; 32 `time.Sleep` calls across 21 test files; `timeutil.Clock` adopted in only 2 production files | `cmd/*/main_test.go`, `internal/api/handlers_kyc_test.go:1693`, `internal/jobs/crash_recovery_test.go:106,111`, `internal/timeutil/clock.go` | Non-breaking |
| **P2-10** | Debugging Discipline / Boring by Default | No structured JSON `slog` default handler; no opt-in loopback `pprof` listener; duplicate `# HELP` line & unserialized `authAuditEventsByTypeOutc` in `/metrics`; pre-1.0 unmaintained `github.com/skip2/go-qrcode` | `cmd/server/main.go`, `internal/api/handlers_metrics.go:25,245-248`, `go.mod:13` | Non-breaking |

---

### P3 — Low / Hygiene (Documented — Not Auto-Modified)

| ID | Discipline | Summary | Location(s) |
|---|---|---|---|
| **P3-01** | Security Discipline | `Strict-Transport-Security` lacks `; includeSubDomains`; CSP uses `style-src 'self' 'unsafe-inline'` | `internal/api/router_middleware.go:78-92` |
| **P3-02** | Security Discipline | `redactLogPath` does not redact `/api/join/invite/:code`; `CALENDAR_FEED_SECRET` not configurable via env (derives from `JWT_SECRET`) | `internal/api/router_middleware.go:30-47`, `internal/api/handlers_owner_dashboard.go:856-867` |
| **P3-03** | Auth & Authorization | `ManagerSubmitVendorInspection` checks `claims.PropertyID` instead of `resolveVerifiedPropertyScope(c)` | `internal/api/handlers_gamification.go:840-865` |
| **P3-04** | Migration Safety | Duplicate numeric prefix `170_` (`170_auth_audit_spool_receipts.sql`, `170_mfa_bootstrap_canonical_identity.sql`); 0 down migrations (forward-only) | `migrations/` |
| **P3-05** | Migration Safety | Unindexed child-side FKs in migrations `169`, `176`, `180` | `migrations/169_*.sql`, `176_*.sql`, `180_*.sql` |
| **P3-06** | Error Handling | Multi-error wrapping drops underlying cause with `%v` instead of Go 1.20+ multi-`%w` | `internal/cashfree/payout_transfer.go`, `internal/finance/payout_dispatcher.go`, `platform_refund_recovery.go`, `internal/push/service.go:22` |
| **P3-07** | Idempotency & Side Effects | `MarkCashPaid` lacks `Idempotency-Key` (protected by `FOR UPDATE` + `ErrDueNotOpen`); finance endpoints return `409` even on identical-payload idempotency replay | `internal/api/handlers_owner_dues.go:142-177`, `internal/postgres/finance_repo.go` |
| **P3-08** | Testing / Debugging / Boring | `scripts/check-coverage.go` tracks 21/41 internal packages; `.sixth-sense/learnings.jsonl` empty; hand-rolled HKDF-SHA256 in `internal/crypto/envelope.go` replaceable by stdlib `crypto/hkdf` | `scripts/check-coverage.go`, `.sixth-sense/learnings.jsonl`, `internal/crypto/envelope.go:34-54` |

---

## Independent Code Review Sign-Off (Exact Final Amended Diff over `HEAD d736150a6b8c9cb5a47ae1508c14cd38e577bc05`)

| Reviewer | Pass | Critical | Important | Minor | Verdict |
|---|---|---|---|---|---|
| **Dylan Dog Hunter** | Final Sign-Off | `0` | `0` | `1` (cosmetic comment parity on `deactivateManager`) | **Ready to close: Yes** |
| **Independent Second-Opinion** (`Model: "pro"` runtime mapping per `.sixth-sense/model-preferences.md`) | Final Sign-Off | `0` | `0` | `4` (non-blocking follow-ups: direct unit assertions on the 3 final amendments, minor `pool.Config()` local var, re-serialized `ignored_unconfirmed` retry edge case, removed dead skipped test) | **Ready to close: Yes** |

*All 3 Critical and 6 Important findings surfaced during the initial two-pass review cycle (explicit `primaryURL` precedence in `NewClusterFromEnv`, unwritten/panic + canceled-ctx `claimWebhookIdempotency`, `HasProcessedEvent`-first ordering + `Status`/`StatusCode`/`Acknowledged` payout claim keys + `LOW_BALANCE_ALERT` SHA-256 dedup, tx-local `set_config('app.current_property_id', ...)` across all 6 raw `pool.Begin` manager txns, PgBouncer/`QueryExecModeSimpleProtocol` + single-statement guard in `applyNoTransactionMigration`, `singleflight` + 2s TTL `/healthz` DB ping, expanded `isInternalInfraError`, and `searchDocumentsLexical` `rows.Err()` + `SearchLexical` AST guard) were remediated and re-verified before final sign-off.*

---

## Pre-Existing Baseline Proof (`TestSamePropertyTenantIsolation`)

- **Clean Baseline SHA:** `d736150a6b8c9cb5a47ae1508c14cd38e577bc05` (isolated detached `git worktree`, removed immediately after execution)
- **Command:** `go test -p 1 -v -count=1 ./internal/api -run TestSamePropertyTenantIsolation`
- **Baseline Result (Exit Code `1`):** `TestSamePropertyTenantIsolation/GET_/api/tenant/payments_isolates_payments` failed with `tenant_isolation_test.go:374: expected 200, got 503 body={"error":"refund status unavailable"}` (all other 6 subtests passed).
- **Current Working Tree Result (Exit Code `1`):** Identical failure on the same line and payload.
- **Disposition:** Proven pre-existing; `internal/api/tenant_isolation_test.go` preserved untouched.

---

## Final Verification & Pending Gates

| Gate | Command / Scope | Status | Notes |
|---|---|---|---|
| Static analysis | `go vet ./...` | **PASS** | Fresh run after final production edit |
| `internal/postgres` unit/AST suite | `go test -p 1 -count=1 ./internal/postgres` | **PASS** (`2.280s`) | Fresh run after final production edit |
| `internal/referral` & `internal/waitlist` | `go test -p 1 -count=1 ./internal/referral ./internal/waitlist` | **PASS** (`0.181s`, `0.302s`) | Fresh run after final production edit |
| `internal/api` Batch A–E & review regressions | `go test -p 1 -count=1 ./internal/api -run "..."` | **PASS** (`0.194s`) | Fresh run after final production edit |
| `internal/api` full suite | `go test -p 1 -count=1 ./internal/api` | **KNOWN BASELINE FAIL** | Single failure is proven pre-existing `TestSamePropertyTenantIsolation` |
| Race detector (`-race`) | `go test -race ./...` | **PENDING (Linux CI)** | Local Windows Go 1.26.12 / MSYS2 `cgo.exe` fails with `runtime/cgo: cgo.exe: exit status 2` (not passed or failed; no push/CI trigger per guardrail) |
| Live PG17 integration (`REQUIRE_DB=1`) | `REQUIRE_DB=1 go test -race ./...` | **PENDING** | `TEST_DATABASE_URL` unset; Docker not provisioned per guardrail |
| Live `EXPLAIN ANALYZE` & RLS/ledger SQL | `scripts/sql/verify_gate1_1_explain.sql`, `ledger_controls_test.sql`, `rls_coverage_test.sql` | **PENDING** | Requires `psql` + live PG17 test DB |
| Deployment | Production release | **HOLD** | Not authorized; all changes remain uncommitted in working tree |
