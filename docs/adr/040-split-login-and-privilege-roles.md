# ADR-040: Separate Login Identities from Non-Login Privilege Roles

- **Status:** Accepted
- **Date:** 2027-01-02
- **Related ADRs:** [ADR-020](020-rls-privilege-hardening-dual-pools-and-atomic-billing.md), [ADR-030](030-job-db-role-and-startup-guard.md)
- **Related Issues:** `SS-0007` (ledger & outbox privilege ratchet)

## Context

A verified contradiction exists between historical and current PostgreSQL role migrations:

| Source | Contract |
|---|---|
| `migrations/058_rls_hardening_and_index_cleanup.sql:11-17` | Sets `pgapp_app` and `pgapp_maint` to `LOGIN` |
| `migrations/069_restrict_maint_rls_and_split_roles.sql:19-27` | Sets `pgapp_worker` to `LOGIN` |
| `migrations/144` / `internal/postgres/dbtx.go` | Requires `pgapp_worker` and `pgapp_maint` to switch into `pgapp_app` via `WITH INHERIT FALSE, SET TRUE` |
| `migrations/147_platform_ops_login_role.sql` | Establishes the precedent of a separate `LOGIN NOINHERIT` wrapper (`pgapp_platform_ops_login`) with `SET TRUE` into a `NOLOGIN` privilege role (`pgapp_platform_ops`) |
| `migrations/201_harden_journal_and_outbox_rls_privileges.sql:264-270` | Asserts `pgapp_app`, `pgapp_worker`, and `pgapp_maint` are all `NOSUPERUSER NOBYPASSRLS NOLOGIN` |
| `.env.example` & `internal/postgres/guard.go` | Expects direct login as `pgapp_app`, `pgapp_worker`, and `pgapp_maint` |

On a fresh PostgreSQL 17 or 18 cluster where the migrator holds `SUPERUSER` or `CREATEROLE`, migrations `058` and `069` succeed in setting `rolcanlogin = true`, and migration `201` then aborts. On an existing cluster where roles were already altered to `NOLOGIN` out-of-band (such as Neon `pg_test`, verified at PostgreSQL 18.7), `201` passes only because external provisioning masked the contradiction.

Historical migrations `058`, `069`, and `201` are immutable (enforced by `schema_migrations` SHA-256 checksums) and must not be edited. Weakening migration `201` to permit `LOGIN` privilege roles would weaken the security boundary.

## Decision

Adopt the `migrations/147` pattern for all three operational database pools: **separate authentication identities (`LOGIN`) from authorization roles (`NOLOGIN`)**.

### 1. Target Role Model & Membership Matrix

**Privilege roles (`NOLOGIN`, `NOINHERIT`, `NOSUPERUSER`, `NOBYPASSRLS`):**
- `pgapp_app` — property-scoped application privileges
- `pgapp_worker` — background processing privileges
- `pgapp_maint` — restricted maintenance privileges

**Login identities (`LOGIN` after out-of-band activation, `NOINHERIT`, `NOSUPERUSER`, `NOCREATEDB`, `NOCREATEROLE`, `NOREPLICATION`, `NOBYPASSRLS`, no table ownership, no passwords in SQL):**
- `pgapp_app_login`
- `pgapp_worker_login`
- `pgapp_maint_login`

**Exact membership matrix (`GRANT target TO member WITH INHERIT FALSE, SET TRUE` — `admin_option = false` on every edge):**

| Member | Target | `INHERIT` | `SET` | `ADMIN` | Purpose |
|---|---|---|---|---|---|
| `pgapp_app_login` | `pgapp_app` | `FALSE` | `TRUE` | `FALSE` | Direct app role switching |
| `pgapp_worker_login` | `pgapp_worker` | `FALSE` | `TRUE` | `FALSE` | Direct worker role switching |
| `pgapp_maint_login` | `pgapp_maint` | `FALSE` | `TRUE` | `FALSE` | Direct maint role switching |
| `pgapp_worker` | `pgapp_app` | `FALSE` | `TRUE` | `FALSE` | Existing scoped tx switching (`WithinTx`) |
| `pgapp_maint` | `pgapp_app` | `FALSE` | `TRUE` | `FALSE` | Existing scoped tx switching (`WithinTx`) |

Forbidden edges: no passive `INHERIT`, no `pgapp_app_login` membership in `worker`/`maint`, no `worker ↔ maint`, no `ADMIN OPTION`, and no direct `worker_login → pgapp_app` or `maint_login → pgapp_app` shortcut (PostgreSQL supports indirect `SET ROLE` when every edge grants `SET TRUE`).

All role switching remains transaction-local (`set_config('role', ..., true)`), never session-level, preventing role or GUC leakage across PgBouncer/pgxpool reuse.

### 2. Fresh-Install Pre-201 Bootstrap Hook (Separate from Upgrade Adoption)

`internal/postgres/db.go` exposes:

```go
type MigrateOptions struct {
    BootstrapNoLoginPrivilegeRoles bool
}

func Migrate(ctx context.Context, pool *pgxpool.Pool, dir string) error
func MigrateWithOptions(ctx context.Context, pool *pgxpool.Pool, dir string, opts MigrateOptions) error
```

