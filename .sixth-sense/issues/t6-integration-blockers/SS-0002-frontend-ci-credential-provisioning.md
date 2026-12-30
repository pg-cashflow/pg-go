---
id: SS-0002
type: task
wave: 0
wave_slot: null
category: ci-cd
status: blocked
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: null
created_at: "2026-12-30T06:58:00Z"
updated_at: "2026-12-30T06:58:00Z"
---

# Provision scoped frontend repository credential for pg-react checkout in CI

## Problem and impact
The `Frontend Quality & Build Gate` job fails after ~5 seconds before checking out code because repository secret `GH_PAT` is not configured. Consequently, `npm ci`, `npm audit`, `lint`, `check:error-codes`, frontend unit tests, and `build` never execute on PRs or pushes to `div_dev`.

Note: commit `11a7385` on `origin/ci-maintenance` removes unsafe shell interpolation (`env: GH_PAT: ${{ secrets.GH_PAT }}`), but does **not** provision the credential or implement GitHub App installation token generation.

## Evidence
- `.github/workflows/ci.yml:18-22` (`Assert Frontend Repo Token Configured` checks `secrets.GH_PAT`).
- `.github/workflows/ci.yml:30-35` and `.github/workflows/deploy.yml:41-47` check out `pg-cashflow/pg-react` using `secrets.GH_PAT`.
- `gh secret list --repo pg-cashflow/pg-go` (read-only check, `2026-12-30`): only `NEON_API_KEY` is configured.
- GitHub Actions runs `52664098587` (`ad7a401`), `52683879990` (`8f93c2f`), and `52695185951` (`5052363`): `Frontend Quality & Build Gate` failed at `Assert PAT Configured`.
- Triage candidate: `TRIAGE-20261230-002` (direct owner-authorized capture).

## Acceptance criteria
- [ ] AC-01: A short-lived GitHub App installation token (preferred) or fine-grained PAT restricted strictly to `Contents: read` on `pg-cashflow/pg-react` is provisioned in repository secrets (never printed or committed).
- [ ] AC-02: Secret is passed only via YAML `env:` / `with:` mappings, never interpolated into shell `run:` source.
- [ ] AC-03: `Frontend Quality & Build Gate` checks out both `pg-go` and `pg-react` and passes all frontend checks on a real GitHub Actions run.
- [ ] AC-04: When the credential is absent, the job fails explicitly with a clear error message (fail-closed).

## Test plan
- `AC-01`..`AC-03` → GitHub Actions `Frontend Quality & Build Gate` job → trigger on CI-only PR / rerun on PR #3 after credential provisioning.
- `AC-04` → Missing-secret negative check → verified by runs `52664098587`, `52683879990`, and `52695185951`.

## Constraints
- Scope included: repository secret / GitHub App installation token configuration and corresponding workflow wiring on `ci-maintenance`.
- Scope excluded: T6 branch (`t6-remediation`), T7 (`650c0fd`), storing any secret in source code or logs.
- Database requirement: none.
- External side effects: GitHub repository/org secret or GitHub App configuration (requires separate human authorization).

## Decision history
- `2026-12-30`: Recorded as `blocked` pending org/repository owner provisioning of the `pg-react` read credential or approval of GitHub App token-generation flow.
