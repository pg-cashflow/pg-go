---
name: verification-before-completion
description: Mandatory evidence-based verification gate before claiming any task, bugfix, or PR is done. Lists exact pg-go and pg-react checks.
---

# Verification Before Completion

**NO COMPLETION CLAIMS WITHOUT FRESH VERIFICATION EVIDENCE.**

Run the relevant commands *after* your final edit and read the exit code and output before stating "done", "fixed", or "passing".

## pg-go Verification Commands

### Fast Baseline (every Go change)
```powershell
go vet ./...
go test -count=1 ./internal/<changed-pkg>/...
```

### Race & Full Unit Suite
```powershell
go test -race -count=1 ./...
```

### Database Integration (when `internal/postgres/`, `migrations/`, `internal/api/`, or money/auth logic changes)
```powershell
$env:REQUIRE_DB = "1"
go test -count=1 ./...
```
(Or via Makefile: `make test-db`, `make golden` for `TestE2EMoneyLifecycle_DoubleEntryConservation`.)

### Coverage & Skip Audit (mirrors `.github/workflows/ci.yml`)
```powershell
$env:REQUIRE_DB = "1"
# Ensure TEST_DATABASE_URL points to your approved PG17+ test DB (never falls back to DATABASE_URL)
go test -race -v -coverprofile=coverage.out ./... -timeout 10m | Tee-Object -FilePath test_output.log
go run ./scripts/audit_skips.go test_output.log
go run ./scripts/check-coverage.go -profile=coverage.out -require-all
```
> **Database authorization rule:** A database being described as a test database by a human is **not** sufficient authorization; the test process must prove its target through `TEST_DATABASE_URL` and the database safety checks (`internal/testutil/db.go`: PG17+, allowlist, `REQUIRE_DB=1`, and `ALLOW_REMOTE_TEST_DB=1` only for explicitly approved remote test targets). Never fall back to `DATABASE_URL`.
`-v` is mandatory before `scripts/audit_skips.go` — without `-v`, Go omits `--- SKIP:` lines on passing packages and `audit_skips.go` reports a false-green `0 tests skipped`.

### Ledger / Migrations / Error Codes / Security
- Migrations changed: run `go run ./cmd/migrate/` and verify against PG17.
- Ledger/triggers changed: run `psql "$env:DATABASE_URL" -v ON_ERROR_STOP=1 -f scripts/sql/ledger_controls_test.sql` **and** `scripts/sql/ledger_trigger_coverage_test.sql`.
- RLS / `property_id` tables changed: run `scripts/sql/rls_coverage_test.sql` and `scripts/sql/rls_property_scope_ratchet.sql`.
- Payout cursor / index changed: run `scripts/sql/verify_gate1_1_explain.sql`.
- HTTP handlers (`internal/api`): ensure no raw `err.Error()` is returned in HTTP responses; run `gitleaks`/`gosec`/`govulncheck` when security-sensitive code changes.
- Error codes/API contract changed: verify `CONTRACT.md` and `internal/apierr/error-codes.json` match.
- Admission/onboarding slice: `make test-admission`.

## `pg-go/web/` Verification
- Confirm no React/JSX/TS/Vite assumptions were introduced.
- Audit changes against `.ux-profile.md` (colours, borders, typography 400/500/600, 12px floor, 8pt/4pt grid, 375px & 1280px viewports, WCAG 2.1 AA, reduced motion).
- If behavior changed, note manual browser confirmation as required.

## Sibling `pg-react/` Verification (only when working inside `pg-react/`)
```powershell
npm run lint
npm run check:error-codes
npm run test
npm run build
```

## Red Flags (Do Not Say "Done")
- Relying on a test run from *before* the last edit.
- Claiming DB behavior works when `REQUIRE_DB=1` was not set and DB tests skipped.
- Ignoring `-race` failures or flaky test retries.
- Skipping the `CONTRACT.md` / `error-codes.json` check after touching API errors or response shapes.

## PG Cashflow Definition of DONE

A passing build or green test alone never means **DONE**. Follow the lifecycle:

`DIAGNOSE → SPECIFY → FIX (TDD) → REVIEW (dylan-dog-triage → dylan-dog-hunter → opus-review per model-preferences.md) → VERIFY & CLOSE`

- Root cause must be understood before changing production code (no random patches).
- Changes must be minimal and test-first (RED → GREEN), with no unrelated refactors or overwrites of live work.
- Critical and Important review findings must be resolved (fixed with tests, or refuted with verified codebase evidence); review must separately assess **code correctness**, **spec conformance**, and **scope**.
- Passing development gates does **not** authorize production deployment (remains on **HOLD** unless separately authorized).

### Required Closeout Report (Bugfixes, Features, Refactors, Migrations, Security/Payment/DB/API, Cross-Repo, CI/Coverage Gates, Deployment Rules, Authoritative Specs/Contracts/ADRs/Policies)

| # | Deliverable | Required Evidence |
|---|-------------|-------------------|
| 1 | Root cause | Confirmed explanation (or `N/A (reason)` for non-bugfix changes) |
| 2 | Fix | Files and behavior corrected |
| 3 | Regression tests | RED → GREEN evidence (or `N/A (reason)` for non-executable policy/spec edits) |
| 4 | Test results | Exact commands and results |
| 5 | Code review | Dylan Dog (`dylan-dog-triage` + `dylan-dog-hunter`, or note fast-path/snapshot triage skip per `dylan-dog/SKILL.md`) + `opus-review` per `.sixth-sense/model-preferences.md` (note if `opus-review: false`, and in Antigravity note `Model: "pro"` is a runtime mapping, not guaranteed Claude Opus equivalence); findings and resolutions |
| 6 | Spec compliance | Requirements satisfied (reported separately from code correctness in Row 5 and git scope in Row 7) |
| 7 | Git scope | Exact files changed and working-tree status |
| 8 | Remaining risks | Open items explicitly documented |
| 9 | Deployment | `HOLD` unless separately authorized |

### Pure Documentation / Comment-Only Exception

Only for edits that do **not** alter technical requirements, security rules, financial policy, implementation behavior, compiler/linter/security directives (`//nolint`, `//go:build`, `//go:embed`, `#nosec`), API contracts (`CONTRACT.md`), ADRs, CI/coverage gates (`.github/workflows/**`, `scripts/check-coverage.go`, `scripts/audit_skips.go`, `Makefile`, `.gosec.json`), deployment `HOLD` rules, or workflow/agent governance (`AGENTS.md`, `.ux-profile.md`, `web/README.md`, `.agents/skills/**`, `.sixth-sense/*`). **When uncertain, use the full 9-row report.**
1. **Changed:** Exact files and purpose.
2. **Validated:** Markdown, links, formatting, or relevant checks performed.
3. **Scope:** Git status, unrelated changes preserved, deployment status (`HOLD` unless separately authorized).