`cmd/migrate` exposes `--bootstrap-nologin-privilege-roles` (default `false`). **No environment variable** may enable this bootstrap, preventing accidental inheritance during ordinary deployments.

When migration `201` is pending:
1. If `BootstrapNoLoginPrivilegeRoles` is `false`, fail closed with an actionable error without mutating any role.
2. Verify the target database is a fresh-install run using a durable marker (never relying on migration history count alone; a partial fresh install with `001–200` applied can retry safely, while an existing upgrade cannot claim fresh-install status).
3. Verify the connected identity has required role-management authority.
4. Inside the migration `201` transaction (so any failure rolls back role DDL atomically):
   - Create or verify all three dormant login wrappers (`NOLOGIN`, `NOINHERIT`, `NOSUPERUSER`, `NOCREATEDB`, `NOCREATEROLE`, `NOREPLICATION`, `NOBYPASSRLS`, no passwords). Fail closed on any existing drift rather than silently repairing or flipping `LOGIN` off.
   - Ensure/verify all five exact membership edges (`INHERIT FALSE`, `SET TRUE`, `ADMIN FALSE`) and fail closed on unexpected memberships.
   - Alter `pgapp_app`, `pgapp_worker`, and `pgapp_maint` to `NOLOGIN`.
   - Execute unchanged migration `201` and record its checksum on commit.

### 3. Forward-Only Migration `202` (Declarative, Credential-Free)

`migrations/202_split_login_identities.sql`:
- Guarded idempotent creation of `pgapp_app_login`, `pgapp_worker_login`, and `pgapp_maint_login` as dormant `NOLOGIN` identities (no passwords in SQL).
- Does **not** alter an already-active existing wrapper's `LOGIN` flag or reset credentials.
- Grants and verifies the exact 5-edge membership matrix (`INHERIT FALSE, SET TRUE, ADMIN FALSE`), role attributes, and absence of unexpected memberships.
- Fails closed on any drift. On fresh installs following the pre-201 bootstrap, migration `202` acts as an idempotent verifier.

### 4. Startup Guards & Environment Policy

- Deployed environments (`production`, `staging`, managed dev, CI) strictly require `pgapp_app_login`, `pgapp_worker_login`, and `pgapp_maint_login` as `session_user` and startup `current_user`.
- `RoleInfo` validates `CanLogin`, `RoleInherit`, `IsSuperuser`, `BypassRLS`, `IsTableOwner`, exact `SET`/`MEMBER` capabilities, and absence of `ADMIN OPTION`.
- `internal/postgres/identity_guard.go` verifies `session_user` alongside `current_user`.
- Transitional compatibility uses a dedicated flag `DB_ALLOW_LEGACY_DIRECT_ROLE_URLS=false` (never reusing `PG_ENV_LOCAL_ONLY_BYPASS`):
  - Forbidden (startup/config error) in `production`, `staging`, CI, and managed runtimes.
  - Allowed only in unmanaged local development / isolated tests with explicit opt-in and a prominent startup warning.

### 5. Zero-Interruption Existing-Database Adoption Runbook

1. Apply migration `202` (provisions dormant identities; live pools remain untouched).
2. Provision passwords out-of-band via secret manager (never in Git, SQL, logs, or CLI args).
3. Enable `LOGIN` on each wrapper via controlled DBA operation on the writable primary.
4. Canary-verify authenticated `session_user`, TLS, role attributes, membership, and transaction-local `SET LOCAL ROLE`.
5. Roll app, worker, and maintenance pools independently to the new DSNs/expected usernames; verify readiness before draining old replicas.
6. Confirm zero sessions remain authenticated directly as `pgapp_app`/`pgapp_worker`/`pgapp_maint`.
7. Enforce `NOLOGIN` on the three privilege roles (note: `NOLOGIN` blocks new logins, not existing sessions).

## Consequences

- **Positive:** Resolves the `058`/`069` vs `201` contradiction without editing historical migrations or weakening security invariants; eliminates direct login onto privilege roles; aligns all three operational pools with the `pgapp_platform_ops_login` precedent (`migrations/147`).
- **Trade-offs:** Three additional connection identities/secrets to manage and rotate; migration-time DDL must run serialized on the writable primary.
- **Runtime overhead:** Negligible (role checks occur at startup and migration time, not per request).
- **HA / Failover:** Role definitions are cluster-wide and replicate via WAL; restarted replicas must hold synced `*_login` credentials. Never roll back by blindly restoring `LOGIN` on privilege roles.

## Alternatives Considered

- **Option 1 (Pre-provision `NOLOGIN` before `cmd/migrate`):** Rejected because `058` and `069` explicitly execute `ALTER ROLE ... LOGIN`, overwriting any pre-migration `NOLOGIN`.
- **Weaken migration `201`:** Rejected because it weakens the financial-ledger security boundary.
- **Direct `worker_login → pgapp_app` and `maint_login → pgapp_app` grants:** Rejected as unnecessary; indirect `SET ROLE` through `pgapp_worker`/`pgapp_maint` already works with `SET TRUE` on every edge.
