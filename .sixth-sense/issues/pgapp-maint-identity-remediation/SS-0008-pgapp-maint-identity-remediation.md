---
id: SS-0008
type: security
wave: 0
wave_slot: null
category: authentication
status: ready
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2027-01-01T08:00:00Z"
updated_at: "2027-01-01T08:00:00Z"
---

# Remediate pgapp_maint identity, MFA, financial-blocker, and audit privileges

## Problem and impact

The production identity link and merge paths execute under `pgapp_maint` (`maintPool`), which fails 10 of the 52 database objects in the call path on PostgreSQL 18.7 (`180007`):
- Two direct privilege denials (`SQLSTATE 42501`): `mfa_bootstrap_state` (`SELECT`, revoked by Migration 172 / `SS-0006`; `RLS = false` in PG 18.7 baseline) and `user_identity_audit_events` (`INSERT`, revoked by Migration 144).
- Eight silent RLS zero-row filters: `users` (`users_maint_scoped` excludes shell rows with `property_id IS NULL` and denies direct `UPDATE`), three strictly fail-closed financial tables (`expenses`, `payout_payees`, `bank_transactions`), and four MFA tables (`user_mfa_totp`, `user_mfa_recovery_codes`, `session_mfa_elevations`, `user_mfa_bootstrap_tokens`).

Additionally, `TestMergeUserIdentityAtomic_BlockedByBulkMarkPaidBatch_UnderMaintRole` executes `MergeUserIdentityAtomic` on the default test pool instead of an actual `pgapp_maint` pool, so it does not prove the production maintenance-role contract. Silent RLS zero-row results on `EXISTS(...)` checks can mask blockers; direct privilege denials abort valid merges and links.

## Evidence

- Production call path: `internal/app/bootstrap.go:149,196,224,263,794` → `internal/postgres/auth_identity_repo.go:25-33,116-132` → `internal/postgres/event_repo.go:258-396` (`LinkUserIdentityAtomic`), `412-568` (`MergeUserIdentityAtomic`), `574-706` (`lockAndVerifyShellSourceUserTx`).
- Local disposable PostgreSQL `18.7` (`180007`) baseline: all 199 migrations applied; 10 previously failing objects and 42 remaining objects revalidated; `pgapp_maint` → `pgapp_app` has `inherit=f, set=t, admin=f`; `mfa_bootstrap_state` confirmed `RLS = false`, `FORCE = false`, zero direct grants to `pgapp_maint`.
- Migration runner directive support verified: `internal/postgres/db.go:254-255,424-482` (`isNoTransaction`, `applyNoTransaction`), `internal/postgres/backend_discipline_batch_b_test.go:45-84`, `internal/postgres/bulk_mark_paid_online_ddl_live_test.go:977`.
- 5,000-row `EXPLAIN (ANALYZE, BUFFERS)` baseline on PG 18.7 showed `Seq Scan` on `expenses` (`0.551 ms`, `shared hit=103`), `payout_payees` (`0.466 ms`, `shared hit=142`), and `bank_transactions` (`0.623 ms`, `shared hit=244`); representative-scale evidence is still required before approving concurrent index migrations `201_*`–`204_*`.
- Neon control-plane metadata: `pg-cashflow` (`noisy-bar-52065805`, archived branch `br-bold-mud-azpdqepd` left unwoken) reports `pg_version: 18`; `pg-cashflow-staging` and `pg-cashflow-test` report `pg_version: 18` (`18.7` / `180007`). Production live SQL `server_version_num` remains `UNVERIFIED`.
- Design artifacts (outside repo): `pgapp_maint_remediation_design.md` (SHA-256 `34C16CA935D53AB4A1CB9A85015F39EBA7C11C45529FC1F7CEF17DC8612FFBF4`) and `environment_separation_design.md` (SHA-256 `FEFDE7ED241901F750FBF8F47E715C46CCFC562902144B45C9ED57719986A723`).
- Audit helper scripts (persisted outside repo in brain `scratch/`, WSL2 `/tmp/pg18_verify*` removed): `cols.sql`, `explain_pg18.sql`, `pg18_verify.sh`.
Triage candidate: pending (HITL-directed issue registration; no inbox candidate file created)

## Acceptance criteria

