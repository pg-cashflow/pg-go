---
name: triage
description: Triage local Sixth Sense issue candidates, set risk-based priority, dependencies, execution mode, and wave readiness.
---

# Triage

## Authority and storage

Triage classifies and schedules work. It does not implement code, merge branches, push, create remote PRs, or deploy. `AGENTS.md`, the project contract, and the mandatory Sixth Sense gates remain authoritative.

Use local Markdown only:

- New candidates: `.sixth-sense/triage/inbox/`
- Accepted decision records: `.sixth-sense/triage/accepted/`
- Rejected/deferred enhancements: `.sixth-sense/triage/out-of-scope/`
- Authoritative accepted issues: `.sixth-sense/issues/<feature-slug>/`
- Durable execution evidence: `.sixth-sense/work/<feature-slug>/`

No GitHub Issues, `gh` CLI, network tracker, project board, or external synchronization is required.

## Candidate record

Inbox and decision records use Markdown with YAML frontmatter. They are triage records, not substitutes for the 13-field issue schema.

```text
.sixth-sense/triage/inbox/TRIAGE-YYYYMMDD-NNN-short-title.md
```

```yaml
---
record_id: TRIAGE-20261229-001
source: requesting-code-review
source_ref: "path/to/file.go:123"
status: inbox
created_at: "2026-12-29T08:00:00Z"
updated_at: "2026-12-29T08:00:00Z"
---
```

Allocate candidate IDs through one triage writer. Search all three triage folders before allocation; never reuse a candidate ID. Write candidates atomically and do not overwrite an existing record. The body must capture the finding, evidence, impact, uncertainty, and the requested decision. Once Triage decides, append a `## Triage decision` section with `accepted` or `out_of_scope`, the rationale, authorized `mode` when accepted, and the decision date. For accepted candidates, To Issues later adds the canonical `issue_id` and `issue_path`. Do not copy secrets or unnecessary PII.

## Priority model

Assign priority from consequence and time sensitivity, not from model confidence alone.

| Priority | Meaning | Default handling |
|---|---|---|
| `P0` | Active severe security, data-integrity, financial, or service-continuity exposure | Stop conflicting work; notify the owner; require explicit incident direction. |
| `P1` | Material security, authorization, money, migration, or SLA risk with a credible trigger | Schedule ahead of routine work; require explicit acceptance criteria and appropriate live verification. |
| `P2` | Valid defect or operational gap with bounded impact or workaround | Schedule into a normal feature wave. |
| `P3` | Low-risk cleanup, usability, or non-urgent debt | Batch only when it does not enlarge a higher-risk change. |

State the affected users/data, financial exposure where known, SLA consequence, trigger, and workaround. Mark unknown impact as unknown; never invent a number.

## Triage procedure

1. **Validate evidence.** Confirm the finding has a reproducible trigger, code/test/log evidence, or a clearly labeled unresolved hypothesis. Send uncertain bug reports back to `diagnosing-bugs`; do not turn speculation into a confirmed defect.
2. **Check duplicates.** Search active issues, `_done/`, inbox, accepted, and out-of-scope records. Link duplicate records to the canonical issue rather than creating a competing issue.
3. **Check scope.** Compare the candidate with the active PRD/spec, `CONTRACT.md`, domain invariants in `.sixth-sense/CONTEXT.md`, and the production `HOLD` boundary.
4. **Assess impact and priority.** Record the consequence, likelihood/evidence, SLA/data/money impact, workaround, and reason for P0–P3.
5. **Set dependencies.** Add exact issue IDs to `blocked_by`. Detect cycles. `wave_slot` is only a scheduling subdivision; it never replaces a dependency edge.
6. **Choose `mode`.** Select `AFK` only when the user or an already-approved task specification explicitly authorized AFK execution and requirements, acceptance criteria, scope, test environment, and stop conditions are explicit. Select `HITL` for ambiguous requirements, security-policy decisions, external side effects, destructive actions, or missing authorization. Triage cannot grant itself AFK authority.
7. **Accept or reject.** For acceptance, update the candidate in `inbox/` to `status: accepted` and append `## Triage decision` with the rationale, authorized `mode`, and decision date. Then invoke `.agents/skills/to-issues/SKILL.md`; it creates the canonical 13-field issue, adds `issue_id` and `issue_path` to the candidate record, and moves that record to `accepted/`. For rejection/deferment, move the candidate record to `out-of-scope/` and record the rationale, owner/trigger for reconsideration, and date.
8. **Assign wave readiness.** Assign a positive wave only when prerequisites and ownership are clear. Use wave `0` while unscheduled. A task is not ready if its parent spec is missing, dependencies are unresolved, required PostgreSQL isolation is unavailable, or acceptance criteria are not testable.
9. **Report.** Summarize accepted, blocked, rejected, and unresolved items. Do not mark implementation complete from triage alone.

## Parallel TDD readiness

An issue is eligible for Parallel TDD only when:

- It has all 13 required frontmatter fields and a valid `parent` path or `null`.
- Acceptance criteria map to named tests and exact commands.
- Dependencies are explicit and acyclic.
- File ownership can be partitioned without overlapping writes.
- AFK/HITL mode and approval boundaries are explicit.
- Resource limits and database test strategy are specified.
- No production deployment, remote push, or PR is implied.

Do not parallelize coupled database migrations, shared schema edits, overlapping authorization changes, or a task whose correct order is not understood. Run those serially or split them at real ownership boundaries.

## Closeout

A triage decision is complete only when each candidate has a recorded disposition and rationale. Preserve rejected records. Update `updated_at` whenever a decision record changes. Keep the authoritative issue's 13-field schema unchanged.

## Needs-info / blocked candidate follow-up template

When a candidate in `.sixth-sense/triage/inbox/` cannot be accepted or rejected yet (missing reproduction steps, ambiguous ownership, or unresolved policy/SLA impact), keep it in `inbox/` (or mark an already-accepted issue `status: blocked`) and append this block:

```markdown
## Needs info

**What we've established so far:**

- <Verified fact, code/log reference, or settled constraint>

**What we still need:**

- <Specific, actionable question and who owns the answer>
```

Keep questions specific and actionable; avoid generic prompts such as "please provide more info." Never copy secrets, tokens, or unnecessary PII into the record.
