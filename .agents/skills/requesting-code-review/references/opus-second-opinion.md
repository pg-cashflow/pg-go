# Opus Second Opinion

Check `.sixth-sense/model-preferences.md` before running:

- If `opus-review: false`: skip and note `opus-review disabled by model-preferences.md`.
- If `opus-review: true` (PG Cashflow default): run one read-only independent pass **after** the primary review.
- **Antigravity runtime note:** Dispatch via `invoke_subagent` with `Model: "pro"` (runtime mapping per `.sixth-sense/model-preferences.md`, not a guarantee of Claude Opus equivalence).

## Where It Fires

1. **Spec phase (`specifying-and-implementing`):** After Self-Review and `dylan-dog` Premortem.
   - `{DESCRIPTION}`: finished `.sixth-sense/spec.md`
   - `{PRIOR_REVIEW}`: self-review + Premortem findings
2. **Code review phase (`requesting-code-review`):** After Dylan Dog Hunting (including verification of any optional six-lens candidates).
   - `{DESCRIPTION}`: diff summary + base/head SHAs (or working-tree/file list)
   - `{PLAN_OR_REQUIREMENTS}`: `.sixth-sense/spec.md` (if active), relevant `CONTRACT.md` invariants, accepted ADRs, and `.sixth-sense/learnings.jsonl` entries
   - `{PRIOR_REVIEW}`: Dylan Dog's verified report

## Output Schema (3 Separate Axes)

Match `dylan-dog-hunter.md` — never collapse axes into one ranking:

- **Issues:** Critical / Important / Minor, each with `file:line`, concrete trigger, verdict (`CONFIRMED` / `PLAUSIBLE` — drop severity one notch when `PLAUSIBLE`), and confidence (0–100).
- **Spec Conformance:** Missing/partial and implemented-but-wrong requirements.
- **Scope:** Out-of-scope edits and repository-boundary check.
- **Assessment:** Ready to merge? `Yes | No | With fixes`.

Apply the same Do-Not-Flag filter as Dylan Dog. Do not repeat low-confidence findings to pad the report. Drop all findings below **60 confidence**. Confidence is not severity and never authorizes remediation.

## Guardrails

- **Read-only:** Never mutate files, git index, HEAD, or branches. Do not auto-fix, commit, or revert.
- **Independent, not rubber-stamp:** Hunt for blind spots the first pass missed (e.g., subtle money/float bugs, cross-tenant leaks, lock-order deadlocks, API contract breaks with `pg-react`).
- **One pass only:** Never start an open-ended multi-round debate between reviewers.
- **No speculative cleanup:** Apply Clean Code rules only to changed lines and only when tied to a concrete maintenance or correctness consequence.
- **Never used for routine task dispatch** (use `opus-high` for task dispatch when `opus-routing: true`).
