---
name: using-sixth-sense
description: Framework bootstrap for Sixth Sense in pg-go — platform detection, subagent-stop guard, signal routing table, and skill discovery order.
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

1. Something is broken or behaves unexpectedly → `diagnosing-bugs` (with `backend-engineering-discipline/references/debugging-discipline.md` for incident-vs-bug triage & bias killers)
2. Feasibility question, no build intended yet → investigate directly and report a recommendation (no roundtable, no spec); consult `backend-engineering-discipline/references/boring-by-default.md` when evaluating new tech
3. Small, well-defined request (≤3 independent tasks, ≤2 files each) → `crossroad-stack` + `backend-engineering-discipline` (load relevant reference(s), e.g., `think-before-coding`, `auth-and-authorization`, `security-discipline`, `query-discipline`, `migration-safety`, `idempotency-and-side-effects`, `error-handling-as-design`) + `test-driven-development`
4. Large or ambiguous request → `roundtable` → `specifying-and-implementing` (incorporating `backend-engineering-discipline` gates) → `test-driven-development`
5. Work looks done, about to commit/merge → `verification-before-completion` → `requesting-code-review` (with `dylan-dog` Hunting mode)

## Project Artifacts

All persistent workflow state lives under `.sixth-sense/` at the repo root:

- `.sixth-sense/model-preferences.md` — model/effort routing (`opus-review: true`, `opus-routing: true`)
- `.sixth-sense/CONTEXT.md` — living domain vocabulary, invariants, and minimal ADR pointers
- `.sixth-sense/spec.md` — active specification being implemented
- `.sixth-sense/progress.md` — Heavy Workflow completion ledger
- `.sixth-sense/learnings.jsonl` — append-only log of non-obvious pitfalls

## Antigravity Loading

Skills in `.agents/skills/<name>/SKILL.md` load on demand. Always read the matching `SKILL.md` before executing its workflow. When routing is genuinely ambiguous between two skills, state briefly which signal drove your choice and which skill you passed over.

## Attribution

Based on `dariovr1/sixth-sense` (MIT), forked from `obra/superpowers` (MIT), with conventions adapted from `mattpocock/skills`, `DietrichGebert/ponytail`, and `JuliusBrussee/caveman`. See `.sixth-sense/NOTICE.md`.
