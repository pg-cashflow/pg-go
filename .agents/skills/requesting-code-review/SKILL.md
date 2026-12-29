---
name: requesting-code-review
description: Read-only pre-PR review using Dylan Dog's two-pass triage and hunter workflow plus the configured Opus second opinion; applies Clean Code, evidence, confidence, and pg-go governance filters.
---

# Requesting Code Review

## Contract

**This skill is strictly read-only.** Review discovers, verifies, and reports issues. It never edits files, stages changes, commits, reverts, or runs an autonomous remediation loop. A confidence score is not permission to change code.

Wait for explicit user approval before any remediation unless the finding is already inside a narrowly defined, pre-approved AFK issue scope. Even then, remediation must run as a separate TDD task after this review has ended; it never runs inside the review pass. Findings with confidence at least 80 may be handed to `parallel-tdd` as candidates only when scope, acceptance criteria, and test environment are already authorized. Otherwise stop for HITL approval. Confidence is evidence, not authorization.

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

### 1. Establish the exact review surface

```powershell
git rev-parse --is-inside-work-tree
```

- If inside a git repo, first inspect `git status --short`.
- **Committed diff:** detect the default branch; do not hardcode `main`:
  ```powershell
  $defaultRef = git symbolic-ref --short refs/remotes/origin/HEAD 2>$null
  $base = if ($defaultRef) { git merge-base HEAD $defaultRef } else { git rev-parse HEAD~1 }
  $head = git rev-parse HEAD
  ```
- **Staged, unstaged, or untracked changes:** include `git diff --cached`, `git diff`, and every untracked file (or run Snapshot / working-tree mode against the full changed-file list). Never skip uncommitted work.
- If no git repo exists, use **Snapshot mode** over the exact created/modified file list and state that triage and history checks were unavailable.
- Read root `AGENTS.md` and any applicable project-local skill/contract rules. `AGENTS.md` is the project instruction authority; do not assume `CLAUDE.md` or Claude-specific command files exist. Do not invent project conventions when no rule exists.

### 2. Read project evidence

- Check `.sixth-sense/learnings.jsonl` for pitfalls matching changed files/packages. Include relevant entries in `{PLAN_OR_REQUIREMENTS}`.
- Read `.sixth-sense/spec.md` when active, plus relevant `CONTRACT.md` sections and ADR/domain context from `.sixth-sense/CONTEXT.md`.
- Note the requested behavior and intentional functionality changes before calling anything a bug.

### 3. Run Dylan Dog's primary two-pass review

Load `.agents/skills/dylan-dog/SKILL.md` and run Hunting mode with:

- `{DESCRIPTION}`: concise summary of what changed.
- `{PLAN_OR_REQUIREMENTS}`: active spec + relevant contract, ADR, and learnings rules.
- `{BASE_SHA}` / `{HEAD_SHA}` (or `{FILE_LIST}` in snapshot mode).

Dylan Dog remains the primary review mechanism:

1. **Triage:** for diffs touching more than one file and roughly 150 changed lines or more, run `agents/dylan-dog-triage.md` first. Small diffs may skip triage, never the hunter.
2. **Hunter:** run `agents/dylan-dog-hunter.md` on `deep` hunks only after triage; on the small-diff fast path, inspect the entire diff with the full checklist.
3. Preserve the separate **Issues**, **Spec Conformance**, and **Scope** report axes.

The primary review must apply the Clean Code lens in `dylan-dog/checklist.md` to changed lines, not perform unrelated repository cleanup.

### 4. Apply the evidence and false-positive filters

Before presenting a finding:

- **Verify branch ownership:** use `git blame` on the relevant changed lines and inspect focused `git log` history when needed. Do not report a pre-existing defect as introduced by this diff. If history is unavailable (snapshot/archive), state that limitation and do not claim the finding is newly introduced without other evidence.
- **Verify project conventions:** search existing code, `AGENTS.md`, and applicable project-local skills before suggesting a style or structural change.
- **Trust enforcement layers:** do not add defensive checks for states already made impossible by a DB constraint, type system, or boundary-validation layer.
- **Do not flag:** issues CI deterministically catches (formatting, import order, type/lint/build failures, or failing tests); pedantic preferences not codified in project rules; intentional behavior changes as bugs; generic quality wishes; or issues already silenced by an explicit escape hatch unless the changed code invalidates that decision.
- **Behavior/test parity:** when changed logic changes observable behavior and the diff adds no test for that behavior, identify the missing behavior test. Do not demand tests for pure documentation or comment edits.
- **Scope:** call out unrelated changes bundled into the diff.
- **Environment files:** always call out modified dotenv/environment files (`.env`, `.env.local`, `.env.production`, and similar). Never reproduce secret values in the report. Distinguish a safe template such as `.env.example` from a secret-bearing file; still note the template change, but do not mislabel it as a secret leak without evidence.

