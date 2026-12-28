# Boring By Default

Complexity compounds. Novelty depreciates. Pick technology your on-call self at 3am will thank you for.

## The Discipline

Before adopting any new infrastructure (database, broker, language, framework, cache, deployment model, auth library), answer in writing:
1. **What problem do we have that the current stack cannot solve?** Specifically, with numbers.
2. **What is the cheapest extension of the current stack that solves it?** Often a column, index, Postgres job, or config change.
3. **What does this cost us over five years?** Backups, upgrades, on-call expertise, runbooks, monitoring.
4. **Who runs it at 3am?** If "we'll figure it out", the answer is no.

## The Default Stack (Aligned with `pg-go`)

| Need | Default | Why |
|---|---|---|
| Relational data | PostgreSQL 17 (`pgx/v5`) | Relational, JSONB, queues, FTS/`pg_trgm`, `pgvector`, partitioning |
| Queue / background jobs | Postgres table + `SKIP LOCKED` (`internal/jobs`) | Single store of truth; transactional outbox fits natively |
| Cache | Skip until measured, then simple bounded cache / Redis | Most apps need indexes, not caches |
| Search | Postgres FTS / `pg_trgm` | Until measured ranking/scale demands a dedicated engine |
| User web auth | Server-side sessions (for new apps) | Trivial revocation; in `pg-go`, preserve `CONTRACT.md` Rev 14 JWT + `token_version` unless an approved ADR changes it |
| Service architecture | Modular monolith (`pg-go`) | Saves eng-years over premature microservices |
| Schema migrations | Plain SQL files (`migrations/*.sql`) + runner | Transparent DDL, no ORM migration magic |

## When to Deviate

Leave the boring path only when:
- You have measurements proving the boring solution caps out.
- The boring solution was tried and failed for a concrete, articulated reason.
- A required capability has no boring equivalent.

"It's cleaner on a whiteboard" or "at scale" without measurements are not reasons.

## Quick Decision Guide

| Proposal | Default response |
|---|---|
| Add a second database | Push back; prove Postgres cannot handle it |
| Move to microservices | Quantify eng-year cost vs measurable pain |
| Adopt a pre-1.0 dependency | Wait for maturity |
| Custom crypto / custom auth / custom queue | Use stdlib / vetted library / Postgres `SKIP LOCKED` |
