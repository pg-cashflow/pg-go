# Dylan Dog Checklist (PG Cashflow / Go + PostgreSQL + Web)

Apply the relevant categories (in Hunting mode, triage assigns them; in Premortem and Snapshot mode, sweep all relevant ones).

1. **Money & Ledger Integrity (SFDIPOT / Invariants)**
   - Integer **paise** (`int64`) everywhere internally — any float64 conversion, truncation, or rounding drift?
   - Double-entry conservation preserved? Partial payment rules (e.g., cash exact match) enforced?
   - Negative amounts, zero amounts, integer overflow, or duplicate charge/refund paths?
2. **Auth, RBAC & Tenant Isolation (Security)**
   - Fail-closed authorization? Missing middleware, missing role check, or missing manager capability grant?
   - Cross-tenant / cross-property IDOR (query missing `property_id` / `owner_id` / `requestscope` filter)?
   - Token revocation (`token_version`), OTP/MFA lockout/replay, webhook HMAC signature verification, secret leakage in logs?
   - SQL injection (any non-parameterized SQL string formatting)?
3. **PostgreSQL, Migrations & Data Integrity (CRUD)**
   - Missing transaction boundary around multi-step writes?
   - Migration safe to run on PG17 (`go run ./cmd/migrate/`), idempotent, and compatible with in-flight readers/writers?
   - Trigger/constraint bypass, `NULL` edge cases, timezone mistakes (`internal/timeutil`, IST vs UTC billing dates)?
   - Unbounded queries / missing indexes / N+1 round trips in loops?
4. **Concurrency & Shared State**
   - Missing `SELECT ... FOR UPDATE`, optimistic lock, or unique idempotency constraint on concurrent webhooks/payments/allocations?
   - Lock ordering deadlock risk across multiple rows/tables?
   - Shared mutable package/struct state, goroutine leaks, missing `ctx` cancellation, `-race` issues?
5. **Failure & Recovery**
   - Swallowed errors (`_ = ...`), wrong HTTP status code, or missing error-code registration in `internal/apierr/error-codes.json`?
   - Partial failure between external calls (Cashfree, Firebase, SMS, WebPush) and DB commit?
   - Retry safety and idempotency when upstream times out after succeeding?
6. **Cross-Layer API & Frontend Contract**
   - Breaking change against `CONTRACT.md` (response envelope, field name, HTTP status, `code`)?
   - Sibling `pg-react/` impact (`packages/types/index.ts`, `npm run check:error-codes`)?
   - `pg-go/web/` frozen shell accidentally modified with React/TS assumptions or XSS (`innerHTML`)?
   - UI changes checked against `.ux-profile.md` (WCAG 2.1 AA, 12px floor, 400/500/600 weights, reduced motion, 375px/1280px)?
7. **Boundary & Equivalence**
   - Off-by-one (`<` vs `<=`), empty slices vs `nil`, pagination limits, string lengths, Unicode/BCP-47 locale edge cases?
8. **Mutation Thinking & Oracles**
   - For every key boolean/comparison in scope: if you flip `<` to `<=` or drop the check, would a test fail?
   - Are DB tests actually running (`REQUIRE_DB=1`), not silently skipping?
9. **Unnecessary Complexity & Maintainability**
   - Speculative abstractions, duplicated domain helpers, orthogonal edits outside task scope?
10. **Dependency Legitimacy**
    - Any new dependency in `go.mod` / `package.json` unnecessary, unverified, or vulnerable?
11. **Decision Coverage**
    - Are accepted decisions from `.sixth-sense/CONTEXT.md` and mitigations from the active Premortem actually implemented?
