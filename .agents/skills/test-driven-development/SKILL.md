---
name: test-driven-development
description: Stack-aware, vertical-slice Red-Green-Refactor workflow using behavioral tests through public interfaces, minimal implementation, and deliberate deletion of unnecessary code.
---

# Test-Driven Development

## The Iron Law

Write **one failing behavioral test before the production code for that behavior**. Verify RED for the expected reason, implement the minimum code to pass (GREEN), then refactor safely. Repeat one vertical slice at a time.

A test is valuable when it describes an observable capability and fails when that capability breaks. Prefer tests through public service/API interfaces over tests of private helpers, internal call order, or data-structure shape. Do not mock the behavior being verified.

For `pg-go`, a PostgreSQL integration test is the correct public seam when the behavior under test is a constraint, trigger, transaction boundary, lock, isolation level, or SQL semantics. It does not replace an end-to-end service/API test when the bug is in the caller chain.

## Before the First Test: List Behaviors

Before writing tests, list the observable behaviors and prioritize them. Cover the risks relevant to the change:

- Happy path(s).
- Boundary values (0, negative, max, empty, nil, single-item, duplicate).
- Money/ledger invariants (integer paise, no float rounding, double-entry conservation).
- Auth/tenant boundaries (missing token, wrong role, missing capability grant, cross-property IDOR).
- Concurrency/idempotency (duplicate webhook/transaction ID, concurrent writes, replay after timeout).
- Failure behavior (timeouts, cancellation, retryability, partial provider success, stable error response).
- Error contract (`{ "error": "...", "code": "domain.reason" }` matching `CONTRACT.md` and `internal/apierr/error-codes.json`).

For material or ambiguous public-contract changes, resolve the interface and acceptance criteria through the existing Sixth Sense planning/spec workflow before implementation. Do not add a new approval ceremony for routine, already-specified slices.

## Vertical Slices, Not Horizontal Test Batches

Use **tracer bullets**: each slice proves one narrow observable path end-to-end through the layers that behavior actually crosses.

- Start with one representative test that proves the path works.
- Implement only enough to make that test pass.
- Refactor that slice while GREEN.
- Add the next behavior test, observe RED, implement the minimum, then return to GREEN.
- Keep tests and implementation interleaved. Do not write a large batch of speculative tests first and then implement the whole batch.
- Do not build future abstractions or features ahead of the current failing behavior.

Avoid horizontal slicing such as “all schema tests, then all service tests, then all API code.” A completed vertical slice should be independently testable or demonstrable at the layer boundary that owns its behavior.

## The Red-Green-Refactor Loop

1. **RED:** Write one focused test through the best public interface. Run it and confirm it fails for the intended behavior, not because the test or environment is broken.
2. **GREEN:** Write the smallest production change that satisfies this behavior. Do not anticipate later tests.
3. **REFACTOR:** Keep tests green. Improve names, ownership, seams, and control flow; remove code that is no longer needed. Run the focused test after each structural step.
4. Repeat for the next behavior.

If a regression has no correct test seam, do not substitute a shallow private-method test. Document the seam limitation and use `diagnosing-bugs` / `backend-engineering-discipline/references/refactoring-and-legacy.md` to identify the narrowest safe seam.

## Refactor Step: Delete Deliberately

Each refactor pass must consider removal, not just additions. Look for:

- dead code, unused imports/helpers, unreachable branches, stale compatibility paths;
- temporary `DEBUG` logs, `fmt.Print`, `console.log`, debugger statements, and commented-out code;
- comments that explain what unclear code does (rewrite the code; retain comments that explain a non-obvious invariant or why);
- speculative abstractions, unnecessary configuration, pass-through wrappers, and duplicated logic;
- custom logic replaceable by a clearer Go/Web standard-library or native PostgreSQL feature.

Use the existing refactor tags when useful:

- `delete` — remove dead code or unused helpers.
- `stdlib` — replace custom logic with Go/Web standard library.
- `native` — use native PostgreSQL/SQL constraints or types where clearer.
- `yagni` — remove speculative abstractions not required by a test or spec.
- `shrink` — simplify control flow without losing clarity.

Preserve observable behavior during refactoring. Split feature behavior changes from cleanup when combining them would make review or rollback ambiguous. Do not refactor unrelated code merely because it is nearby.

For detailed behavior-preserving transformations and poorly tested legacy code, load `.agents/skills/backend-engineering-discipline/references/refactoring-and-legacy.md` on demand.

## Stack References (load via `crossroad-stack`)

- **Go / PostgreSQL (`pg-go`):** `references/go.md`
- **Embedded vanilla web (`pg-go/web/`):** `references/embedded-web.md`
- **Sibling React 19 / TS / Vite / Vitest (`pg-react/`):** `references/react.md`
- **Shared discipline:** `references/minimal-implementation.md`, `references/seams-and-interfaces.md`
- **Refactoring / legacy-code safety:** `.agents/skills/backend-engineering-discipline/references/refactoring-and-legacy.md` when behavior is uncertain, tests are weak, or a structural change is risky.

## Verification

Run the stack's fast targeted test after each GREEN/refactor step. Run broader tests, `-race`, database integration, `go vet`, coverage, and `verification-before-completion` according to the changed risk surface. Never declare done from a test that did not execute the behavior under test.


## Acceptance-Criteria Coverage and Parallel-Run Hooks

For work tracked by `.sixth-sense/issues/`, maintain an explicit AC-to-test map. Each criterion (`AC-01`, `AC-02`, ...) must identify a behavioral test, the exact command that executes it, the resulting evidence, and pass/gap status. A line-coverage percentage does not prove acceptance-criteria coverage. Use `scripts/check-coverage.go` for the repository's package regression floors and `scripts/audit_skips.go` against verbose test output; these checks supplement, not replace, the AC map.

When invoked by `parallel-tdd`, accept the orchestration workflow's `--no-ship` flag. This is a workflow flag, not a Go test or Git option. It permits worker-local commits and local wave merges into `feature/<feature-slug>`, but prohibits `git push`, remote PR creation, release-branch merge, deployment, and lifting production `HOLD`. `--no-ship` is the default for Parallel TDD.

Append milestone events to `.sixth-sense/work/<feature-slug>/.tdd-progress.jsonl`: RED observed, GREEN observed, refactor complete, coverage round, agent complete, blocked, or stopped. Keep the file append-only, use UTC timestamps, and omit secrets, tokens, URLs, and PII. Emit events at meaningful transitions; do not poll the log or add a timer-based heartbeat loop. Agent completion/notification is the synchronization signal.

Parallel coverage closure is bounded to three rounds. After round three, any acceptance criterion without an executed behavioral test or required evidence remains `BLOCKED`; never waive it or report success. PostgreSQL tests follow the `parallel-tdd` isolation contract: serialized after merge or an explicitly isolated `TEST_DATABASE_URL` per concurrent writer. Never share a test database between parallel writers.
