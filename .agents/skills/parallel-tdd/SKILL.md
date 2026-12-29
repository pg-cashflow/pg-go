---
name: parallel-tdd
description: Bounded Antigravity subagent orchestration for independent TDD slices using Windows Git worktrees, atomic local claims, PostgreSQL isolation, and local-only integration.
---

# Parallel TDD (pg-go / Antigravity / Windows)

## Purpose and authority

Use Parallel TDD only after a feature/spec is clear and Triage has identified independent, testable slices. It coordinates work; it does not relax engineering controls.

Authority order:

1. `AGENTS.md` and the applicable project contract.
2. Sixth Sense mandatory gates: `diagnosing-bugs` where needed, vertical-slice TDD, backend discipline, `verification-before-completion`, Dylan Dog, and the configured Opus second opinion.
3. This orchestration skill and the issue's acceptance criteria.
4. Individual agent instructions.

A subagent may not override a higher-level rule. If `invoke_subagent` is unavailable, work serially; do not invent a parallel execution mechanism. Apply the `using-sixth-sense` Subagent-Stop Guard: workers do not spawn nested agents.

## Invocation prerequisites

Before dispatch, require:

- An accepted feature PRD/spec and one or more accepted issues under `.sixth-sense/issues/<feature-slug>/`.
- Every issue has the exact 13-field schema defined by `to-issues`.
- Observable acceptance criteria map to named tests and pass conditions.
- `blocked_by` dependencies are valid and acyclic.
- File ownership and write boundaries do not overlap.
- Each task defines its test commands, required environment, stop conditions, and expected evidence.
- The requested `mode` is explicit (`AFK` or `HITL`), and AFK is authorized by the user or an already-approved task specification. An agent cannot upgrade HITL to AFK.

Do not parallelize merely because several files exist. Keep tightly coupled code, shared migrations, lock-order changes, and overlapping authorization boundaries serial unless a real ownership seam exists.

## AFK and HITL

- **AFK:** Execute only the pre-approved issue scope. Stop on ambiguous acceptance criteria, a new security/privacy/financial policy choice, a destructive action, unapproved external side effect, missing test infrastructure, resource-limit breach, failed mandatory gate, or exhausted coverage rounds.
- **HITL:** Pause at the decision boundary and request the missing user decision. Do not keep working around it.
- Neither mode authorizes `git push`, remote PR creation, deployment, production data access, or bypassing Sixth Sense gates.

## Concurrency and resource limits

- Default `--max 2` active workers.
- Hard cap: `--max 3`. Reject any value above 3. Lower values are valid.
- Count active claims across the shared Git worktree family, not only the current agent's working directory. `claim-lock.ps1 -Action Acquire -MaxWorkers $Max` atomically enforces the cap under a shared `FileShare.None` capacity gate; preflight is a second fail-closed check, not the lock that enforces capacity.
- Do not start another worker while the cap is reached or claim metadata is malformed/ambiguous.
- Limit simultaneous Go builds and database processes. More workers consume CPU, RAM, file handles, and PostgreSQL connections; agent count is not free throughput.
- If memory pressure, CPU saturation, connection exhaustion, or test flakiness increases, reduce concurrency or run serially. Do not invent machine capacity thresholds; derive them from observed resource limits.

## Worktree and branch topology

Use Git worktrees. Do not let multiple agents share one checkout.

```text
.worktrees/<feature-slug>/
├── integration/                 # branch: feature/<feature-slug>
├── <agent-a>/                   # branch: agent/<feature-slug>/<agent-a>
└── <agent-b>/                   # branch: agent/<feature-slug>/<agent-b>
```

The user's original checkout remains untouched. The integration worktree owns the local feature branch. Worker branches contain only their assigned issue slices. All paths below `.worktrees/` are disposable and gitignored.

Use PowerShell 5.1 commands. Example setup from the repository root:

```powershell
$feature = 'auth-retry-guard'
New-Item -ItemType Directory -Force -Path (Join-Path '.worktrees' $feature) | Out-Null
$base = git branch --show-current
if ([string]::IsNullOrWhiteSpace($base)) { throw 'Detached HEAD: choose an approved base branch first.' }
git worktree add -b "feature/$feature" ".worktrees/$feature/integration" $base
git worktree add -b "agent/$feature/agent-a" ".worktrees/$feature/agent-a" "feature/$feature"
git worktree add -b "agent/$feature/agent-b" ".worktrees/$feature/agent-b" "feature/$feature"
```

