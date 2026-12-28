# Error Handling As Design

The error path is the contract you sign with your future on-call self. It is part of the design, not a wrapper around it.

## The Discipline

Before writing the happy path, write down:
1. **What can go wrong:** bad input, missing auth/permission, conflict, upstream timeout, downstream DB error, malformed third-party response, context cancellation.
2. **How each surfaces:** caller response (HTTP status, stable error code, safe message) vs operator visibility (structured log, metric, alert).
3. **Caller's fault vs system's fault:** determines 4xx vs 5xx, log level, retryability, and paging.
4. **System state afterwards:** no partial writes, leaked locks, or half-sent side effects.

## The Caller vs System Split

- **Caller's fault (4xx):** bad input, missing auth, wrong state, conflict. Do **not** log at `ERROR` level. Do not retry. Return a stable error code.
- **System's fault (5xx):** DB down, upstream timeout, unexpected invariant bug. Log at `ERROR` with structured context + request/trace ID, return a generic external message, retry only if safe.

## Stable Error Codes (`pg-go` Contract)

- Preserve `CONTRACT.md` Rev 14 error envelope: `{ "error": "human message", "code": "domain.reason" }` synced with `internal/apierr/error-codes.json` and `pg-react` `npm run check:error-codes`.
- Error codes are stable across versions; never rename without a deprecation plan.
- Introduce RFC 7807 (`application/problem+json`) only via an approved compatibility plan.
- Never return raw `err.Error()`, SQL error strings, or stack traces in HTTP responses.

## Never Swallow Errors

- Never discard an error silently (`_ = fn()` or `if err != nil { return nil }`) without a justified comment and structured log.
- Wrap errors with `%w` (`fmt.Errorf("...: %w", err)`) to preserve error chains for `errors.Is` / `errors.As`.
- Distinguish "not found" (`pgx.ErrNoRows`) from genuine DB/system errors; never return empty slices/zero values to mask a DB failure.

## Validate at the Boundary

- Validate request bodies, query params, path UUIDs, webhook schemas, and CLI flags at the system boundary (HTTP handler / consumer entry / `main`).
- Reject invalid input with `400` / `422` and a stable error code from `internal/apierr/error-codes.json`.

## Retries Belong at One Layer

- Retry at **one** layer only (outbound client OR job queue consumer, never stacked across both — stacked retries multiply into self-DDoS).
- Always use exponential backoff + jitter + attempt cap.

## Cancellations and Timeouts

- Every outbound HTTP call and DB query has an explicit timeout (`context.WithTimeout`, `http.Client{Timeout: ...}`). Never use `http.DefaultClient` without a timeout or `context.Background()` inside a request handler when `r.Context()` should propagate cancellation.
- Propagate request context so aborted clients release DB locks and cancel upstream work.

## Quick Decision Guide

| Situation | Reflex |
|---|---|
| Caller sent bad input | `400`/`422` + stable code in `error-codes.json`, no `ERROR` log |
| DB / upstream failure | `5xx`, `ERROR` log with request/trace ID, generic client message |
| Outbound HTTP call | Explicit `http.Client` timeout, context propagation, single retry layer |
| Discarding an error (`_ = ...`) | Justify in comment or handle/log it |
| Returning default on DB error | Return the error; never mask failure as empty data |
