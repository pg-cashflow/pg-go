---
name: backend-engineering-discipline
description: Umbrella backend engineering discipline gate for pg-go covering 14 on-demand practices, including auth, security, data, production resilience, testing, debugging, refactoring, and stress-testing. Load only the references relevant to the change.
---

# Backend Engineering Discipline (`pg-go`)

This umbrella skill makes **14 backend engineering disciplines** repeatable gates across PG Cashflow (`pg-go`). Load **only** the reference file(s) relevant to the current task — do not load all 14 unconditionally.

## Routing Table (Load on Demand)

| Discipline | Reference File | When to Load | Cross-Link / `pg-go` Anchor |
|---|---|---|---|
| **Think Before Coding** | `references/think-before-coding.md` | Before designing or coding any HTTP handler, worker, cron, CLI, webhook consumer, or data-layer change (6-question hard gate) | Pairs with `roundtable` & `specifying-and-implementing` |
| **Auth & Authorization** | `references/auth-and-authorization.md` | Any change touching AuthN, AuthZ, RBAC, capability grants, sessions/JWTs, MFA, webhooks, or tenant/property isolation | Anchors to `internal/auth`, `internal/requestscope`, Postgres RLS, `CONTRACT.md` Rev 14 |
| **Security Discipline** | `references/security-discipline.md` | Per-change security audit (expose/trust/leak/default-closed), BOLA/IDOR, mass assignment, headers, secrets/PII, injection | Pairs with `dylan-dog`, `gosec`, `gitleaks`, `govulncheck` |
| **Query Discipline** | `references/query-discipline.md` | Any non-trivial SQL query, list endpoint, pagination, index, or transaction | Anchors to `internal/postgres`, `EXPLAIN ANALYZE`, keyset cursors, `pgx/v5` |
| **Performance & Scaling** | `references/performance-and-scaling.md` | Load modeling, latency budgets, DB pool sizing, scaling ladder, caching, sync vs async | Anchors to Neon/PG17, `pgxpool`, `internal/jobs` |
| **Production Resilience (Release It!)** | `references/production-resilience.md` | Any outbound dependency call, retry, timeout, queue, cache, worker, resource pool, health/readiness check, startup/deploy/migration automation, or degraded mode | Complements `performance-and-scaling`, `idempotency-and-side-effects`, and `error-handling-as-design`; failure isolation and recoverability |
| **Migration Safety** | `references/migration-safety.md` | Any `migrations/*.sql` change (expand/contract, `CONCURRENTLY`, `NOT VALID`, lock budget, rollbacks) | Anchors to `migrations/`, `cmd/migrate/`, `scripts/sql/` |
| **Idempotency & Side Effects** | `references/idempotency-and-side-effects.md` | Mutations, payments, webhooks (Cashfree), queues/jobs, outbox, outbound calls, retries | Anchors to `internal/payment`, `internal/cashfree`, `internal/events`, `internal/jobs` |
| **Error Handling as Design** | `references/error-handling-as-design.md` | Error taxonomy, caller vs system split, stable error codes, boundary validation, timeouts/cancellations | Anchors to `internal/apierr/error-codes.json` & `CONTRACT.md` Rev 14 |
| **Testing With Discernment** | `references/testing-with-discernment.md` | Deciding what to test, integration over mocks, avoiding tests that lie, determinism, bug-first rule | **Cross-links to** `test-driven-development` (vertical Red-Green-Refactor & `references/go.md`) |
| **Debugging Discipline** | `references/debugging-discipline.md` | Active incident triage vs stable bug investigation, symptom definition, bisection, bias killers | **Cross-links to** `diagnosing-bugs` (six-phase loop, 3–5 ranked hypotheses, feedback-loop ladder, learnings ledger) |
| **Refactoring & Legacy Code** | `references/refactoring-and-legacy.md` | Refactoring poorly tested or poorly understood code, creating seams, characterizing existing behavior, splitting mixed patches, or changing tangled code safely | **Cross-links to** `test-driven-development` (behavioral tests) and `diagnosing-bugs` (regression-seam check) |
| **Stress-Testing** | `references/stress-testing.md` | Reviewing a plan with meaningful load, money, automation, user, or account risk; replaying the worst day; defining limits, breakers, proof, and test safety | **Cross-links to** `dylan-dog` Premortem and production-readiness review |
| **Boring by Default** | `references/boring-by-default.md` | Evaluating new infrastructure, datastores, queues, caches, frameworks, or architectural splits | Anchors to `pg-go` modular monolith + PostgreSQL 17 |

## Integration with Existing Sixth Sense Skills

- **No duplication:** `debugging-discipline` provides incident-vs-bug triage principles and bias killers; execute the `pg-go` six-phase loop, ranked hypotheses, feedback-loop ladder, regression-seam check, and learnings ledger via `diagnosing-bugs`.
- **No duplication:** `testing-with-discernment` provides test-value judgment (what pays rent, tests that lie, integration over mocks); execute vertical-slice Red-Green-Refactor and stack commands via `test-driven-development`.
- **No duplication:** `refactoring-and-legacy` provides safe transformation and legacy-code techniques; `test-driven-development` applies them incrementally, and `diagnosing-bugs` uses them when no correct regression seam exists.
- **No duplication:** `production-resilience` owns dependency, demand, overload, recovery, and operational failure rules; the existing idempotency and error-handling references retain their focused contracts.
- **No duplication:** `stress-testing` owns worst-day analysis and safe proof; `dylan-dog` Premortem invokes it only for materially risky plans.
- **Contract & ADR respect:** Apply these disciplines while preserving `CONTRACT.md` Rev 14, `pg-react` compatibility, and accepted ADRs in `.sixth-sense/CONTEXT.md`. Breaking changes require explicit user approval and coordinated updates.
- **Deployment guardrail:** Passing discipline checks does not authorize production deployment (remains on **HOLD** unless separately authorized).
