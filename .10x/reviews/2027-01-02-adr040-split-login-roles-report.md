# ADR-040 Split Login Roles — Release-Gate Evidence Report (Chunk 6)

**Date:** 2027-01-02
**Branch:** `fix/adr040-split-login-roles` (off `origin/div_dev@f3290ac`)
**Canonical ADR:** [ADR-040](../../docs/adr/040-split-login-and-privilege-roles.md)
**Release Status:** **HOLD** (local commits only; no push, PR, merge, deploy, or production DB access)

## Commit Chain

| Chunk | Commit | Scope |
|---|---|---|
| 0 | `467d177` | Canonical `docs/adr/040-split-login-and-privilege-roles.md`, index pointers, `.10x/` Architect checkpoint |
| 1 | `ab7f3f5` | `MigrateOptions` + `MigrateWithOptions` + `cmd/migrate --bootstrap-nologin-privilege-roles` + atomic pre-201 bootstrap + `schema_bootstrap_markers` |
| 2 | `3260cb6` | Authoritative 5-edge role membership matrix & attribute validators (`role_matrix.go`) |
| 3 | `6bdcccc` | Strict `*_login` startup guards (`guard.go`, `identity_guard.go`, `config/db_identity.go`) + `DB_ALLOW_LEGACY_DIRECT_ROLE_URLS` local/test-only gate |
| 4 | `a41a059` | Forward-only credential-free `migrations/202_split_login_identities.sql` |
| 5 | `16c53aa` | Live PG 18.7 verification (`adr040_split_login_live_test.go`) + PG 16+ `CREATEROLE` admin-row exception |
| 6 | *(this commit)* | Dylan Dog review hardening (`HasOwnRoleInherit`, `HasAppRoleUsage`, wrapper ownership in pre-201, `rolcreaterole`/`!rolsuper`/`pgapp\_%` tightening) + this report |

## Verification Evidence

- **Immutable migrations:** `058`, `069`, and `201` are untouched (`git diff --name-only origin/div_dev..HEAD -- migrations/` lists only `migrations/202_split_login_identities.sql`).
- **Live Neon `pg_test` (PostgreSQL 18.7):** `TestADR040_Migration202AndBootstrap_LivePG` **PASS** (`5.585s`), verifying:
  - Fail-closed refusal without `BootstrapNoLoginPrivilegeRoles=true`.
  - Fail-closed refusal without durable `adr040_fresh_install_v1` marker.
  - Idempotent double execution of migration `202` inside a rolled-back transaction.
  - Exact 5-edge membership matrix (`INHERIT FALSE, SET TRUE, ADMIN FALSE`).
  - `NOINHERIT` (`USAGE=false`) and direct/indirect `SET` (`SET=true`) for `pgapp_worker_login`.
  - Fail-closed rejection of drifted `INHERIT` attribute and unexpected `pgapp_worker_login -> pgapp_app` shortcut.
- **Unit suites:** `internal/config` and `internal/postgres` ADR-040/guard/identity suites **PASS**; `TestGate07_MigrationSequenceContinuity` and `TestGate07_LockSafetyStaticLinter` **PASS**; `go vet ./...` exit `0`.
- **Credential hygiene:** Zero passwords in SQL or non-test Go files; zero env-var bypass for `BootstrapNoLoginPrivilegeRoles`.

## Open Pre-Cutover / External Items (Production Remains HOLD)

1. **`cmd/mfa-bootstrap` / `ValidateMaintBootstrapRole` (`internal/postgres/guard.go`):** Still requires direct `session_user = 'pgapp_maint'`. Must be migrated to `pgapp_maint_login` before executing runbook step 7 (`ALTER ROLE pgapp_maint NOLOGIN`) on deployed databases.
2. **Fresh PostgreSQL 17 cluster replay (`001–202`):** Local developer workstation has no PG 17 server and Neon `pg_test` runs PostgreSQL 18.7. Verify fresh PG 17 + PG 18 CI replay via authorized push of `fix/ss-0003-workflow-validation` (`e2fd7cd`) and `fix/adr040-split-login-roles`.
3. **Existing-DB adoption & staging HA verification:** Execute ADR-040 Decision §5 steps 1–7 on isolated staging before requesting any production **HOLD** lift.
4. **Deferred Minors from Dylan Dog review:** Unconditional `SessionUser` check in `identity_guard.go` once unit test fixtures populate `SessionUser`; additional negative tests for `DB_ALLOW_LEGACY_DIRECT_ROLE_URLS` under `CI=true`/`RENDER=true` and `QueryADR040MembershipEdges`; stale doc comments in `guard.go`.
