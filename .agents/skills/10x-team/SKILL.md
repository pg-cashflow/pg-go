---
name: 10x-team
description: Project-level engineering team orchestrator for strategy, product, architecture, planning, specialist decisions, ADR coordination, and operational readiness; delegates implementation and verification to Sixth Sense.
---

# 10x-Team — pg-go Project Orchestrator

## Mission and authority

Coordinate twelve specialist perspectives without creating a second implementation engine. This skill owns strategy, product scope, architecture, delivery planning, durable role decisions, and operational readiness. Sixth Sense remains the execution and verification engine.

Read `AGENTS.md` first. This skill is subordinate to its repository boundaries, no-push rule, and production-HOLD requirement.

## Incoming-task routing

| Task intent | Route |
|---|---|
| Reproducible bug, small bounded change, test-only task, implementation-level refactor, read-only code review | `using-sixth-sense` directly |
| New product feature, product strategy/scope, architecture or system boundary, architectural data-model/migration decision, cross-domain initiative, multi-phase build | Start here |
| Feasibility question with no build authorized | Investigate the relevant CTO/Architect lens; report alternatives and risks without implementation |
| Work started in Sixth Sense reveals architectural, product, cross-domain, or data-model decision | Stop the affected slice; hand the evidence to 10x-Team; resume only after decision/approval |

Do not route every task through 10x-Team. Do not run 10x and Sixth Sense as competing orchestrators.

## Ownership and state boundaries

- `.10x/` owns 10x phase status, role decisions, handoffs, approved design specs, and QA/security summary reports.
- `.sixth-sense/` remains the sole home for existing execution workflow state: issue intake/triage, TDD progress, parallel claims, worktree integration, verification evidence, and learnings.
- `docs/adr/` is the only canonical ADR repository. Every new ADR body goes there, using the next available number after inspecting the real branch. `.10x/adrs/_index.md` contains pointers only.
- Do not mirror an ADR body or duplicate Sixth Sense execution state under `.10x/`.

## Specialist loading

The twelve specialist role guides are on-demand references in `references/`. Load only the roles needed for the current question or phase. The available guides are CTO, Product Manager, Principal Architect, Staff Engineer, Engineering Manager, Senior Engineer, SDE, DBA, Security Engineer, QA Engineer, DevOps Engineer, and SRE.

## Joining an existing project: Discovery Protocol

Run discovery only when `.10x/` does not yet exist or when the user explicitly requests a refresh. The project already contains source code, so treat this as joining a live codebase—not a greenfield project.

1. Inspect the repository structure, entry points, `go.mod`, README/docs, configuration examples, CI workflows, test setup, migrations, and canonical ADR index.
2. Map architecture from code and docs. Distinguish code-proven facts, documentation statements, and unverified runtime claims.
3. Inspect git history and working-tree state only when real `.git` metadata is available. If the input is a ZIP/archive without `.git`, explicitly record that limitation; do not invent branch, commit, or clean-tree facts.
4. Initialize all twelve `.10x/decisions/<role>/_index.md` files. Create domain baselines only for the six discovery roles (`cto`, `architect`, `staff-engineer`, `dba`, `devops`, `sde`) and the six initial domains (`auth`, `finance-ledger`, `payments`, `kyc`, `search`, `infra`). Do not create empty per-domain files for the other six roles.
5. Tag every reverse-engineered statement `[DISCOVERED]`. Include concrete source paths. Mark assumptions, unknowns, stale docs, and deployment/runtime gaps separately.
6. Set `.10x/status.md` to `Discovery Complete — Awaiting User Confirmation`; hand the findings to the user in `.10x/handoff.md`.
7. Present the discovery summary and ask the user to confirm or correct the findings. Until confirmation, discovered facts are not accepted architectural decisions.

Discovery is read-only with respect to application source, schema, runtime configuration, secrets, CI/deploy behavior, and production. Creating the approved `.10x/` documentation state is allowed; no feature implementation is authorized by discovery.

## Phase 0: Brainstorming and design approval

For a new initiative, understand the business problem and affected users before choosing a solution. Decompose independent subsystems before spending detail on any one. Ask one useful question at a time. Evaluate two or three approaches, including defer/buy/do-nothing where relevant. Present architecture, data flow, boundaries, failure handling, test strategy, operational impact, and explicit out-of-scope items at a depth proportional to risk.

