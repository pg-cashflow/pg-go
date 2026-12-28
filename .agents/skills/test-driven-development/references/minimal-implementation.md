# Minimal Implementation

Adapted from `DietrichGebert/ponytail` (MIT) via `dariovr1/sixth-sense`.

## Ladder (stop at the first rung that cleanly solves the task)

1. **Delete / omit** — if the behavior isn't required by a spec or failing test, don't write it.
2. **Reuse existing repo code** — check `internal/` helpers (`internal/apierr`, `internal/requestscope`, `internal/timeutil`, `internal/crypto`, etc.).
3. **Standard library / SQL constraint** — use Go stdlib or PostgreSQL constraints/indexes before writing custom machinery.
4. **Small, direct function** — write the clearest straightforward code for the current requirement.
5. **New abstraction** — introduce an interface or helper *only* when a real second caller or test seam requires it.

## When NOT to Be Lazy

Never cut corners on:
- Money arithmetic / double-entry ledger integrity (integer paise, DB transactions).
- Authentication, RBAC, capability grants, and tenant/property isolation (fail closed).
- SQL parameterization (never concatenate user input into SQL).
- Error code registration (`internal/apierr/error-codes.json` + `CONTRACT.md`).
- Concurrency safety (`-race`, idempotency keys, row locks).
- Input validation at API boundaries.

If you intentionally defer a non-critical cleanup, mark it with `cut-corner: <reason>` rather than hiding it.
