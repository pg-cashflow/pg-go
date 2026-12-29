---
name: diagnosing-bugs
description: Six-phase, hypothesis-driven debugging for Go, PostgreSQL, concurrency, and web bugs; builds a deterministic feedback loop before testing causes or changing production code.
---

# Diagnosing Bugs

## The Iron Law

**NO FIXES WITHOUT ROOT-CAUSE INVESTIGATION FIRST.** Build a credible feedback loop, reproduce the exact reported failure, test competing hypotheses, and name the root cause before changing production code.

Before Phase 1, check `.sixth-sense/learnings.jsonl` (see `references/learnings-ledger.md`) for entries relevant to the files, packages, or error codes involved. Read the domain glossary in `.sixth-sense/CONTEXT.md` and relevant ADRs before tracing unfamiliar modules. When the symptom involves a slow or failing dependency, retries, timeouts, queue/pool saturation, readiness, or recovery behavior, also load `.agents/skills/backend-engineering-discipline/references/production-resilience.md`.

## The Six-Phase Diagnose Loop

### 1. Build the feedback loop

Spend disproportionate effort creating a fast, deterministic, agent-runnable pass/fail signal. The loop must test the user's actual symptom, not a nearby failure. Minimise unrelated handlers, fixtures, middleware, and dependencies until the failing path is clear.

Choose the narrowest valid technique. Try this ladder roughly in order; skip a rung only when it cannot reach the failure or a later rung is materially faster and equally faithful:

1. **Failing test at the correct seam** — unit, service, integration, or end-to-end test that reaches the real call chain.
2. **HTTP script** — `curl` or a small client against a running development server.
3. **CLI fixture** — invoke a command with a captured fixture and compare stdout/stderr with an expected result.
4. **Headless browser** — Playwright/Puppeteer for DOM, console, and network behavior when a browser path is involved.
5. **Trace replay** — save a real request, webhook, event, or network payload and replay it through the relevant path.
6. **Throwaway harness** — boot the smallest real subset of the system that exercises the failing function and required dependencies.
7. **Property/fuzz loop** — generate repeated inputs when the failure is input-dependent or intermittent.
8. **Bisection harness** — automate commit, version, or dataset bisection when the regression window is known.
9. **Differential loop** — run identical inputs against the previous and changed implementations/configurations and compare outputs.
10. **Human-in-the-loop script** — last resort when a human action is unavoidable; script the steps, capture output, timestamp the result, and define a stop condition.

Treat the loop as a product:

- Make setup faster by caching safe setup and narrowing unrelated initialization.
- Assert on the exact symptom, not merely that the process did not crash.
- Pin time, seed randomness, isolate filesystem/network state, and control external dependencies where practical.
- For intermittent failures, repeat or stress the trigger until the reproduction rate is useful; record the observed rate and sample count.
- For performance regressions, capture a baseline with a timing harness or profiler before changing code. Do not use logs as a substitute for measurement.

**Do not proceed to Phase 2 without a feedback loop you trust.** If no loop can be built, stop. State what was tried and request one of: access to the reproducing environment, a captured artifact (HAR, logs, core dump, timestamped recording, request/event payload), or explicit authorization for temporary production instrumentation. Do not guess at a root cause.

### 2. Reproduce the exact failure

Run the loop and capture the original symptom before testing hypotheses.

Confirm all three:

- The loop produces the user's reported failure, not a nearby symptom.
- It reproduces across multiple runs, or at a useful rate for a non-deterministic bug.
- The exact error, wrong output, state transition, or latency measurement is saved for comparison after the fix.

If the reproduction does not match the report, return to Phase 1 and correct the loop. Do not proceed with the wrong bug.

### 3. Generate ranked, falsifiable hypotheses

Before testing any cause, generate **3–5 ranked hypotheses** when the evidence supports that many. Do not invent weak candidates to hit a quota; if fewer than three are credible, state why. Rank by evidence, likelihood, and cost to falsify — not by familiarity.

For each hypothesis, state:

- The suspected cause.
- The evidence that makes it plausible.
- A falsifiable prediction in this form: **“If X is the cause, changing or observing Y should make the failure disappear; changing or observing Z should make it worse.”**
- The cheapest probe that distinguishes it from the other hypotheses.

Useful evidence sources include:

- `git diff` and `git log -n 10 --oneline` for the regression window.
- Full stack trace, `pgconn.PgError` code/constraint, HTTP response body (`error` + `code`), structured logs, and request/trace IDs.
- Relevant `pg-go` failure modes: integer paise versus float conversion, missing property/tenant scope (`internal/requestscope`), missing transaction or `SELECT ... FOR UPDATE`, lock ordering, context cancellation, stale token version, Cashfree webhook idempotency, migration behavior, or drift from `internal/apierr/error-codes.json`.

Show the ranked hypotheses and predictions to the user before probing them. Do not block an autonomous run on a routine confirmation; proceed in ranked order and record that the checkpoint was not interactive.

### 4. Instrument one prediction at a time

Every probe must map to one prediction from Phase 3. Change one variable at a time. **Do not alter production behavior during this phase.**