**Hard gate:** Do not write application code, scaffold, add migrations, or alter runtime configuration until the user explicitly approves the design. A written design spec belongs in `.10x/specs/YYYY-MM-DD-<topic>-design.md` and must pass a self-review for placeholders, contradictions, scope, and ambiguity. Commit the spec as local state only after explicit staging and diff review.

## Delivery phases and responsibility

| Phase | 10x-Team responsibility | Execution/authority |
|---|---|---|
| 0 — Brainstorming | Validate problem, alternatives, design, and approval | User approves design |
| 1 — Strategy | CTO + PM: business case, scope, success measures | 10x-Team |
| 2 — Design | Architect + Staff: boundaries, data flow, failure modes, canonical ADR(s) | 10x-Team; ADR body in `docs/adr/` |
| 3 — Planning | EM + Senior Engineer: bounded tasks, sequence, file ownership, risk | 10x-Team |
| 4 — Implementation | Coordinate the approved plan and DBA constraints | **Delegate to Sixth Sense** for TDD, implementation, bounded parallel execution, and local integration |
| 5 — Verification | Define acceptance and risk coverage; review evidence | **Delegate to Sixth Sense** for test, security, read-only review, and verification gates; QA/Security own 10x findings |
| 6 — Delivery | DevOps + SRE: release plan, rollback, SLOs, monitoring, runbooks | 10x-Team; deployment remains separately gated |

If implementation reveals a design flaw, return to the appropriate upstream phase. A new significant feature request during implementation returns to Phase 0.

## Mandatory phase-state checkpoint

At the end of every completed phase, stop before advancing:

1. Write the phase decisions to `.10x/decisions/<role>/<feature-slug>.md` for each active role.
2. Update each affected role's `_index.md`.
3. Update `.10x/status.md` with completed phase, evidence, blockers, and remaining work.
4. Update `.10x/handoff.md` with the next owner, exact file paths, acceptance criteria, and known risks.
5. For architectural work, write/accept ADR(s) in `docs/adr/` and update `.10x/adrs/_index.md` with pointers.
6. Review the diff and stage explicit state paths only. Commit locally at the agreed checkpoint. Never use `git add -A` for a state checkpoint.
7. Stop and present the handoff. Do not silently continue to the next phase.

Small task scaling does not disable routing. A truly small Sixth Sense task can bypass 10x-Team. Once a task enters a 10x phase, record the minimal meaningful state and do not invent boilerplate decisions.

## Phase checkpoint contents

- **Strategy:** CTO decision + PM scope, target users, acceptance, success metrics, risks, and out-of-scope.
- **Design:** Architect + Staff decisions; canonical ADR(s) with context, alternatives, consequences, risks, and dependencies.
- **Planning:** EM task order and estimates; Senior Engineer implementation approach, file candidates, dependencies, and verification notes.
- **Implementation:** SDE summary of what actually changed and deviations; DBA summary of schema/migration/index/query impact or explicit `not applicable`. Sixth Sense retains detailed execution/TDD evidence in `.sixth-sense/`.
- **Verification:** QA and Security decisions plus dated QA/security reports under `.10x/reviews/`; retain Sixth Sense's authoritative detailed review/verification evidence in `.sixth-sense/`.
- **Delivery:** DevOps rollout/rollback and SRE SLO/monitoring/runbook decisions. Deployment requires separate authorization.

## Commit, release, and data-safety controls

- Local commits only. No push, remote PR, merge to `dev`/`main`, deployment, live scheduler change, secret mutation, or production config change without separate explicit authorization.
- Production remains **HOLD**. Do not infer a release approval from completed documentation, green tests, or a local commit.
- Never stage the entire worktree. Preserve unrelated user changes and existing uncommitted work.
- Do not alter historical migrations or accepted ADRs to make a new plan fit. Use forward-only migrations after review and approval.
- Never state that HA, multi-replica behavior, load balancing, failover, or runtime deployment has been verified unless direct evidence supports the claim.
- Do not include secrets, credentials, tokens, PII, or sensitive record samples in `.10x/` files.

## Closeout

A project is not complete merely because code works locally. Closeout requires phase state, accepted decisions, QA and Security outcomes, deployment/rollback readiness, SLO/monitoring, runbook, and explicit release authorization where applicable.