Create worker branches from the approved integration branch. If a worker needs a newer integration commit, stop that worker and rebase/refresh it through the orchestrator; do not independently merge another worker's branch.

## Atomic issue ownership

Before editing an issue, acquire its lock using the PowerShell 5.1 helper:

```powershell
$claim = .\.agents\skills\parallel-tdd\scripts\claim-lock.ps1 `
  -Action Acquire -IssueId 'SS-0001' -AgentId 'agent-a' -MaxWorkers 2 | ConvertFrom-Json
$claimToken = $claim.ownership_token
```

The helper returns normally to the invoking PowerShell host (it does not call `exit`). Errors are terminating errors for that invocation. It uses `.NET FileMode.CreateNew` for issue claims and a shared `FileShare.None` capacity gate to serialize the active-claim count with claim creation. It rejects unreadable claim metadata and acquisitions beyond `-MaxWorkers` (1–3; default 2). The persistent empty gate file is ignored by Git. It stores issue locks under the main worktree's `.sixth-sense/work/claims/` directory. It resolves the Git common directory so linked worktrees share one lock namespace. It writes only a hash of the ownership token into the lock file and emits the token once; retain it for release. `claim_process_pid` records the acquiring PowerShell host PID for diagnostics only; agents may share a host PID, so never use it alone to declare a lock stale.

Release only the claim owned by the same agent execution:

```powershell
.\.agents\skills\parallel-tdd\scripts\claim-lock.ps1 `
  -Action Release -IssueId 'SS-0001' -AgentId 'agent-a' -OwnershipToken $claimToken
```

Rules:

- Exactly one acquire succeeds for a given issue ID. Both `claim-lock.ps1` and `preflight.ps1` enforce the canonical case-sensitive `^SS-[0-9]{4}$` issue ID format before touching shared claim state, preventing non-canonical aliases (such as `SS-1` or `ss-0001`) from creating separate lock files for the same logical issue.
- A conflicting or malformed lock fails closed. Do not auto-delete stale locks.
- Release requires the exact ownership token and matching agent ID.
- Lost tokens or suspected stale locks require HITL recovery: confirm the worker is stopped, preserve the old lock as evidence, and record the recovery decision before clearing it manually.
- A `claimed_by` YAML value is not a lock and must not be used as a concurrency primitive.
- These locks coordinate worktrees sharing one local Git common directory. They are not distributed locks across separate clones or machines.

Run preflight before executing a worker slice:

```powershell
.\.agents\skills\parallel-tdd\scripts\preflight.ps1 `
  -Role Worker -TestKind Unit -FeatureSlug 'auth-retry-guard' `
  -AgentId 'agent-a' -IssueId 'SS-0001' -Max 2
```

For a worker that must run live PostgreSQL integration tests concurrently, first set the exact disposable target and required DB guard, then acquire its claim. Both helpers read the target only from the process `TEST_DATABASE_URL` environment variable; do not pass credentials as script arguments or command-line switches:

```powershell
$env:TEST_DATABASE_URL = 'postgres://.../pg_test'
$env:REQUIRE_DB = '1'
$claim = .\.agents\skills\parallel-tdd\scripts\claim-lock.ps1 `
  -Action Acquire -IssueId 'SS-0001' -AgentId 'agent-a' `
  -TestScope Integration -MaxWorkers 2 | ConvertFrom-Json
$claimToken = $claim.ownership_token
.\.agents\skills\parallel-tdd\scripts\preflight.ps1 `
  -Role Worker -TestKind Integration -IsolatedDb `
  -FeatureSlug 'auth-retry-guard' -AgentId 'agent-a' -IssueId 'SS-0001' `
  -Max 2
