---
name: requesting-code-review
description: Structured two-pass adversarial code review workflow using Dylan Dog (triage + hunter) plus Opus second opinion (enabled by default in .sixth-sense/model-preferences.md).
---

# Requesting Code Review

## When Mandatory

Aligned with the PG Cashflow Definition of DONE in `.agents/skills/verification-before-completion/SKILL.md`:

- **Bugfixes and debugging** — including single-file bugfixes (small-diff fast path skips triage, not review).
- **Features, refactors, and migrations** (schema, API/contract, data, or dependency).
- **Security, payment, database, and API changes.**
- **Cross-repository changes** (`pg-go` ↔ `pg-react/`).
- **Authoritative specs, contracts, ADRs, CI/coverage gates, deployment rules, or governance/workflow policies** (`CONTRACT.md`, `AGENTS.md`, `.ux-profile.md`, `web/README.md`, `.github/workflows/**`, `scripts/check-coverage.go`, `scripts/audit_skips.go`, `Makefile`, `.gosec.json`, `.agents/skills/**`, `.sixth-sense/*`).
- **Before merging or after each task** in `specifying-and-implementing`'s Heavy Workflow.
- Passing `go vet`, tests, or build is **necessary, not sufficient** — none substitute for review.

## Procedure

### 1. Check Git State & Diff Range

```powershell
git rev-parse --is-inside-work-tree
```

- If inside a git repo, first check `git status --short`:
  - **Committed diff:** detect default branch via `refs/remotes/origin/HEAD` (do not hardcode `main`):
    ```powershell
    $defaultRef = git symbolic-ref --short refs/remotes/origin/HEAD 2>$null
    $base = if ($defaultRef) { git merge-base HEAD $defaultRef } else { git rev-parse HEAD~1 }
    $head = git rev-parse HEAD
    ```
  - **Staged, unstaged, or untracked changes present:** include `git diff --cached`, `git diff`, and every untracked file (or run **Snapshot / working-tree mode** against the full list of modified/created files) so uncommitted work is never skipped.
- If no git repo exists, use **Snapshot mode** (review the exact list of created/modified files directly; state explicitly that triage was skipped).

### 2. Read Learnings Ledger

Check `.sixth-sense/learnings.jsonl` for pitfalls matching files/packages in the diff. Include relevant entries in `{PLAN_OR_REQUIREMENTS}`.

### 3. Dispatch Dylan Dog (Hunting Mode)

Load `.agents/skills/dylan-dog/SKILL.md` and run Hunting mode with:
- `{DESCRIPTION}`: concise summary of what changed.
- `{PLAN_OR_REQUIREMENTS}`: `.sixth-sense/spec.md` (if active) + relevant `CONTRACT.md`/learnings rules.
- `{BASE_SHA}` / `{HEAD_SHA}` (or `{FILE_LIST}` in snapshot mode).

For diffs touching 1 file or ~<150 changed lines, skip triage and go straight to `dylan-dog-hunter`. Otherwise run `dylan-dog-triage` first and send only `deep`-flagged hunks to `dylan-dog-hunter`.

### 4. Opus Second Opinion (Default: ON)

Read `references/opus-second-opinion.md` and `.sixth-sense/model-preferences.md`. Because `opus-review: true` is the PG Cashflow default, run an independent second-opinion pass after Dylan Dog finishes, passing the diff summary, `{PLAN_OR_REQUIREMENTS}`, and Dylan Dog's findings as `{PRIOR_REVIEW}`. Merge findings into the **same 3-axis report** (`Issues` with `CONFIRMED`/`PLAUSIBLE`, `Spec Conformance`, `Scope`) — never collapse Spec Conformance or Scope findings into `Issues`.

### 5. Act on Feedback

1. **Read** completely before reacting.
2. **Restate** the requirement technically.
3. **Verify** against codebase reality (check actual Go/PG/JS semantics).
4. **Evaluate** whether it applies here; push back with technical evidence if wrong.
5. **Fix** one item at a time with tests: Critical immediately, Important before proceeding, Minor noted for later.

Avoid performative phrases ("You're absolutely right!", "Great point!"). Just verify, fix, or push back with evidence.

### 6. Learnings Ledger

If review surfaces a non-obvious, reusable pitfall, append it to `.sixth-sense/learnings.jsonl` with `"discovered_by": "requesting-code-review"`.
