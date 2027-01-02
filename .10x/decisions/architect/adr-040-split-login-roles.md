# Architect Checkpoint — `adr-040-split-login-roles` (Chunk 0)

**Date:** 2027-01-02
**Branch:** `fix/adr040-split-login-roles` (off `origin/div_dev@f3290ac`)
**Canonical ADR:** [ADR-040](../../../docs/adr/040-split-login-and-privilege-roles.md)
**Release status:** HOLD (local commits only; no push, PR, merge, deploy, or prod DB access)

## Settled Decisions
- Separate `LOGIN` identities (`pgapp_app_login`, `pgapp_worker_login`, `pgapp_maint_login`) from `NOLOGIN` privilege roles (`pgapp_app`, `pgapp_worker`, `pgapp_maint`).
- Exact 5-edge membership matrix (`INHERIT FALSE, SET TRUE, ADMIN FALSE`), preserving `pgapp_worker → pgapp_app` and `pgapp_maint → pgapp_app`.
- Typed `MigrateOptions{BootstrapNoLoginPrivilegeRoles bool}` in `internal/postgres/db.go` + `--bootstrap-nologin-privilege-roles` in `cmd/migrate` (default `false`; no env var).
- Durable fresh-install bootstrap marker; pre-201 bootstrap creates/verifies dormant wrappers before altering privilege roles to `NOLOGIN` inside the migration `201` transaction.
- Forward-only `migrations/202_split_login_identities.sql` provisions dormant wrappers (credential-free) and verifies all 5 edges and attributes.
- Strict `*_login` startup guards in deployed envs + `DB_ALLOW_LEGACY_DIRECT_ROLE_URLS=false` local/test-only compatibility flag.
