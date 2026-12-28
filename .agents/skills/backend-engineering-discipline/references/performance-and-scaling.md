# Performance and Scaling

Performance is a design decision, not a property bolted on later.

## The Discipline

Before writing anything non-trivial, answer:
1. **At what load?** Requests/sec, concurrent users, payload size, data volume now and in 18 months.
2. **What is the latency budget?** Total, and split across DB, CPU, network, third parties.
3. **What is the bottleneck axis?** CPU, memory, DB connections, IOPS, network bandwidth, third-party rate limit. Name one.
4. **What is "good enough"?** A concrete target number, not a feeling.
5. **Boring lever first:** index, query rewrite, connection pool, vertical resize. Caching and distribution come later.

## Load Tiers

| Tier | Rough numbers | What changes |
|---|---|---|
| **Trickle** | < 1 req/s, < 100 jobs/day | Boring monolith, single DB, no cache needed |
| **Steady** | tens to hundreds req/s | Pool the DB, index every hot query, read replicas if reporting bites |
| **Heavy** | thousands req/s | Hot-path budgeting, allocation profiling, cache expensive reads, partition queues |
| **Big** | tens of thousands+ req/s | Measured path to sharding, regional, edge caching |

Do not pay Heavy-tier complexity for a Trickle/Steady workload.

## Bottlenecks by Layer

- **DB connections:** size `pgxpool` deliberately (`<DB max_connections> / <app instances>`); use PgBouncer (transaction mode) when scaling instances.
- **Query plan:** run `EXPLAIN ANALYZE` (`query-discipline.md`).
- **Hot-path allocations:** profile (`pprof`) before guessing.
- **Sync where async would do:** blocking HTTP handlers on slow (> 200ms) or third-party calls ties up workers; push to background jobs (`internal/jobs`).
- **Lock contention:** short transactions, narrow row locks, inspect `pg_stat_activity`.
- **Cache stampede:** single-flight, jittered TTL, or stale-while-revalidate.

## The Scaling Ladder (Climb in Order)

1. Make the query fast (index, rewrite, eliminate N+1).
2. Pool connections (`pgxpool` / PgBouncer).
3. Resize the boring layer (bigger Postgres / app CPU).
4. Add a read replica for read-heavy reporting/analytics.
5. Cache expensive, slow-changing reads with explicit invalidation.
6. Partition queues/tables when numbers demand it.
7. Distribute/shard only with hard measurements.

## Cache Discipline

Default position: **do not cache yet**. When measured latency justifies a cache:
- Cache expensive aggregations/fan-out/third-party reads, not every DB row.
- Pick the invalidation strategy (TTL for stale-tolerant, event-driven otherwise) before adding the cache.
- Guard against stampedes (`singleflight`, jittered TTL).
- Never cache PII without a redaction and deletion story.

## Quick Decision Guide

| Question | Default | Deviate when |
|---|---|---|
| First lever for "slow" | `EXPLAIN ANALYZE`, then index or rewrite | DB is verifiably not the bottleneck |
| Connection pool | Bounded `pgxpool` (+ PgBouncer at scale) | Sticky sessions / prepared statements forbid transaction pooling |
| Cache before measuring? | No | Latency target documented and query already optimal |
| Vertical vs horizontal | Vertical first | Single instance maxed and workload shards naturally |
| Sync vs async on hot path | Async if > 200ms or third-party call | Read-only, in-process, fast |
| Microservices | No | Proven deploy-independence & team-of-teams bottlenecks |
