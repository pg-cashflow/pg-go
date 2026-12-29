---
name: using-sixth-sense
description: Framework bootstrap for Sixth Sense in pg-go — task routing, platform detection, subagent-stop guard, signal table, project boundaries, and skill discovery order.
---

# Using Sixth Sense (PG Cashflow / pg-go Edition)

Adapted from `dariovr1/sixth-sense` v1.0.0 (MIT) for `pg-go` (Go modular monolith + Neon/PostgreSQL + frozen embedded `web/` shell + sibling `pg-react/` repo).

## Subagent-Stop Guard

If you were dispatched as a subagent (your first message is a bounded task assignment, no prior conversation turns, told to execute and report back):

- Skip this bootstrap entirely.
- Execute the assigned task directly.
- Do **not** spawn nested subagents or invoke nested `invoke_subagent` calls unless explicitly instructed.


## Upstream Task Routing

Apply the repository policy in `AGENTS.md` before selecting a Sixth Sense workflow:

- **Go directly through Sixth Sense** for reproducible bugs, small bounded changes, implementation-level refactors, test-only work, and read-only code review.
- **Route to 10x-Team first** for new product features, strategy or scope decisions, architecture changes, data-model/migration decisions with architectural impact, cross-domain work, and multi-phase initiatives. Read `.agents/skills/10x-team/SKILL.md` and only the specialist references it requests.
- When 10x-Team has completed discovery, obtained design approval, recorded required ADRs in canonical `docs/adr/`, and completed planning, it delegates implementation (Phase 4) and verification (Phase 5) back to Sixth Sense. This skill remains the execution contract for TDD, diagnosis, parallel TDD, read-only review, and verification.
- If work routed directly here uncovers a product, architecture, cross-domain, or data-model decision, stop the affected slice and escalate to 10x-Team. Do not silently make that decision in implementation.
- Do not create or maintain `.10x/` role state from a Sixth Sense execution task. Record execution progress in the existing `.sixth-sense/` locations and hand the outcome back to the 10x-Team coordinator when applicable.

This routing clause does not relax any Sixth Sense gate or authorize push, deployment, production configuration changes, or lifting production **HOLD**.

## Signal Routing Table

Before writing code, check which signal fired, in order (earlier wins):

1. **Something is broken or behaves unexpectedly** → `diagnosing-bugs` (with `backend-engineering-discipline/references/debugging-discipline.md`; load `production-resilience.md` when a dependency, retry, timeout, queue, resource limit, readiness, or recovery path is involved; load `refactoring-and-legacy.md` when behavior is poorly characterized or no correct regression seam exists).
2. **Feasibility question, no build intended yet** → investigate directly and report a recommendation (no roundtable, no spec); consult `backend-engineering-discipline/references/boring-by-default.md` when evaluating new tech, `performance-and-scaling.md` for capacity claims, and `stress-testing.md` for a plan with meaningful load, money, automation, user, or account risk.
3. **Small, well-defined request** (≤3 independent tasks, ≤2 files each) → `crossroad-stack` + `backend-engineering-discipline` (load relevant references only: e.g. `think-before-coding`, `auth-and-authorization`, `security-discipline`, `query-discipline`, `migration-safety`, `idempotency-and-side-effects`, `error-handling-as-design`, `production-resilience`, `refactoring-and-legacy`) + `test-driven-development`.
4. **Large or ambiguous request that is not a product/architecture initiative** → `roundtable` → `specifying-and-implementing` (incorporating relevant `backend-engineering-discipline` gates) → `test-driven-development`. New features, strategy/architecture decisions, cross-domain work, and multi-phase initiatives route to 10x-Team first under `AGENTS.md`; approved implementation and verification still return here. Use `stress-testing.md` for materially risky plans and `dylan-dog` Premortem before implementation.
5. **Several independent, accepted slices** → `triage` → `parallel-tdd` only when acceptance criteria, dependencies, file ownership, and test isolation are explicit. Otherwise execute serially. `to-issues` records verified follow-up work; it does not authorize implementation.
6. **Work looks done, about to commit/merge** → `verification-before-completion` → `requesting-code-review` (Dylan Dog Hunting: triage → hunter, with the configured read-only Opus second opinion). The default review is lean; the optional six-lens scan is only for substantial or high-risk diffs. Review never auto-applies fixes; handle any approved remediation as a separate TDD step.

