---
name: backend-engineering-discipline
description: Umbrella backend engineering discipline gate for pg-go covering 11 core practices: Auth & Authorization, Think Before Coding, Testing With Discernment, Security Discipline, Query Discipline, Performance & Scaling, Migration Safety, Idempotency & Side Effects, Error Handling as Design, Debugging Discipline, and Boring by Default. Load the matching reference file(s) before designing, implementing, or reviewing server-side changes.
---

# Backend Engineering Discipline (`pg-go`)

This umbrella skill makes 11 core backend engineering disciplines repeatable gates across PG Cashflow (`pg-go`). Load **only** the reference file(s) relevant to the current task — do not load all 11 unconditionally.

## Routing Table (Load on Demand)

| Discipline | Reference File | When to Load | Cross-Link / `pg-go` Anchor |
|---|---|---|---|
| **Think Before Coding** | `references/think-before-coding.md` | Before designing or coding any HTTP handler, worker, cron, CLI, webhook consumer, or data-layer change (6-question hard gate) | Pairs with `roundtable` & `specifying-and-implementing` |
| **Auth & Authorization** | `references/auth-and-authorization.md` | Any change touching AuthN, AuthZ, RBAC, capability grants, sessions/JWTs, MFA, webhooks, or tenant/property isolation | Anchors to `internal/auth`, `internal/requestscope`, Postgres RLS, `CONTRACT.md` Rev 14 |
| **Security Discipline** | `references/security-discipline.md` | Per-change security audit (expose/trust/leak/default-closed), BOLA/IDOR, mass assignment, headers, secrets/PII, injection | Pairs with `dylan-dog`, `gosec`, `gitleaks`, `govulncheck` |
| **Query Discipline** | `references/query-discipline.md` | Any non-trivial SQL query, list endpoint, pagination, index, or transaction | Anchors to `internal/postgres`, `EXPLAIN ANALYZE`, keyset cursors, `pgx/v5` |
| **Performance & Scaling** | `references/performance-and-scaling.md` | Load modeling, latency budgets, DB pool sizing, scaling ladder, caching, sync vs async | Anchors to Neon/PG17, `pgxpool`, `internal/jobs` |
| **Migration Safety** | `references/migration-safety.md` | Any `migrations/*.sql` change (expand/contract, `CONCURRENTLY`, `NOT VALID`, lock budget, rollbacks) | Anchors to `migrations/`, `cmd/migrate/`, `scripts/sql/` |
| **Idempotency & Side Effects** | `references/idempotency-and-side-effects.md` | Mutations, payments, webhooks (Cashfree), queues/jobs, outbox, outbound calls, retries | Anchors to `internal/payment`, `internal/cashfree`, `internal/events`, `internal/jobs` |
| **Error Handling as Design** | `references/error-handling-as-design.md` | Error taxonomy, caller vs system split, stable error codes, boundary validation, timeouts/cancellations | Anchors to `internal/apierr/error-codes.json` & `CONTRACT.md` Rev 14 |
| **Testing With Discernment** | `references/testing-with-discernment.md` | Deciding what to test, integration over mocks, avoiding tests that lie, determinism, bug-first rule | **Cross-links to** `test-driven-development` (workflow loop & `references/go.md`) |
| **Debugging Discipline** | `references/debugging-discipline.md` | Active incident triage vs stable bug investigation, symptom definition, bisection, bias killers | **Cross-links to** `diagnosing-bugs` (6-phase `pg-go` debugging loop & learnings ledger) |
| **Boring by Default** | `references/boring-by-default.md` | Evaluating new infrastructure, datastores, queues, caches, frameworks, or architectural splits | Anchors to `pg-go` modular monolith + Postgres 17 |

## Integration with Existing Sixth Sense Skills

- **No duplication:** `debugging-discipline` provides incident-vs-bug triage principles and bias killers; execute the actual `pg-go` 6-phase loop and learnings ledger via `diagnosing-bugs`.
- **No duplication:** `testing-with-discernment` provides test-value judgment (what pays rent, tests that lie, integration over mocks); execute Red-Green-Refactor and stack commands via `test-driven-development`.
- **Contract & ADR respect:** Apply these disciplines while preserving `CONTRACT.md` Rev 14, `pg-react` compatibility, and accepted ADRs in `.sixth-sense/CONTEXT.md`. Breaking changes require explicit user approval and coordinated updates.
- **Deployment guardrail:** Passing discipline checks does not authorize production deployment (remains on **HOLD** unless separately authorized).