```

The isolated target must be a distinct PostgreSQL host/port/database identity per concurrent integration worker. The helpers normalize `localhost`, `127.0.0.1`, and `::1` to one loopback identity; for non-loopback targets, use the same canonical host name for the same PostgreSQL endpoint because DNS aliases are not resolved by the local collision check. The claim and preflight helpers read the same process `TEST_DATABASE_URL` value and store only a SHA-256 fingerprint, never the URL or credentials; environment-only selection also avoids exposing DB credentials in child-process command lines. The database name must satisfy `internal/testutil`'s default allowlist (`pg_test`, `pg_cashflow_test`) or the explicit `TEST_DATABASE_ALLOWLIST`. The Go test guard remains authoritative: PostgreSQL 17+, explicit `TEST_DATABASE_URL`, loopback by default, and `ALLOW_REMOTE_TEST_DB=1` only for a separately approved disposable remote test target. Never fall back to `DATABASE_URL`.

### PostgreSQL isolation rule

Two allowed patterns exist:

1. **Default:** workers run unit and targeted tests only. Release worker claims, merge the completed wave, then run `REQUIRE_DB=1` integration tests serially in the integration worktree.
2. **Explicit parallel integration:** every integration worker uses a different verified `TEST_DATABASE_URL` identity and an Integration-scoped claim. Shared test databases are prohibited. A distinct URL string pointing to the same host, port, and database is not isolation.

The integration-worktree preflight refuses `REQUIRE_DB=1` execution while any worker claim remains. This prevents migration, truncation, fixture cleanup, or lock tests from racing another writer. Run the Windows helper contention/ownership tests with `powershell.exe -NoProfile -ExecutionPolicy Bypass -File .agents/skills/parallel-tdd/scripts/test-helpers.ps1`; the script deliberately requires Windows PowerShell 5.1.

## Antigravity dispatch contract

Use `invoke_subagent` with a bounded assignment. Consult `.sixth-sense/model-preferences.md` for the supported `Model` tier; do not assume a Claude model name or invoke a model that the runtime does not expose.

Each worker assignment must contain:

- Feature PRD/spec path and issue ID.
- Exact acceptance criteria and named test mapping.
- Exclusive file ownership list and forbidden paths.
- Branch and worktree path.
- Required skill references and `AGENTS.md` authority.
- Test commands and database mode (`Unit` or isolated Integration).
- `mode`, stop conditions, and evidence paths.
- Explicit instruction: no nested agents, no push, no PR, no deployment, no edits outside assigned files.

Workers implement one vertical slice at a time using RED → GREEN → REFACTOR. They commit only their own completed slice to their worker branch when the issue contract calls for a commit. They do not merge branches or edit another issue's files.

If Antigravity dispatch or a worker fails, record the failure and continue only when the remaining dependency graph is safe. Never report an unstarted or unavailable subagent as completed.

## Progress events: append-only, no polling

Write progress to:

```text
.sixth-sense/work/<feature-slug>/.tdd-progress.jsonl
```

Each line is one independent JSON object with at least:

```json
{"timestamp_utc":"2026-12-29T08:00:00Z","run_id":"run-20261229-auth-retry-guard","event":"agent_dispatched","feature":"auth-retry-guard","wave":1,"issue_id":"SS-0001","agent_id":"agent-a","branch":"agent/auth-retry-guard/agent-a","worktree":".worktrees/auth-retry-guard/agent-a","status":"started","evidence":[]}
```

Use append-only events such as `run_started`, `agent_dispatched`, `agent_heartbeat`, `claim_acquired`, `test_red`, `test_green`, `coverage_round`, `agent_completed`, `claim_released`, `wave_merged`, `blocked`, and `run_stopped`. An `agent_heartbeat` is emitted on meaningful progress reports, never by a timer loop.

- Never rewrite or truncate the JSONL file. One writer per process; append one complete line per event.
- Record timestamps in UTC and use stable issue/run/agent identifiers.
- Do not record secrets, tokens, database URLs, raw payment data, or unnecessary PII.
- Emit progress at meaningful milestones and on stop/failure, not on a timer.
- Do not poll the JSONL file or run a sleep loop waiting for progress. Use Antigravity invocation completion/notification as the synchronization signal; read the log at wave boundaries and closeout.

## Wave execution and integration

1. Build a dependency DAG from `blocked_by`. A wave contains only ready issues with disjoint file ownership.
2. Acquire each issue lock before dispatch. Enforce the `--max` cap.
3. Dispatch bounded Antigravity subagents. Keep unit/targeted tests within worker worktrees.
4. Collect each worker's changed-file list, commits, RED/GREEN evidence, test output, and remaining risks.
5. Reject scope drift, unowned files, missing tests, missing evidence, shared-database execution, or a claim mismatch.
6. Release claims only after the worker has stopped and its evidence is captured.
7. Merge completed worker branches into `feature/<feature-slug>` in the integration worktree using `git merge --no-ff`. Resolve conflicts centrally; do not silently prefer one side.
8. Run integration tests serially after the wave merge, unless all concurrent writers use distinct isolated databases as defined above.
9. Recompute readiness before starting the next wave. A blocked dependency blocks all descendants.

Never merge a worker branch directly into `dev`, `main`, or another release branch.

### HITL-reachability partial runs

An open `HITL` issue does not need to block unrelated `AFK` slices. Before dispatching a wave, partition open issues under `.sixth-sense/issues/<feature-slug>/` using transitive `blocked_by` reachability:

- **`runnable`:** `AFK`, `status: ready` issues whose transitive `blocked_by` closure contains no open `HITL` issue and no unresolved external/triage blocker.
- **`deferred`:** every open `HITL` issue, every issue transitively blocked by one, and any candidate still in `.sixth-sense/triage/inbox/` or missing `status: ready`.

Rules:

- Run only `runnable` slices. When zero `runnable` slices remain and only `deferred` slices are left, stop the wave loop cleanly as **partial-complete** (not a failure).
- Keep the parent PRD/spec open when any slice is `deferred`. Record the gating `HITL` issue IDs, deferred slice IDs, and uncovered acceptance criteria in `integration-summary.md` so a later run resumes cleanly once the gate moves to `_done/`.
- Refuse up front only when `runnable` is empty at the start (every slice is deferred behind an open `HITL` gate or still unready).
- Partial runs remain strictly local-only (`--no-ship`); they never authorize pushing, creating a PR, or closing the parent PRD prematurely.

## Acceptance-criteria coverage loop (maximum 3 rounds)

This is not a generic “raise line coverage until green” loop. It closes missing behavioral proof for the issue's acceptance criteria.

For each issue, maintain an AC-to-test map:

| AC | Behavioral test | Exact command | Evidence | Status |
|---|---|---|---|---|
| `AC-01` | `Test...` | `go test ...` | test log/profile | pass / gap |

Run no more than three coverage rounds:

1. Find acceptance criteria without an executed behavioral test or required evidence.
2. Create the narrowest missing RED test and assign it to the owning agent.
3. Implement the minimum behavior, verify GREEN, and record the exact command/output.
4. Recheck the AC map and repo coverage gates.

Use the existing repository tools where applicable:

```powershell
go test -race -v -coverprofile=coverage.out ./... -timeout 10m | Tee-Object -FilePath test_output.log
go run ./scripts/audit_skips.go test_output.log
go run ./scripts/check-coverage.go -profile=coverage.out -require-all
```

`audit_skips.go` requires verbose test output. `check-coverage.go` enforces the configured package regression floors; it does not prove that every acceptance criterion is tested. AC-to-test mapping is a separate required check.

After round 3, any uncovered AC, skipped required test, missing profile package, or failed gate means `BLOCKED`. Do not waive the gap, mark the issue done, or claim coverage closure.

## Review and remediation boundary

The Code Review skill remains strictly read-only. It never edits, stages, commits, reverts, or invokes remediation inside the review pass.

Dylan Dog triage/hunter and the configured Opus second opinion remain mandatory as defined by `requesting-code-review`. Review findings with confidence at least 80 may be converted into a separate bounded TDD remediation issue only when the remediation is already inside an approved scope and mode. Otherwise stop for HITL approval. Confidence is not authorization. Re-run the read-only review after remediation.

## Shipping boundary: local only (`--no-ship`)

`--no-ship` is a workflow invocation flag, not a Go or Git command-line option. It is the default for every Parallel TDD run.

- Local worker commits and `--no-ff` merges into `feature/<feature-slug>` are allowed when the issue workflow requires them.
- Do not `git push`.
- Do not run `gh pr create` or create a remote PR.
- Do not merge the feature branch into `dev`, `main`, or a release branch.
- Do not deploy, alter production infrastructure, or change the production `HOLD` status.
- Stop after local integration, mandatory verification, read-only review, and the evidence summary.

Write the integration summary and nine-row closeout evidence under:

```text
.sixth-sense/work/<feature-slug>/integration-summary.md
.sixth-sense/work/<feature-slug>/verification-results.md
.sixth-sense/work/<feature-slug>/review-findings.md
.sixth-sense/work/<feature-slug>/wave-history.md
```

Use `.agents/skills/verification-before-completion/SKILL.md` as the authoritative nine-row format. State unavailable checks honestly. Production remains `HOLD` unless separately authorized.

## Stop conditions

Stop the affected wave and preserve evidence when any of these occur:

- Duplicate or malformed claim, lost ownership token, or unexpected worktree/branch.
- Overlapping file ownership or unapproved scope change.
- Dependency cycle or blocked predecessor.
- Unit tests unexpectedly see `TEST_DATABASE_URL`, or integration tests lack `REQUIRE_DB=1` and verified isolation.
- Two integration claims target the same database identity.
- Migration/test cleanup overlaps another writer.
- Agent failure, missing RED/GREEN evidence, skipped required tests, failed gate, or coverage loop exceeds three rounds.
- A review finding requires policy judgment or falls outside approved scope.
- Resource pressure makes concurrent execution unsafe.

Do not auto-delete stale locks or auto-revert another agent's uncommitted work. Use HITL recovery, record the action, and rerun the affected verification.

### Structured halt RCA

When a stop condition halts a wave, append a `run_stopped` event to `.tdd-progress.jsonl` and record a concise RCA in `.sixth-sense/work/<feature-slug>/integration-summary.md`:

- **Common header:** halt cause, last clean `feature/<feature-slug>` commit SHA, merged issue IDs, and any in-flight worker IDs with their final state.
- **Agent failure:** issue ID, worker branch/worktree, failure category (`escalation` / `tool_error` / `tdd_failed` / `unknown`), last commit SHA, and next inspection step.
- **Unresolvable merge conflict:** source issue/branch vs. last merged issue, conflicted files, **conflict classification** (`same-wave overlap` — indicates mis-sliced ownership; `cross-wave drift` — downstream slice collided with an earlier wave; or `unknown`), `blocked_by` declarations of both slices, and why auto-resolution stopped. Leave the merge conflicted in the integration worktree for human inspection; do not abort it automatically.
- **Zero progress (no runnable slices, not partial-complete):** remaining un-attempted issue IDs, each unresolved `blocked_by` reference, and classification (`cycle`, `external_open`, or `unresolvable`).
- **Coverage-round exhaustion:** round counter (cap 3), remaining uncovered `AC-NN` IDs, last failing command/evidence path, and status `BLOCKED`.

Label deterministic Git/test facts separately from any hypothesis about root cause.

### Safe stale-worktree cleanup

Before a new run (or during manual closeout) in PowerShell 5.1, clean up completed worker worktrees only when every safety check passes:

1. Confirm the mapped issue file is archived under `.sixth-sense/issues/<feature-slug>/_done/` (never remove a worktree for an open issue).
2. Confirm `git -C .worktrees/<feature-slug>/<agent-dir> status --porcelain` is empty (skip worktrees with uncommitted changes).
3. Remove the worktree without `--force`: `git worktree remove ".worktrees/<feature-slug>/<agent-dir>"`.
4. Delete the worker branch without `-D`: `git branch -d "agent/<feature-slug>/<agent-dir>"` (if Git refuses because it is unmerged, skip and report it).
5. Never auto-delete `.sixth-sense/work/claims/*.lock.json` files during cleanup; suspected stale locks require HITL recovery.

Report counts for `cleaned`, `skipped (open issue)`, `skipped (dirty tree)`, and `skipped (unmerged branch)`. Do not fail the run on skips.

## Completion checklist

- [ ] Issue scope, mode, parent PRD, acceptance criteria, and dependencies validated.
- [ ] Worker count never exceeded the configured maximum or hard cap 3.
- [ ] Every worker used an isolated worktree and exclusive file ownership.
- [ ] Atomic claims acquired and released by the rightful owner.
- [ ] No progress polling or nested subagents occurred.
- [ ] PostgreSQL test writers used serialization or distinct verified database identities.
- [ ] AC-to-test coverage closed within at most three rounds.
- [ ] Waves merged only into the local `feature/<feature-slug>` branch using `--no-ff`.
- [ ] Nine-row verification and read-only Dylan Dog + Opus review completed or explicitly marked unavailable.
- [ ] Integration summary and evidence files written.
- [ ] No push, remote PR, release-branch merge, or deployment occurred; production remains `HOLD`.
