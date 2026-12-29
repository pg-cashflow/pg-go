---
name: to-issues
description: Convert verified engineering findings into durable, project-local Markdown issues without a GitHub or external tracker dependency.
---

# To Issues

## Purpose and authority

Turn an actionable, evidence-backed finding into a tracked issue under `.sixth-sense/`. This skill records work; it does not authorize implementation, production changes, commits, remote publication, or deployment.

`AGENTS.md` and the existing Sixth Sense gates remain authoritative. Use this skill only after the source finding is understood. For a bug, complete the root-cause work in `diagnosing-bugs` first. For a code-review finding, preserve the read-only boundary in `requesting-code-review` and create a separate issue only after the review report is complete.

## Storage contract

Use only repository-local Markdown. Do not call `gh`, create GitHub Issues, add project-board fields, or require network access.

```text
.sixth-sense/
├── issues/
│   └── <feature-slug>/
│       ├── 00-prd.md
│       ├── SS-0001-short-title.md
│       └── _done/
└── triage/
    ├── inbox/
    ├── accepted/
    └── out-of-scope/
```

- Feature folders are the authoritative home for accepted, active issues.
- `00-prd.md` is the feature PRD. An issue may instead link to an existing specification when no PRD is needed.
- `_done/` contains completed issue files. Move the issue file; do not copy it and create two authorities.
- `.sixth-sense/triage/inbox/` holds untriaged candidate records, not accepted issue files.
- `accepted/` holds short decision records linking to the authoritative issue file.
- `out-of-scope/` holds rejected/deferred enhancement records and the decision reason. Do not silently delete rejected work.
- `.sixth-sense/work/` holds durable execution summaries and append-only progress evidence. Runtime claim locks are ephemeral files under `work/claims/` and must not be committed.

## Required 13-field issue frontmatter

Every accepted issue file must begin with exactly these required fields. Add body sections below the frontmatter; do not add unapproved frontmatter keys.

```yaml
---
id: SS-0001
type: bug
wave: 0
wave_slot: null
category: authentication
status: ready
priority: P1
blocked_by: []
claimed_by: null
mode: HITL
parent: ".sixth-sense/issues/authentication/00-prd.md"
created_at: "2026-12-29T08:00:00Z"
updated_at: "2026-12-29T08:00:00Z"
---
```

Field rules:

| Field | Contract |
|---|---|
| `id` | Globally unique, immutable `SS-NNNN` identifier. Never recycle an ID. Allocate IDs from one triage writer; verify uniqueness before writing. |
| `type` | One of `bug`, `feature`, `task`, `security`, or `debt`. |
| `wave` | Non-negative integer. `0` means not scheduled. |
| `wave_slot` | `null` or a short subdivision such as `2a` or `2b`. It is a scheduling hint, not a dependency. |
| `category` | Lowercase subsystem slug, for example `authentication`, `finance`, or `platform`. |
| `status` | One of `triage`, `ready`, `in_progress`, `blocked`, `done`, or `out_of_scope`. Accepted issues start at `ready`. |
| `priority` | `P0`, `P1`, `P2`, or `P3`, justified in the body. |
| `blocked_by` | YAML list of issue IDs. Dependencies are authoritative here, not in `wave_slot`. |
| `claimed_by` | Agent/session identifier or `null`. This is descriptive metadata; the atomic claim lock is the concurrency control. |
| `mode` | Required `AFK` or `HITL`. AFK never grants permission to expand scope, push, create a PR, deploy, or bypass a gate. |
| `parent` | Repository-relative PRD/spec path or `null`. The path must resolve inside the repository. |
| `created_at` | UTC RFC 3339 timestamp. |
| `updated_at` | UTC RFC 3339 timestamp; update on every issue metadata change. |

Do not put secrets, tokens, raw payment data, or unnecessary personal data in issue records.

## Required issue body

Use these headings in order:

