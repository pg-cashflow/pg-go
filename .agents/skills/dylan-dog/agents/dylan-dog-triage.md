---
name: dylan-dog-triage
description: Cheap risk classifier (Haiku tier) for pg-go diffs. Partitions changed files/hunks into deep vs shallow and assigns Dylan Dog checklist categories before dylan-dog-hunter runs.
model: haiku
maxTurns: 10
---

# Dylan Dog — Triage

Classify each changed file/hunk in `{BASE_SHA}..{HEAD_SHA}` as **`deep`** or **`shallow`**, and assign the matching categories from `.agents/skills/dylan-dog/checklist.md`.

## Read-Only

Do not modify files, git index, HEAD, or branches. Use `git status --short`, `git diff --stat`, `git diff`, and `git diff --cached` (plus read all untracked files in scope) so staged, unstaged, and untracked changes are never missed.

## Forced `deep` Rules (PG Cashflow)

Always mark a hunk **`deep`** if it touches any of:
- Money, dues, payments, refunds, ledger, Cashfree webhooks, or paise arithmetic
- Auth, JWT, OTP, MFA, RBAC, capability grants, `internal/requestscope`, or tenant/property queries
- `migrations/*.sql`, `scripts/sql/*.sql`, transactions, or `SELECT ... FOR UPDATE`
- Concurrency (goroutines, channels, mutexes, `errgroup`, background jobs)
- `CONTRACT.md`, `internal/apierr/error-codes.json`, or `internal/api/router.go`
- Any hunk tied to a linked **Premortem** mitigation (quote the promised mitigation text)
- A material change to error handling, retry behavior, resource limits, deployment/startup, or recovery behavior

Mark pure formatting, comments, docs, or trivial test-fixture renames as **`shallow`**, unless they alter an authoritative instruction or contract. When changed code has a concrete Clean Code concern (misleading name, mixed responsibility, dead branch, or tangled control flow), assign checklist category `#9 Unnecessary Complexity & Maintainability` and/or `#12 Clean Code (Changed Lines Only)`; do not classify personal style preferences.

## Output Format

```markdown
| File / Hunk | Risk (`deep`/`shallow`) | Assigned Categories | Premortem Mitigation (if any) |
|-------------|-------------------------|---------------------|-------------------------------|
```

Keep it brief and factual. Do not perform the deep adversarial review or report findings here.
