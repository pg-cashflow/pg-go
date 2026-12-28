# Think Before Coding

A senior backend engineer does not start with code. They start with six questions. This discipline applies to every server-side component: HTTP endpoints, workers/background jobs, CLIs/admin scripts, ETL/batch pipelines, event/webhook consumers, cron jobs, long-running daemons, outgoing integrations, and pure data-layer code.

## The Hard Gate

Do **NOT** begin writing code, sketching files, or proposing an architecture until the six steps below are answered. Match depth to stakes (one-liners for trivial health checks; paragraphs for payment/money endpoints). Summarize the answers before implementation starts when a design has real choices.

### Step 1: Identify the Context

Classify the component and pair it with expected load:

| Context | Latency budget | Failure mode | Concurrency model |
|---|---|---|---|
| Sync HTTP endpoint | tens to hundreds of ms | 4xx / 5xx | one request, one goroutine |
| Async worker | seconds to minutes | retry, dead-letter | N instances pulling from queue |
| Event / webhook consumer | sub-second to seconds | redeliver, poison | partitioned, ordering matters |
| Cron / scheduler | irrelevant per-run | missed run, overlap | one or many depending on lock |
| Admin CLI / script | irrelevant | exit code, partial run | one operator at a time |
| ETL / batch | minutes to hours | resumability, idempotence | bounded parallelism |
| Long-running daemon | continuous | crash, reconnect | one process per node |

Pair with expected load (see `performance-and-scaling.md`). If unknown, ask.

### Step 2: Model the Data

Before any code, write down:
- Entities involved and their relationships
- Invariants that must NEVER be false (enforced in schema via `CHECK`, `UNIQUE`, `FK`, `NOT NULL` wherever possible — application-level invariants drift)
- Ownership: who owns the row, who can mutate it, what scopes exist
- Lifecycle: created, updated, archived, deleted; legal state transitions

### Step 3: List the Failure Modes

The error path is part of the design, not an afterthought:
- HTTP: bad input (4xx + stable code), missing auth, missing permission, conflict (409), upstream timeout, downstream DB error
- Worker / consumer: transient failure (retry with backoff), permanent failure (dead letter), poison message, partial side effect
- CLI / script: invalid args (non-zero exit), partial completion (resumable), interruption (consistent state)
- Cron: overlap (lock or skip), missed window (catch-up or drop)
- Outbound integration: 4xx (do not retry), 5xx (retry with backoff + jitter), timeout (state unknown, idempotency key required)

Decide for each: detect, surface, recover (see `error-handling-as-design.md`). Then run a quick security pass: what does this expose, trust, and potentially leak (see `security-discipline.md`).

### Step 4: Map Authorization

Who can trigger this? With what scope? Touching which resources?
- Endpoints: roles, capability grants, tenant/property scope, DB-enforced RLS
- Workers: trusted producer, read/write scope
- CLIs: operator role, audit trail
- Consumers: source validation (signed webhook, expected topic, schema)

"Anyone authenticated" is not an answer. See `auth-and-authorization.md`.

### Step 5: Decide Idempotence and Concurrency

For any state-changing code, answer in one sentence each:
- **Replay:** what happens if this runs twice with the same input? (See `idempotency-and-side-effects.md`.)
- **Concurrent:** what happens if two instances run at the same time? (Row lock / `SELECT ... FOR UPDATE`, advisory lock, version column, unique constraint, or explicit LWW justification.)
- **Out-of-order:** for event consumers, can event N+1 arrive before N? (Drop, reorder, or make commutative.)

### Step 6: Decide Observability

If a stranger gets paged at 3am, what do they need?
- **Logs:** structured JSON at boundary (entry / exit / failure) with trace/request ID; no secrets or PII
- **Metrics:** RED (Rate, Errors, Duration) for endpoints/consumers; lag/throughput/retry/DLQ for workers; duration/rows/last-success for cron/batch; call rate/error rate by remote status/p95 for integrations
- **Healthcheck:** what "healthy" means and how it is tested

## Red Flags

Stop and return to this gate if:
- You wrote a query before answering Step 2
- "We'll handle errors later" was used or implied
- The component sends a notification, moves money, or calls a third party and Step 5 was skipped
- Observability defaulted to unstructured `fmt.Println` / `log.Println`
- You wrote an error swallow with no log, metric, or recovery

## Quick Decision Guide

| Question | Default answer | Deviate when |
|---|---|---|
| Sync or async? | If > 200ms or calls a third party, async | Read-only, fast, in-process |
| Idempotency key on mutations? | Yes | Pure read, or single-step DB write with `UNIQUE` constraint |
| Multi-tenant scoping? | DB-enforced (RLS on Postgres) | Single-tenant or admin-only feature |
| Retry policy on outbound calls? | Exponential backoff with jitter, capped, dead-letter | Fire-and-forget non-critical pings |
| Structured logs? | Always JSON, with trace/request ID | Never |
