# Testing With Discernment

> **Sixth Sense Integration:** Use this reference for *judgment* (what is worth testing, avoiding tests that lie, integration over mocks, determinism). Execute the actual Red-Green-Refactor workflow, behavior listing, and `pg-go` Go/PG17 test commands via `.agents/skills/test-driven-development/SKILL.md` (`references/go.md`).

Coverage is not the goal. Confidence is the goal. A 100% covered codebase whose tests mock the world tells you nothing. A 60% covered codebase with the right tests tells you everything that matters.

## The Discipline

Before adding a test, answer:
1. **What could break here in an interesting way?** Branches, edge cases, state transitions, external format parsing, retries, math, money (integer paise).
2. **What would the test prevent?** A real regression or edge case. If the answer is "just coverage", do not write it.
3. **At what level?** Unit for pure logic; integration against real Postgres for DB/repo/framework boundaries; E2E for the small set of customer-critical flows (e.g., double-entry money lifecycle).
4. **Will it stay fast and deterministic?** No `time.Sleep`, no live network, no real wall clock without injection, no unseeded randomness.

## Where Tests Pay Their Rent

**Test densely:**
- Business logic with branches: money/dues math, scheduling, eligibility, state machines, retries with backoff, idempotency dedup logic
- Parsers and serializers: CSV, webhook payloads (Cashfree), third-party responses
- Boundary code: input validation, authorization/RLS decisions, request shaping, error code contracts
- Anything that has broken before: a permanent regression test per bug

**Test thinly or skip:**
- Framework plumbing ("the router routes")
- Trivial getters/setters or one-liners with no branching
- Constructor/boilerplate delegation

## Integration Over Mocks

For code that touches PostgreSQL, an integration test against real Postgres (`TEST_DATABASE_URL` / `REQUIRE_DB=1`) beats a mocked unit test every time. Mocking the DB tests the mock; real DB tests catch migration drift, missing constraints, RLS policies, and trigger behavior. Mock only what is genuinely outside your control: third-party APIs, clocks, randomness.

## Tests That Lie

Spot and reject these:
- **Mocking the function under test** (proves setup, not behavior)
- **Snapshot tests on everything** (regenerated blindly when failing)
- **Tests that pass when the feature is commented out** (inversion test: "if the feature breaks, will this test fail?")
- **Coverage with no meaningful assertions** (`err == nil` or `result != nil` without verifying actual values/state)
- **The mock cascade** (more mock setup than production code)

## Bug-First Rule

For every bug worth fixing:
1. Reproduce as a failing test (**red**).
2. Watch it fail for the expected reason.
3. Fix the production code.
4. Watch it pass (**green**).
5. Keep the regression test alongside the fix.

## Speed and Determinism

- **No `time.Sleep`:** poll a condition or synchronize via channels/events.
- **No live network:** stub at the HTTP boundary (`httptest.Server`) or use recorded fixtures.
- **No real time:** inject a clock/time provider (`internal/timeutil`).
- **No unseeded randomness:** seed RNGs deterministically.
- **Parallelizable & order-independent:** isolated test state, cleanups per test.
- **Flaky tests:** fix today or delete today.

## Quick Decision Guide

| Situation | Reflex |
|---|---|
| New business logic with branches | Unit test, one assertion per branch |
| New endpoint | Integration test against real DB |
| New parser / serializer | Property-based or fixture tests |
| Bug fix | Failing regression test first, then fix |
| Code talks to a third party | Stub at HTTP boundary; contract-test separately |
| Code depends on time | Inject clock; freeze in tests |
| Adding mocks | If mocking the thing under test, write an integration test instead |
| Flaky test | Fix today or delete today |