- [ ] AC-01: Proposed Migration `200_*` creates exactly three `NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT` owner roles (`identity_shell_manager`, `identity_merge_reader`, `identity_audit_writer`), zero new `BYPASSRLS` roles (excluding `pgapp_auth_writer`), zero runtime-role membership in owner roles, fixed `search_path = pg_catalog, public`, schema-qualified SQL, `REVOKE ALL ... FROM PUBLIC`, and `pgapp_maint`-only `EXECUTE` on caller-facing helpers.
- [ ] AC-02: `pgapp_maint` retains zero direct grants on `public.mfa_bootstrap_state` (`SS-0006`) and zero direct `INSERT`/`UPDATE`/`DELETE`/`TRUNCATE` on `public.user_identity_audit_events`.
- [ ] AC-03: `identity_lock_merge_users(target_id, source_id)` and `identity_retire_shell_user(source_id, target_id, expected_firebase_uid)` preserve all 48 shell predicates across 47 tables, lock deterministically (`ORDER BY id ASC FOR UPDATE`), omit unnecessary `phone`/`email` returns, re-verify predicates on every call, and use separate `users` `USING` (pre-update shell) vs `WITH CHECK` (post-update retired) RLS rules.
- [ ] AC-04: Blocker helper validates source/target/shell eligibility independently on every call (anti-oracle). For `mfa_bootstrap_state` (`RLS = false` in PG 18.7 baseline), enforce access via exact helper-scoped `SELECT` owned by `identity_merge_reader` and zero direct `pgapp_maint` grants — do not claim an RLS policy exists or is required on `mfa_bootstrap_state`. For the 4 MFA tables (`user_mfa_totp`, `user_mfa_recovery_codes`, `session_mfa_elevations`, `user_mfa_bootstrap_tokens`) and 3 financial blocker tables (`expenses`, `payout_payees`, `bank_transactions`), enforce exact row-scoped `SELECT`-only RLS policies (zero `USING (true)`).
- [ ] AC-05: Explicit `identity_append_link_audit(...)` and `identity_append_merge_audit(...)` functions enforce fixed event types (`identity_linked`, `identity_merged`), verify in-transaction state via `identity_shell_manager`-owned helpers, run inside the caller's transaction, preserve `auth_audit_events` / `auth_audit_spool_receipts` separation (ADR-039), and enforce operation-level deduplication (`205_*` partial unique index or equivalent constraint) across retries only after the deduplication contract is verified.
- [ ] AC-06: Proposed concurrent index migrations (`201_*`–`204_*`, using `-- migrate:no-transaction`) are strictly conditional on representative-scale `EXPLAIN (ANALYZE, BUFFERS)` query plans, actor selectivity, and write-amplification/storage evidence; the 5,000-row baseline scans alone do not justify four production indexes. Only proven-useful indexes are implemented; unjustified indexes are deferred.
- [ ] AC-07: Go integration executes both `LinkUserIdentityAtomic` and `MergeUserIdentityAtomic` through the real `pgapp_maint` pool (no owner/test pool fallback) with positive, negative, cross-user RLS, audit-rollback, retry-idempotency, and opposite-direction concurrency (`A→B` / `B→A`) tests passing with `-race` on disposable local PostgreSQL 18.7.
- [ ] AC-08: Expand-then-cutover rollout, separate contract migration, and explicit rollback SQL are documented and verified; no Go feature-flag fallback to direct table access.
- [ ] AC-09: CI and `docker-compose.test.yml` PostgreSQL 18 alignment (making PG 18 the required target and retaining PG 17 only if explicitly supported for compatibility) is tracked and implemented as a separate reviewed change, not mixed into Migration `200_*`.
- [ ] AC-10: Independent two-pass database-security review completes with zero unresolved high/critical findings before staging promotion. Production live SQL `server_version_num` verification is a **production-release gate** (not a prerequisite for local implementation); keep archived Neon branch `br-bold-mud-azpdqepd` unwoken until an active production endpoint is provisioned under Workstream B (future `SS-0009`).

## Test plan

- `AC-01`..`AC-02` → `pg_roles` / `pg_auth_members` / `pg_proc` / `TestLiveC2DB01_MFABootstrapStateRuntimePrivileges` → `TEST_DATABASE_URL=<local-pg18> REQUIRE_DB=1 go test -race ./internal/postgres -run 'TestLiveC2DB01_MFABootstrapStateRuntimePrivileges' -count=1 -v`
- `AC-03`..`AC-05`, `AC-07` → real `pgapp_maint`-pool positive/negative/RLS/audit/idempotency/concurrency tests → `TEST_DATABASE_URL=<local-pg18> REQUIRE_DB=1 go test -race ./internal/postgres -run 'TestMergeUserIdentityAtomic|TestLinkUserIdentityAtomic' -count=1 -v`
- `AC-06` → representative-cardinality `EXPLAIN (ANALYZE, BUFFERS)` on disposable local PG 18.7 (matching + non-matching actors, `expenses` two-column `OR`, storage/write-amplification notes)
- `AC-08`..`AC-09` → fresh migrate + upgrade + rollback rehearsal on disposable local PG 18.7 and `TestGate07_*` static checks; separate CI PG 18 alignment review

## Constraints

- Scope included: Workstream A (`pgapp_maint` privilege/RLS/audit remediation, real-pool tests, conditional `201_*`–`205_*` proposals, separate CI PG 18 alignment).
- Scope excluded: Wave 1 cleanup (`fix/wave1-shell-block-cleanup`), Workstream B environment separation (Render/Neon/GitHub/credentials — separate future `SS-0009`), ADR-039 auth-audit-spool implementation, production deployment.
- Database requirement: isolated `TEST_DATABASE_URL` pointing to disposable local PostgreSQL 18 (`pg_test` or `pg_cashflow_test`) with `REQUIRE_DB=1` and `ALLOW_REMOTE_TEST_DB` unset; never Neon, staging, or production.
- External side effects: none without separate explicit authorization. Production remains on **HOLD**.

## Decision history

- 2027-01-01: Scoped as Workstream A separate from Wave 1 and Workstream B (`SS-0009` candidate). Local PG 18.7 (`180007`) baseline evidence collected; `SS-0008` registered in isolated worktree (`feat/ss-0008-pgapp-maint-identity-remediation`) with AC-04, AC-06, AC-09, and AC-10 tightened. File left untracked pending commit authorization; migrations `200_*`–`205_*`, Go edits, and CI changes remain separately gated.
