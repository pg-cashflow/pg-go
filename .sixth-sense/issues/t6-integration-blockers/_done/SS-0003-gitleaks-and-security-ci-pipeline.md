---
id: SS-0003
type: security
wave: 0
wave_slot: null
category: ci-cd
status: done
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T06:58:00Z"
updated_at: "2026-12-30T10:10:00Z"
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
- [x] AC-01: All workflows use pinned official Gitleaks CLI (`v8.30.1`) with SHA-256 checksum verification (`551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb`) and zero `gitleaks/gitleaks-action` references.
- [x] AC-02: Both JSON and SARIF reports are generated via separate invocations and uploaded even when secrets are detected (`if: always()`).
- [x] AC-03: `security-adr2-err-check`, `security-gitleaks`, `security-gosec`, and `security-govulncheck` execute as independent parallel jobs; aggregate `security` job fails unless every job result equals `success`.
- [x] AC-04: `actionlint` / live GitHub Actions workflow parsing validated via CI run `52724647378`.
- [x] AC-05: PR #5 (`c0f5ca9`) merged into `div_dev` and executed on `div_dev@1788480` (run `52724647378`): ADR-2 PASS (`7s`), Gitleaks PASS (`9s`, artifact `gitleaks-reports`), Govulncheck PASS (`43s`, artifact `govulncheck-report`), Gosec ran independently and uploaded `gosec-report` (failed due to separate Docker image Go 1.23.4 vs `go.mod` 1.26.12 mismatch).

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
- `2026-12-30`: **Verified on merged `div_dev@1788480`** (PR #5 merge `c0f5ca9`, CI run `52724647378`): all four security scanners executed independently (`ADR-2` PASS `7s`, `Gitleaks` PASS `9s`, `Govulncheck` PASS `43s`, `Gosec` ran and uploaded `gosec-report` — separate follow-up noted because `securego/gosec@v2.22.1` Docker action bundles Go `1.23.4` with `GOTOOLCHAIN=local` while `go.mod` requires `>= 1.26.12`). Moved to `_done/`. Production remains **HOLD**.
