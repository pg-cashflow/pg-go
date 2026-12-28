# Opus Second Opinion

Check `.sixth-sense/model-preferences.md` before running:

- If `opus-review: false`: skip and note `opus-review disabled by model-preferences.md`.
- If `opus-review: true` (PG Cashflow default): run one read-only independent pass **after** the primary pass completes.
- **Antigravity runtime note:** Dispatch via `invoke_subagent` with `Model: "pro"` (runtime mapping per `.sixth-sense/model-preferences.md`, **not** a guarantee of Claude Opus equivalence).

## Where It Fires

1. **Spec phase (`specifying-and-implementing`):** After Self-Review and `dylan-dog` Premortem.
   - `{DESCRIPTION}`: finished `.sixth-sense/spec.md`
   - `{PRIOR_REVIEW}`: self-review + Premortem findings
2. **Code review phase (`requesting-code-review`):** After `dylan-dog` Hunting (or snapshot/manual fallback).
   - `{DESCRIPTION}`: diff summary + base/head SHAs (or working-tree/file list)
   - `{PLAN_OR_REQUIREMENTS}`: `.sixth-sense/spec.md` (if active), relevant `CONTRACT.md` invariants, and `.sixth-sense/learnings.jsonl` entries
   - `{PRIOR_REVIEW}`: Dylan Dog's full report

## Output Schema (3 Separate Axes)

Match `dylan-dog-hunter.md` — never collapse axes into one ranking:
- **Issues:** Critical / Important / Minor, each with `file:line`, concrete trigger, and verdict (`CONFIRMED` / `PLAUSIBLE` — drop severity one notch when `PLAUSIBLE`).
- **Spec Conformance:** Missing/partial, Implemented but wrong.
- **Scope:** Out-of-scope edits, repository boundary check.
- **Assessment:** Ready to close? `Yes | No | With fixes`.

## Guardrails

- **Read-only:** Never mutate files, git index, or branches.
- **Independent, not rubber-stamp:** Specifically hunt for blind spots the first pass missed (e.g., subtle money/float bugs, cross-tenant leaks, lock ordering deadlocks, API contract breaks with `pg-react`).
- **One pass only:** Never start an open-ended multi-round debate between reviewers.
- **Never used for routine task dispatch** (use `opus-high` for task dispatch when `opus-routing: true`).
