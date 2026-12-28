---
name: specifying-and-implementing
description: Two-phase workflow: synthesizes a conversation into .sixth-sense/spec.md (with Premortem + Opus second opinion), then implements it via Light or Heavy workflow with TDD and Dylan Dog review gates.
---

# Specifying and Implementing

Two phases on the same artifact: **Spec** writes `.sixth-sense/spec.md`; **Implementation** builds against it.

## Phase 1: Spec

Synthesize the conversation using the domain vocabulary in `.sixth-sense/CONTEXT.md` and `CONTRACT.md`. Write the finished spec to `.sixth-sense/spec.md` (overwriting the previous active spec) and summarize it in chat.

### Template

```markdown
# Spec: [Title]

## Problem Statement
[User perspective + why it is worth solving.]

## Solution
[High-level shape without low-level code snippets.]

## User Stories
1. As a [actor], I want [feature], so that [benefit].
   Verification: `[exact command, e.g. go test -race ./internal/... -run TestX — or explicit blocking human checkpoint]`

## Implementation
- Modules/packages to be built or modified
- Exact interfaces/signatures shared across stories (producer → consumer)
- Schema changes (migrations/) and API contract changes (CONTRACT.md / internal/apierr/error-codes.json)
- Repository boundary (`pg-go`, `pg-go/web/`, or sibling `pg-react/`)
- Architectural decisions and trade-offs

## Testing Decisions
[Seams to test: unit, Postgres integration, API matrix, race, ledger controls, or pg-react Vitest.]

## Out-of-Scope
[Explicitly excluded items.]

## Risks (Premortem)
| Cause | Probability | Impact | Mitigation |
|-------|-------------|--------|------------|

## Further Notes
[Constraints, rollout, production hold notes.]
```

Every user story **must** have an explicit `Verification:` line. No "TBD", "TODO", or "handle edge cases".

### Self-Review

Before presenting:
1. **Coverage:** Every agreed requirement maps to a user story.
2. **Placeholder scan:** No TBD/TODO/vague clauses.
3. **Type & contract consistency:** Field names, paise integer units, error codes, and function signatures match across stories and `CONTRACT.md`.

### Premortem & Opus Second Opinion

1. Run `dylan-dog` in **Premortem** mode on the drafted spec. Resolve High-probability/High-impact risks before approval; log accepted risks in the Risks table.
2. Per `.sixth-sense/model-preferences.md` (`opus-review: true`), run an independent second opinion (`requesting-code-review/references/opus-second-opinion.md`) on the finished spec + premortem findings before starting implementation.

## Phase 2: Implementation

### Scope Check

- **Light Workflow:** ≤3 independent user stories, touching ≤2 files each.
- **Heavy Workflow:** >3 stories, cross-layer DB + API + UI coordination, migrations, or architectural changes.

### No Orthogonal Changes

Do not modify files outside the declared scope (no drive-by refactors, renames, or unrelated cleanups). Never touch production deployment configs unless explicitly requested.

### Light Workflow

1. Detect stack via `crossroad-stack`.
2. If changing DB schema, API contract, data format, or dependencies, read `references/migration.md` first.
3. Execute TDD via `test-driven-development` (+ `../test-driven-development/references/go.md`, `../test-driven-development/references/embedded-web.md`, or `../test-driven-development/references/react.md`).
4. Verify with `verification-before-completion` (`go vet ./...`, targeted tests, `-race` where relevant, full suite when ready).
5. Run `requesting-code-review` (`dylan-dog` Hunting mode + Opus second opinion).
6. Commit in imperative mood explaining *why*.

### Heavy Workflow

1. **Isolation check:** Decide explicitly whether to use a dedicated branch/worktree (default: yes for multi-file/schema work).
2. **Ledger check:** Read `.sixth-sense/progress.md`; resume at the first incomplete task.
3. **Dependency graph:** Order stories by interface/file dependencies (stage migrations as expand → migrate → verify → contract per `references/migration.md`).
4. **Execute / dispatch:**
   - Independent stories (disjoint files, no shared producer/consumer interface) may run in parallel; dependent stories wait.
   - Respect `.sixth-sense/model-preferences.md` tiering (Sonnet Medium/High default; Haiku only for mechanical batches; Opus High for novel design or round-5 escalation).
   - Record base commit SHA before each task.
5. **Per-task review gate:** Run `dylan-dog` Hunting mode on `<base>..HEAD`. Fix all Critical/Important findings before moving on.
   - Fix-loop escalation: rounds 1–3 same tier; round 4 escalate one tier; round 5 escalate to `opus-high` (if `opus-routing: true`) and adjudicate/report clearly.
6. **Record completion:** Append `Task N: complete (commits <base7>..<head7>, review clean)` to `.sixth-sense/progress.md`.
7. **Final verification & review:** Run full suite (`verification-before-completion`), then run `requesting-code-review` across the full branch diff.
