---
name: using-sixth-sense
description: Framework bootstrap for Sixth Sense in pg-go — platform detection, subagent-stop guard, signal routing table, project boundaries, and skill discovery order.
---

# Using Sixth Sense (PG Cashflow / pg-go Edition)

Adapted from `dariovr1/sixth-sense` v1.0.0 (MIT) for `pg-go` (Go modular monolith + Neon/PostgreSQL + frozen embedded `web/` shell + sibling `pg-react/` repo).

## Subagent-Stop Guard

If you were dispatched as a subagent (your first message is a bounded task assignment, no prior conversation turns, told to execute and report back):

- Skip this bootstrap entirely.
- Execute the assigned task directly.
- Do **not** spawn nested subagents or re-dispatch `dispatching-parallel-agents` unless explicitly instructed.

## Signal Routing Table

Before writing code, check which signal fired, in order (earlier wins):

1. **Something is broken or behaves unexpectedly** → `diagnosing-bugs` (with `backend-engineering-discipline/references/debugging-discipline.md`; load `production-resilience.md` when a dependency, retry, timeout, queue, resource limit, readiness, or recovery path is involved; load `refactoring-and-legacy.md` when behavior is poorly characterized or no correct regression seam exists).
2. **Feasibility question, no build intended yet** → investigate directly and report a recommendation (no roundtable, no spec); consult `backend-engineering-discipline/references/boring-by-default.md` when evaluating new tech, `performance-and-scaling.md` for capacity claims, and `stress-testing.md` for a plan with meaningful load, money, automation, user, or account risk.
3. **Small, well-defined request** (≤3 independent tasks, ≤2 files each) → `crossroad-stack` + `backend-engineering-discipline` (load relevant references only: e.g. `think-before-coding`, `auth-and-authorization`, `security-discipline`, `query-discipline`, `migration-safety`, `idempotency-and-side-effects`, `error-handling-as-design`, `production-resilience`, `refactoring-and-legacy`) + `test-driven-development`.
4. **Large or ambiguous request** → `roundtable` → `specifying-and-implementing` (incorporating relevant `backend-engineering-discipline` gates) → `test-driven-development`. Use `stress-testing.md` for materially risky plans and `dylan-dog` Premortem before implementation.
5. **Work looks done, about to commit/merge** → `verification-before-completion` → `requesting-code-review` (Dylan Dog Hunting: triage → hunter, with the configured read-only Opus second opinion). The default review is lean; the optional six-lens scan is only for substantial or high-risk diffs. Review never auto-applies fixes; obtain explicit approval and handle remediation as a separate task.

## Project Artifacts

All persistent workflow state lives under `.sixth-sense/` at the repo root:

- `.sixth-sense/model-preferences.md` — model/effort routing (`opus-review: true`, `opus-routing: true`)
- `.sixth-sense/CONTEXT.md` — living domain vocabulary, invariants, and minimal ADR pointers
- `.sixth-sense/spec.md` — active specification being implemented
- `.sixth-sense/progress.md` — Heavy Workflow completion ledger
- `.sixth-sense/learnings.jsonl` — append-only log of non-obvious pitfalls

## Skill Loading and Project Boundaries

- Skills in `.agents/skills/<name>/SKILL.md` load on demand. Always read the matching `SKILL.md` before executing its workflow.
- `backend-engineering-discipline/SKILL.md` indexes 14 references. Load only those triggered by the changed behavior; do not preload all references.
- `requesting-code-review` is read-only. Dylan Dog's two-pass review and the configured Opus second opinion remain the default; optional six-lens work supplements them only for large/high-risk diffs.
- `diagnosing-bugs` requires a deterministic feedback loop, 3–5 ranked falsifiable hypotheses where evidence supports them, and the existing three-strike escalation rule.
- `test-driven-development` uses one behavioral test and one minimal implementation per vertical slice; do not batch all tests before all implementation.
- This repository does not define the zsl-superpowers issue-tracker, Parallel TDD worktree orchestration, To Issues, or Triage setup. Do not assume those commands, labels, project-board fields, or worktree contracts exist here. Use only the installed project-local skills and platform-supported tools.
- `pg-go/web/` is not the sibling `pg-react/` application. Do not apply React/TypeScript/Vite assumptions to the embedded shell.

When routing is genuinely ambiguous between two skills, state briefly which signal drove your choice and which skill you passed over.

## Attribution

Based on `dariovr1/sixth-sense` (MIT), forked from `obra/superpowers` (MIT), with conventions adapted from `mattpocock/skills`, `DietrichGebert/ponytail`, and `JuliusBrussee/caveman`. See `.sixth-sense/NOTICE.md`.
