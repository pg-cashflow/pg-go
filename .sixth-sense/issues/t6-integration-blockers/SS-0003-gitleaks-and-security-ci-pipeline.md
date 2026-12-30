---
id: SS-0003
type: security
wave: 0
wave_slot: null
category: ci-cd
status: in_progress
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T06:58:00Z"
updated_at: "2026-12-30T16:05:00Z"
---

# Migrate Gitleaks to pinned official CLI and isolate security scanner jobs

## Problem and impact
On `origin/div_dev` (`ad7a401`), the `Security & Vulnerability Analysis` job fails in ~14 seconds because `gitleaks/gitleaks-action@v2` requires `GITLEAKS_LICENSE` for organization-owned repositories and does not receive it in `env:`. Because Gitleaks, Gosec, and Govulncheck run sequentially in one job, the Gitleaks failure skips Gosec and Govulncheck, hiding independent security findings and omitting `govulncheck-report.json`. Additionally, `gitleaks-action@v2` uses deprecated Node 20 runtime.

An unvalidated remediation commit `11a7385` exists on `origin/ci-maintenance` (pinned Gitleaks CLI `v8.30.1` + SHA-256 verification + split jobs + fail-closed aggregate gate), but it has **no PR**, **no `actionlint` run**, and **no GitHub Actions execution yet**.

## Evidence
- `.github/workflows/ci.yml:189-209`, `.github/workflows/deploy.yml:147-151`, `.github/workflows/static-analysis.yml:41-43` on `ad7a401`.
- GitHub Actions runs `52664098587`, `52683879990`, and `52695185951`: `Gitleaks Secret Scanner` failed with `missing gitleaks license`; `Gosec` and `Govulncheck` were skipped.
- Remote branch `origin/ci-maintenance` verified at `11a7385d56c090557537bb036b10d955ebf544bc` (`.github/actions/gitleaks-cli/action.yml`, `ci.yml`, `deploy.yml`, `static-analysis.yml`).
- Triage candidate: `TRIAGE-20261230-003` (direct owner-authorized capture).

## Acceptance criteria
- [x] AC-01: All workflows use pinned official Gitleaks CLI (`v8.30.1`) with SHA-256 checksum verification (`551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb`) and zero `gitleaks/gitleaks-action` references (verified locally in `.github/actions/gitleaks-cli/action.yml` and `git grep gitleaks/gitleaks-action -- .github/` on `goal/local-ci-tracker-verification`).
- [x] AC-02: Both JSON and SARIF reports are generated via separate invocations and uploaded even when secrets are detected (`if: always()`) (verified locally in `.github/actions/gitleaks-cli/action.yml:62-84`).
- [x] AC-03: `security-adr2-err-check`, `security-gitleaks`, `security-gosec`, and `security-govulncheck` execute as independent parallel jobs; aggregate `security` job fails unless every job result equals `success` (verified locally in `.github/workflows/ci.yml:280-299`).
- [ ] AC-04: `actionlint` passes cleanly on all modified workflow/action files (`actionlint` not installed in local Windows environment).
- [ ] AC-05: A separate CI-only PR executes all four scanners and uploads all reports on a real GitHub Actions run (including scheduled full-history scan decision recorded; requires live CI run after `goal/local-ci-tracker-verification` gosec fix).

## Test plan
- `AC-01`..`AC-03` → `git diff ad7a401..11a7385` + real GitHub Actions execution on CI-only PR.
- `AC-04` → `actionlint .github/actions/gitleaks-cli/action.yml .github/workflows/ci.yml .github/workflows/deploy.yml .github/workflows/static-analysis.yml`.
- `AC-05` → GitHub Actions PR run verifying Gitleaks, Gosec, and Govulncheck all run independently and upload artifacts.

## Constraints
- Scope included: `.github/actions/gitleaks-cli/action.yml` and `.github/workflows/{ci,deploy,static-analysis}.yml` on `ci-maintenance`.
- Scope excluded: T6 branch (`t6-remediation`), T7 (`650c0fd`), weakening or skipping any security scanner.
- Database requirement: none.
- External side effects: opening/merging the CI-only PR requires separate authorization.

## Decision history
- `2026-12-30`: Recorded as `ready` for source review, `actionlint`, and separate CI-only PR validation (remote ref `origin/ci-maintenance` confirmed at `11a7385`).
- `2026-12-30`: **Tracker reconciliation (`goal/local-ci-tracker-verification`):** Moved back from `t6-integration-blockers/_done/` to active `t6-integration-blockers/` (`status: in_progress`) because AC-04 (`actionlint`) and AC-05 (live CI run URL with all 4 scanners uploading artifacts) remain unchecked and unverified locally. AC-01..AC-03 verified directly against current repo files. Also replaced container `securego/gosec@v2.22.1` with pinned `github.com/securego/gosec/v2/cmd/gosec@v2.31.0` under `go.mod` toolchain in `ci.yml`, `deploy.yml`, and `static-analysis.yml`. Production remains **HOLD**.
