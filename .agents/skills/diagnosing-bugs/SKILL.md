---
name: diagnosing-bugs
description: Systematic, hypothesis-driven debugging loop for Go, PostgreSQL, concurrency, and web bugs. Use whenever something is broken or behaves unexpectedly before changing production code.
---

# Diagnosing Bugs

## The Iron Law

**NO FIXES WITHOUT ROOT CAUSE INVESTIGATION FIRST.** Complete the investigation and name the root cause out loud before modifying production code.

Before phase 1, check `.sixth-sense/learnings.jsonl` (see `references/learnings-ledger.md`) for entries relevant to the files, packages, or error codes involved.

## The Six-Phase Loop

### 1. Reproduce

Build a reliable, minimal feedback loop that proves the bug exists.

- **Go unit/service:** `go test -v ./internal/<pkg> -run TestName`
- **Go race/concurrency:** `go test -race -count=1 ./internal/<pkg> -run TestName`
- **PostgreSQL integration:** `REQUIRE_DB=1 go test -count=1 -v ./internal/postgres -run TestName`
- **API / money conservation:** `REQUIRE_DB=1 go test -count=1 -run TestE2EMoneyLifecycle_DoubleEntryConservation ./internal/api/`
- **Embedded `pg-go/web/`:** inspect browser/console behavior and network payload against `CONTRACT.md`.
- **Sibling `pg-react/`:** `npm run test -- <file>` (only when working in `pg-react/`).

### 2. Minimise

Strip away unrelated handlers, fixtures, or middleware until only the failing path remains. Isolate the exact repository method, SQL query, transaction boundary, or handler middleware.

### 3. Hypothesise

State **ONE** testable hypothesis grounded in evidence:

- Check `git diff` and `git log -n 10 --oneline` for recent changes.
- Read the full stack trace, SQL error code (`pgconn.PgError`), or HTTP response body (`error` + `code`).
- Check common `pg-go` failure modes: integer paise vs float conversion, missing property/tenant scope (`internal/requestscope`), missing transaction / `SELECT ... FOR UPDATE`, context cancellation, stale token version, or error code drift vs `internal/apierr/error-codes.json`.

### 4. Instrument

Add temporary `log` / `t.Logf` probes or read-only SQL checks to verify or falsify the hypothesis. Do **not** alter production behavior during this phase.

### 5. Fix

Apply the minimal, targeted correction at the narrowest responsible layer. Preserve unrelated behavior and in-flight changes — no drive-by refactors or cleanups.

Track attempts on this bug:

- **Fewer than 3 failed fixes:** return to Phase 3 (Hypothesise) with the new evidence — do not stack speculative patches.
- **3 or more failed fixes:** **STOP.** Do not attempt fix #4. Escalate to the user or re-examine the architecture/invariant before touching code again.

### 6. Regression Test

- Write a test reproducing the original bug (**red**).
- Apply the fix (**green**).
- Remove temporary instrumentation.
- Run targeted suite + `-race` where concurrency/state is touched, then follow `verification-before-completion`.

## Learnings Ledger

When Phase 3 or the fix uncovers a non-obvious, reusable pitfall (e.g., PG17 trigger behavior, Gin middleware ordering, Cashfree webhook idempotency quirk), append an entry per `references/learnings-ledger.md` with `"discovered_by": "diagnosing-bugs"`.
