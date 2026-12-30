---
id: SS-0004
type: security
wave: 0
wave_slot: null
category: governance
status: ready
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T06:58:00Z"
updated_at: "2026-12-30T06:59:30Z"
---

# Enable branch protection and required status checks on origin/div_dev

## Problem and impact
GitHub currently reports **no branch protection or required status checks** enabled on `origin/div_dev`. A maintainer can merge PR #3 (or any other PR) even while the Go test suite, frontend build, and security scanning gates are failing. Release safety currently relies on voluntary process discipline rather than enforced repository controls.

## Evidence
- GitHub branch-protection audit reported `2026-12-30`: `origin/div_dev` (`ad7a401`) has protection disabled and no required status checks.
- PR #3 (`https://github.com/pg-cashflow/pg-go/pull/3`) is currently `OPEN` and mergeable despite three failing CI checks in run `52695185951`.
- Triage candidate: `TRIAGE-20261230-004` (direct owner-authorized capture).

## Acceptance criteria
- [ ] AC-01: Branch protection (or repository ruleset) is enabled on `div_dev` requiring pull requests before merging (no direct pushes).
- [ ] AC-02: Required status checks explicitly include `Unit & Integration Tests (Race Detector & Coverage)`, `Frontend Quality & Build Gate`, and `Security & Vulnerability Analysis` (aggregate gate).
- [ ] AC-03: Force-pushes and branch deletions are blocked on `div_dev`.
- [ ] AC-04: Screenshot or `gh api` read-only JSON output confirms the active protection rule.

## Test plan
- `AC-01`..`AC-04` → `gh api repos/pg-cashflow/pg-go/branches/div_dev/protection` (or `/rulesets`) verifying enabled required checks and PR requirement.

## Constraints
- Scope included: GitHub repository branch-protection / ruleset configuration for `div_dev`.
- Scope excluded: changing branch protection after merging unverified PRs; modifying application code.
- Database requirement: none.
- External side effects: GitHub repository administration change (requires explicit org/repo admin authorization).
- Sequencing note: basic PR requirement, force-push blocking, and branch-deletion blocking can be enabled immediately upon admin approval. Only enforcement of specific required status-check names should wait until `SS-0001`, `SS-0002`, and `SS-0003` stabilize those checks.

## Decision history
- `2026-12-30`: Recorded as `blocked` on `SS-0001`, `SS-0002`, and `SS-0003` so required checks represent functioning green gates before enforcement.
- `2026-12-30`: Corrected artificial dependency edges: set `blocked_by: []` and `status: ready` because basic branch protection policy (PR requirement, no force-push, no delete) does not depend on CI fixes; required-check enforcement remains a sequencing note.