- Prefer a debugger or REPL when available; one precise breakpoint beats broad logging.
- Otherwise add targeted logs only at boundaries that distinguish the current hypotheses.
- Prefix every temporary diagnostic log/assertion with a unique marker, for example `[DEBUG-a4f2]`. Never add untagged temporary diagnostics.
- Do not log secrets, tokens, raw payment credentials, or unnecessary PII.
- Remove or redact sensitive data in captured artifacts before sharing them.
- For performance, use a timing harness, query plan, allocation profile, or profiler; establish the baseline first.

Do not log everything and grep later. Stop probing a hypothesis when its prediction is falsified.

### 5. Fix and add a regression test

Write the regression test **before the fix** when a correct seam exists.

A correct seam exercises the real failure pattern at the level where it occurs. For example, if the defect requires two callers racing, a single-caller unit test is not a correct seam; use a concurrent service or PostgreSQL integration test that preserves the contested behavior.

- Convert the minimised reproduction into a failing test at that seam.
- Run it and verify RED for the expected failure reason.
- Apply the smallest correction at the narrowest responsible layer.
- Run the test and verify GREEN.
- Replay the original, unminimised Phase 1 scenario to prove the user-visible bug is fixed.
- Preserve existing contracts, unrelated behavior, and in-flight changes. Do not add drive-by refactors.

If no correct test seam exists, document that as an architectural finding. Do not add a shallow regression test that creates false confidence. Record the missing seam and recommend an architecture follow-up after the immediate incident is contained.

**Three-strike rule:** after fewer than three failed fix attempts, return to Phase 3 with the new evidence and revise the ranking. After **three failed fixes**, stop; do not attempt a fourth speculative patch. Escalate with the evidence and the unresolved invariant.

### 6. Cleanup and post-mortem

Before declaring the bug fixed:

- Re-run the original Phase 1 feedback loop; the original failure must no longer reproduce.
- Confirm the regression test passes, or document why no correct seam exists.
- Search for the unique `[DEBUG-...]` marker and remove all temporary instrumentation.
- Delete throwaway harnesses and prototypes, unless they are deliberately retained in a clearly marked debug/test location with a reason.
- Re-run targeted tests and `-race` when concurrency or shared state is involved; then follow `verification-before-completion`.
- State which hypothesis was confirmed and why the others were falsified.
- Record the confirmed root cause in the fix/PR summary so the next investigator learns from it.
- Ask what architectural condition would have prevented the bug. If the answer is a missing seam, tangled callers, or hidden coupling, link `.agents/skills/backend-engineering-discipline/references/refactoring-and-legacy.md` and recommend a bounded follow-up after the fix is verified.

## `pg-go` Feedback Commands

Use the narrowest command matching the failure. Do not silently allow a required database test to skip.

```powershell
# Go unit/service
 go test -v -count=1 ./internal/<pkg> -run TestName

# Go race/concurrency
 go test -race -count=1 ./internal/<pkg> -run TestName

# PostgreSQL integration (must execute against the intended disposable/test DB)
 $env:REQUIRE_DB = "1"
 go test -count=1 -v ./internal/postgres -run TestName

# API / money conservation
 $env:REQUIRE_DB = "1"
 go test -count=1 -v ./internal/api -run TestE2EMoneyLifecycle_DoubleEntryConservation
```

- **Embedded `pg-go/web/`:** capture browser/console behavior and network payloads; compare the request/response against `CONTRACT.md`.
- **Sibling `pg-react/`:** use `npm run test -- <file>` only when the task explicitly changes that separate repository.
- Keep database target, credentials, migration state, and destructive scope explicit. Enforce `internal/testutil/db.go` and `.agents/skills/verification-before-completion/SKILL.md` DB guards: target only an allowlisted PG17+ `TEST_DATABASE_URL` (`pg_test`, `pg_cashflow_test`, or `TEST_DATABASE_ALLOWLIST`), require `ALLOW_REMOTE_TEST_DB=1` for an approved remote Neon test branch (never matching `PROD_DATABASE_URL` or `STAGING_DATABASE_URL`), and **never** fall back to `DATABASE_URL` or point a repro harness at production or an unallowlisted Neon database.

## Learnings Ledger

When Phase 3 or the fix uncovers a non-obvious, reusable pitfall (e.g., PG17 trigger behavior, Gin middleware ordering, Cashfree webhook idempotency), append an entry per `references/learnings-ledger.md` with `"discovered_by": "diagnosing-bugs"` only when the task authorizes the ledger update. Otherwise report the proposed entry without editing the ledger.


## Local Issue-Capture Hook

When diagnosis reveals a verified follow-up that is outside the approved fix, depends on a separate owner, or cannot be safely completed in the current incident, capture it through `.agents/skills/to-issues/SKILL.md`. Place an untriaged candidate in `.sixth-sense/triage/inbox/`; do not mark it accepted or assign a wave. Include the reproducible trigger, `file:line` or test/log evidence, user/data/SLA impact, uncertainty, and the exact diagnostic work still needed.

Do not create an issue for every discarded hypothesis or temporary probe. Do not turn an unverified hypothesis into a confirmed bug. Do not widen the current fix to consume an adjacent issue. Issue capture does not authorize code changes, external actions, commits, pushes, or deployment.