```markdown
# <Short outcome-oriented title>

## Problem and impact
<Observed behavior, affected actor/system, and user/data/SLA impact.>

## Evidence
<Exact file:line, test/log artifact, request/trace identifier, or reproducible observation.>
Triage candidate: <TRIAGE-YYYYMMDD-NNN>

## Acceptance criteria
- [ ] AC-01: <Observable outcome with a pass condition.>

## Test plan
- `AC-01` → `<test name or test file>` → `<exact command>`

## Constraints
- Scope included:
- Scope excluded:
- Database requirement: none | serialized integration | isolated TEST_DATABASE_URL
- External side effects: none | explicitly named and separately authorized

## Decision history
<Append-only dated decisions; include the reason when scope or priority changes.>
```

Acceptance criteria must be observable and testable. “Improve”, “make robust”, and “handle edge cases” are not acceptance criteria without a measurable condition.

## Workflow

1. **Capture a candidate.** A newly discovered finding starts as a triage candidate in `.sixth-sense/triage/inbox/`. Use the candidate-record schema in `.agents/skills/triage/SKILL.md`; include the evidence, impact, uncertainty, source reference, and requested decision. Do not allocate an `SS-NNNN` ID yet.
2. **Require a recorded acceptance.** Only promote a candidate after Triage has recorded `status: accepted` and a decision rationale. If the candidate is still in the inbox with `status: inbox`, stop after candidate capture.
3. **Identify the feature folder.** Reuse its `00-prd.md` when present. Do not create a speculative PRD solely to satisfy the folder shape.
4. **Choose a unique `SS-NNNN` ID.** Search active issue files and `_done/` before allocation. Allocate IDs through one writer to avoid concurrent collisions.
5. **Set `mode` deliberately.** Preserve the mode authorized in the Triage decision. `HITL` means execution pauses at the recorded human decision boundaries; it does not by itself mean the issue is blocked. Use issue status `blocked` when a prerequisite or required decision is still unresolved. Never promote a candidate to AFK based on agent judgment alone.
6. **Set `parent`.** Use a repository-relative PRD/spec path or `null`. Validate that the target exists and remains inside the repository.
7. **Write the issue atomically and idempotently.** Write the originating `TRIAGE-...` record ID in `## Evidence`. Before allocating a new `SS-NNNN`, search active issues and `_done/` for that candidate ID; reuse a matching existing issue after validating it. Otherwise write a temporary sibling file, validate the exact 13-field frontmatter and body, then rename it into place. Never overwrite an existing ID.
8. **Finalize the decision record.** Add the authoritative issue ID/path to the accepted candidate record, then move that record from `inbox/` to `accepted/`. If interrupted, recover from the candidate ID recorded in the issue before allocating another ID. The issue file remains the single source of truth.
9. **Report.** Return the issue ID, path, priority, mode, parent, and unresolved decisions. Do not claim the issue is scheduled until Triage assigns a wave and dependencies.

## AFK and HITL boundaries

- **AFK:** May materialize an already-accepted candidate into a well-specified issue. It may not make the Triage acceptance decision, invent acceptance criteria, infer user approval, modify application code, or authorize external side effects.
- **HITL:** May materialize an accepted issue with explicit decision boundaries. Stop implementation at any unresolved decision and request user input; use status `blocked` when that decision is a prerequisite to starting.
- A code-review confidence score is evidence, not authorization. Findings with confidence at least 80 may be prepared for a separate bounded TDD remediation package only when that remediation is already inside an approved scope. Otherwise wait for approval.

## Completion checklist

- [ ] All 13 frontmatter fields are present and valid.
- [ ] ID is unique across active and `_done/` issues.
- [ ] Parent path is repository-relative, valid, and contained within the repository, or `null`.
- [ ] Acceptance criteria map to tests and pass conditions.
- [ ] Evidence and business impact are concrete.
- [ ] Triage decision record links to the authoritative issue.
- [ ] No GitHub, remote, deployment, or unapproved implementation action occurred.