## Project Artifacts

Sixth Sense execution state lives under `.sixth-sense/` at the repo root. 10x-Team strategy, phase decisions, handoffs, and review summaries live separately under `.10x/`; do not mirror either state store:

- `.sixth-sense/model-preferences.md` — model/effort routing (`opus-review: true`, `opus-routing: true`)
- `.sixth-sense/CONTEXT.md` — living domain vocabulary, invariants, and minimal ADR pointers
- `.sixth-sense/spec.md` — active specification being implemented
- `.sixth-sense/progress.md` — Heavy Workflow completion ledger
- `.sixth-sense/learnings.jsonl` — append-only log of non-obvious pitfalls
- `.sixth-sense/issues/<feature-slug>/` — accepted issue files and feature PRDs, using the 13-field issue schema in `to-issues`
- `.sixth-sense/triage/{inbox,accepted,out-of-scope}/` — candidate intake and durable triage decisions
- `.sixth-sense/work/<feature-slug>/` — local integration summaries, nine-row closeout evidence, and append-only `.tdd-progress.jsonl` milestone events
- `.sixth-sense/work/claims/` — ephemeral cross-worktree claim locks; never treat YAML `claimed_by` as a lock

## Skill Loading and Project Boundaries

- Skills in `.agents/skills/<name>/SKILL.md` load on demand. Always read the matching `SKILL.md` before executing its workflow.
- `backend-engineering-discipline/SKILL.md` indexes 14 references. Load only those triggered by the changed behavior; do not preload all references.
- `requesting-code-review` is read-only. Dylan Dog's two-pass review and the configured Opus second opinion remain the default; optional six-lens work supplements them only for large/high-risk diffs.
- `diagnosing-bugs` requires a deterministic feedback loop, 3–5 ranked falsifiable hypotheses where evidence supports them, and the existing three-strike escalation rule.
- `test-driven-development` uses one behavioral test and one minimal implementation per vertical slice; do not batch all tests before all implementation.
- `to-issues`, `triage`, and `parallel-tdd` are now defined project-local skills. Their local Markdown, 13-field YAML, worktree, claim-lock, database-isolation, and local-only shipping contracts are authoritative only within the constraints set by `AGENTS.md` and the mandatory Sixth Sense gates. No GitHub issue tracker or `/zsl:*` command is assumed.
- Antigravity workers are dispatched through `invoke_subagent` with a supported `Model` from `.sixth-sense/model-preferences.md`. Workers do not spawn nested agents. If invocation is unavailable, execute serially; do not pretend parallel work occurred.
- Use Windows PowerShell 5.1 for agent helper scripts. Bash/WSL snippets are not an execution contract for this repository.
- `parallel-tdd` defaults to two active workers (hard cap three), permits only three AC-coverage rounds, and defaults to `--no-ship`. Worker database tests are unit/targeted only unless each integration writer has a distinct verified test database identity; otherwise run `REQUIRE_DB=1` integration tests serially on the integration worktree after all worker claims are released.
- `pg-go/web/` is not the sibling `pg-react/` application. Do not apply React/TypeScript/Vite assumptions to the embedded shell.

When routing is genuinely ambiguous between two skills, state briefly which signal drove your choice and which skill you passed over.

## Attribution

Based on `dariovr1/sixth-sense` (MIT), forked from `obra/superpowers` (MIT), with conventions adapted from `mattpocock/skills`, `DietrichGebert/ponytail`, and `JuliusBrussee/caveman`. See `.sixth-sense/NOTICE.md`.