### 5. Score confidence and filter noise

Score every candidate finding **0–100 confidence**, separately from severity:

- **0–25:** pre-existing, unsupported, contradicted, or fails light scrutiny.
- **26–59:** plausible but not sufficiently evidenced, or too immaterial to report.
- **60–79:** supported by changed-line evidence and a credible trigger.
- **80–100:** directly verified, reproducible, or a clear violation with a concrete trigger.

Drop every finding below **60**. Keep confidence and severity distinct. A Critical issue can still be low-confidence; do not inflate confidence to make it sound important.

### 6. Optional six-lens parallel scan for large or high-risk diffs

Keep the default pipeline lean: Dylan Dog triage → hunter → Opus. Add the six-lens scan only when the diff is substantial or cross-cutting, or touches high-risk security, authentication, financial, concurrency, migration, or externally visible contract behavior. Do not run it for every review.

When activated, dispatch all six read-only lenses concurrently using `invoke_subagent` in one dispatch batch, respecting `using-sixth-sense/SKILL.md`'s Subagent-Stop Guard (never spawn nested subagents) and `.sixth-sense/model-preferences.md` tiering (`flash_lite` / `flash` for shallow or lookup lenses, `inherit` for deeper reasoning; never `pro`, which is reserved for the Opus second opinion). Give every lens the same exact diff/file scope, its single assigned job, the relevant project instructions, and the read-only constraint:

1. **Instruction compliance:** `AGENTS.md`, `CONTRACT.md`, `.ux-profile.md`, and applicable project-local skills.
2. **Shallow bug scan:** diff only; obvious bugs in changed code, no nitpicks.
3. **Git history:** `git blame` / focused `git log`; identify behavior or rationale the diff may break.
4. **Prior PR feedback:** use `gh pr list --search` to locate prior PRs relevant to the feature or issue, then inspect matching file history and review comments with `gh` only when this is a GitHub repo and the CLI/auth are available. Otherwise mark unavailable; do not fabricate results.
5. **Inline comments:** check whether changed code contradicts comments or documented invariants in the modified files.
6. **Spec alignment:** locate the originating spec/contract (`.sixth-sense/spec.md` when active, relevant `CONTRACT.md` / `.sixth-sense/CONTEXT.md` invariants, commit issue references, explicit user-supplied spec, and matching `docs/specs/` material). Report missing/partial requirements, unrequested behavior, and implementation that conflicts with the spec. If none exists, state `No spec available — skipped`.

Each lens returns only candidate issues with `file:line`, evidence, and a concise reason; the spec lens also quotes the relevant requirement and its location. **Ordering and verification:** run the optional six-lens scan either *before* `dylan-dog-hunter` (so Hunter verifies its candidate list during Pass 2) or route its candidates through a bounded `dylan-dog-hunter` verification pass before Step 7 so raw subagent findings never bypass Dylan Dog verification or the normal false-positive and confidence filters. If parallel subagents are unavailable, do not pretend they ran; either skip the optional scan with that limitation or perform only the useful checks directly.

### 7. Opus Second Opinion (Default: ON)

Read `references/opus-second-opinion.md` and `.sixth-sense/model-preferences.md`. Because `opus-review: true` is the PG Cashflow default, run one independent second-opinion pass after Dylan Dog (including verification of any optional-lens candidates) finishes. Pass the diff summary, `{PLAN_OR_REQUIREMENTS}`, and Dylan Dog's verified findings as `{PRIOR_REVIEW}`.

Opus must look for missed issues rather than rubber-stamp the primary review. It must remain read-only and apply the same Do-Not-Flag filter and confidence threshold. Merge supported findings into the **same 3-axis report** (`Issues`, `Spec Conformance`, `Scope`) — never collapse Spec Conformance or Scope into Issues.

### 8. Report and wait for approval

Present only findings with confidence ≥60. Each issue includes:

- `file:line`
- severity (Critical / Important / Minor)
- confidence (0–100)
- concrete trigger or violated requirement
- why it matters to the user, data, security, or SLA
- `CONFIRMED` or `PLAUSIBLE` verdict

Keep **Spec Conformance** and **Scope** as separate report sections. State skipped/unavailable checks plainly. End with a review verdict: `Ready to merge`, `With fixes`, or `Not ready`.

Do not fix findings during this skill. For findings outside an explicitly pre-approved AFK issue scope, ask which findings the user approves for a separate implementation task. For findings already within an approved AFK scope, hand them off only after this read-only review has ended and only as a separate bounded TDD task. Never infer approval from severity, confidence, or a passing test suite.

## Learnings Ledger

If review surfaces a non-obvious, reusable pitfall, append it to `.sixth-sense/learnings.jsonl` with `"discovered_by": "requesting-code-review"` only when the user has authorized that ledger update. Otherwise include the proposed learning in the report without editing the file.
