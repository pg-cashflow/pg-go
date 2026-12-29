# Dylan Dog Checklist (PG Cashflow / Go + PostgreSQL + Web)

Apply relevant categories (in Hunting mode, triage assigns them; in Premortem and Snapshot mode, sweep all relevant categories).

1. **Money & Ledger Integrity (SFDIPOT / Invariants)**
   - Integer **paise** (`int64`) everywhere internally — any float conversion, truncation, or rounding drift?
   - Double-entry conservation preserved? Partial-payment rules (e.g., cash exact match) enforced?
   - Negative amounts, zero amounts, integer overflow, duplicate charge/refund paths?
2. **Auth, RBAC & Tenant Isolation (Security)**
   - Fail-closed authorization? Missing middleware, role check, or manager capability grant?
   - Cross-tenant / cross-property IDOR (query missing `property_id` / `owner_id` / `requestscope` filter)?
   - Token revocation (`token_version`), OTP/MFA lockout/replay, webhook HMAC verification, secret leakage in logs?
   - SQL injection (non-parameterized SQL string formatting)?
3. **PostgreSQL, Migrations & Data Integrity (CRUD)**
   - Missing transaction boundary around multi-step writes?
   - Migration safe to run on PG17 (`go run ./cmd/migrate/`), restartable, and compatible with in-flight readers/writers?
   - Trigger/constraint bypass, `NULL` edge cases, timezone mistakes (`internal/timeutil`, IST vs UTC billing dates)?
   - Unbounded queries / missing indexes / N+1 round trips in loops?
4. **Concurrency & Shared State**
   - Missing `SELECT ... FOR UPDATE`, optimistic lock, or unique idempotency constraint on concurrent webhooks/payments/allocations?
   - Lock-order deadlock risk across multiple rows/tables?
   - Shared mutable package/struct state, goroutine leaks, missing `ctx` cancellation, `-race` issues?
5. **Failure & Recovery**
   - Swallowed errors (`_ = ...`), wrong HTTP status, or missing error-code registration in `internal/apierr/error-codes.json`?
   - Partial failure between external calls (Cashfree, Firebase, SMS, WebPush) and DB commit?
   - Retry safety/idempotency when upstream times out after succeeding?
   - Unbounded wait, retry amplification, queue/pool exhaustion, missing degradation or recovery path?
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
12. **Clean Code (Changed Lines Only)**
    - Single responsibility: does a function/type combine unrelated behavior, persistence, transport, and recovery concerns without a clear owner?
    - Truthful names: do names hide mutation, side effects, error behavior, or an unexpected default?
    - Local reasoning: is the changed function too large or deeply nested, with an obvious extraction seam?
    - Dead code: did this diff introduce unused imports/helpers, unreachable branches, debug output, or commented-out code?
    - Comments: do comments compensate for unclear code rather than explain a non-obvious invariant or why?
    - Mixed concerns: does the diff combine unrelated features, cleanups, or operational changes?
    - Only report concrete issues on changed lines; follow existing conventions and avoid speculative abstraction.
