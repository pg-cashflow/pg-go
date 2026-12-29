# Production Resilience (Release It!)

Use this reference for services, APIs, jobs, queues, deployment paths, control tooling, and critical flows that must survive failure, overload, latency, malformed data, hostile traffic, and operator mistakes.

## Primary Rule

A passing happy path is not production readiness. Define failure behavior, demand limits, isolation, recovery, and diagnosis before production defines them for the service.

## Decision Rules

### Timeouts and retries

- Every outbound call, database operation, resource checkout, lock wait, and external handshake needs an intentional finite time budget. Do not rely on library defaults or permit infinite waits where a caller must recover.
- Retry only when the operation is safe for both caller and provider. Bound attempt count and total elapsed time; use exponential backoff with jitter.
- Do not retry validation failures, permanent 4xx responses, or operations whose outcome is ambiguous without a stable idempotency key and reconciliation path.
- Retry at one layer only. Nested retries multiply load during an outage.
- Define what the caller sees when the deadline expires: fast failure, accepted-for-later processing, stale-but-safe response, or an explicit degraded state.

### Stability patterns, isolation, and overload

Choose the stability pattern that matches the failure rather than applying one mechanism everywhere:

- Use **steady-state** behavior for routine cleanup and bounded resource growth.
- **Fail fast** when continuing would hide an unrecoverable error or hold scarce resources.
- Use **let it crash** only when a supervisor, restart policy, readiness handshake, and isolation boundary make recovery safe.
- Use **handshaking/readiness** so traffic reaches a component only after it can serve the relevant request class.
- Use decoupling middleware only with bounded queues, monitoring, and explicit behavior when the buffer fills.
- Put **governors** (rate limits, concurrency caps, quotas, or admission control) around expensive or abuse-prone behavior.

- Isolate slow or failing dependencies with bounded pools, bulkheads, circuit breakers, and fast-fail behavior where appropriate.
- Put explicit capacity limits on queues, buffers, workers, resource pools, caches, log streams, payloads, and result sets.
- Define the full behavior: reject, shed, persist for later, or serve a safe last-known value. Never allow unbounded memory growth.
- Reserve capacity for critical paths. Shed lower-value work before it consumes resources required for payments, authentication, or other core behavior.
- Pace scheduled jobs and fan-out. Avoid synchronized retries, concentrated demand, unbounded fan-out, fragile chattiness, and cache dogpiles.
- Define cache miss, stale-value, invalidation, and stampede behavior before adding a cache; do not let a dependency outage turn every request into a cache refill.
- Avoid holding database locks or scarce connections across slow remote calls.
- Stream or paginate large payloads and result sets; do not default to loading them all into memory.

### External boundaries and state

- Treat caller input and dependency responses as untrusted. Validate syntax, shape, content type, status, business plausibility, and semantic consistency before changing state, cache, queue, or downstream records.
- Keep partial failures visible. A timeout after a provider accepted a request is an unknown outcome, not proof of failure; require idempotency and reconciliation.
- Make startup, readiness, migrations, scheduled jobs, administrative controls, and delivery tooling safe to restart, authorized, auditable, observable, stoppable, and recoverable.
- Make migrations and operational automation idempotent or restartable where practical. Define rollback or roll-forward behavior for partial execution.

### Multi-instance and dependency behavior

- Never rely on process-local memory for correctness that must survive multiple `pg-go` replicas. Durable idempotency, leases, and coordination state belong in shared storage with the required transaction/uniqueness guarantees.
- Treat each replica's local pool, queue, cache, and breaker as a separate resource budget. Aggregate demand across all replicas when sizing database connections and provider rate limits.
- Ensure load balancers and readiness checks route only to instances able to serve. A process that is alive but cannot reach critical dependencies may not be ready for that traffic class.
- Do not assume a local circuit breaker or cache state is synchronized across replicas; correctness must not depend on that assumption.

### Security and observability

- Include hostile traffic in demand planning: validate at boundaries, apply appropriate rate/concurrency limits, and ensure malformed input cannot poison caches, queues, or downstream state.
- At failure boundaries, capture structured context for correlation ID, latency, throughput, error class, dependency, retry count, breaker state, queue age/depth, saturation, version, and configuration.
- Avoid secrets, raw tokens, payment credentials, and unnecessary PII. Rate-limit repetitive failure logs to prevent retry storms from becoming logging storms.
- Use load tests, game days, or chaos only with an isolated or narrowly bounded target, visible signals, a named stop authority, a hard stop condition, and a recovery path.

## Trigger Rules

Load and apply this reference when a change:

- adds an outbound call, dependency operation, queue consume, resource checkout, or thread/lock wait;
- adds a queue, buffer, resource pool, cache, log stream, background/scheduled job, or collection-returning API;
- changes health checks, load balancing, service discovery, routing, or inter-service handshakes;
- touches deployment, startup, configuration, migrations, one-time jobs, scripts, or operational automation;
- changes an integration contract, retry behavior, failure handling, or degraded mode;
- responds to an incident, overload event, latency regression, or capacity limit.

## Final Checklist

- [ ] Explicit deadlines exist for external calls and waits.
- [ ] Retries are safe, bounded, jittered, and owned by one layer.
- [ ] Queues, buffers, pools, caches, logs, payloads, jobs, and result sets are bounded.
- [ ] Full/overload behavior is explicit; critical capacity is protected.
- [ ] Slow or failed dependencies cannot exhaust unrelated workers, connections, or memory.
- [ ] External input and provider responses are validated before they affect state.
- [ ] Partial/ambiguous provider outcomes have an idempotency and reconciliation path.
- [ ] Health/readiness represents the actual ability to serve the relevant traffic.
- [ ] Diagnostics expose latency, errors, saturation, retries, queue age, dependency and version context without leaking secrets.
- [ ] Startup, migrations, automation, and operational controls are authorized, auditable, stoppable, and recoverable.
- [ ] Multi-replica resource demand and shared-state requirements are explicit.

## Existing Gate Ownership

Do not duplicate focused rules. Use `idempotency-and-side-effects.md` for durable idempotency/outbox contracts, `error-handling-as-design.md` for stable API error semantics, `performance-and-scaling.md` for capacity measurement and scaling order, and `migration-safety.md` for PostgreSQL migration mechanics.
