# Seams and Interfaces

Prefer testing at existing, high-signal seams instead of inventing brittle mocks:

- **Pure domain rules (`internal/billing`, `internal/finance`, `internal/join`, `internal/waitlist`, `internal/referral`, `internal/payment`):** Unit tests with table-driven inputs.
- **Persistence & concurrency (`internal/postgres`):** Real PostgreSQL integration tests (`REQUIRE_DB=1`) verifying constraints, locks, triggers, and scoping.
- **HTTP & auth boundary (`internal/api`):** Router/handler tests using `httptest`, exercising middleware, JWT/role/capability matrix, error codes, and JSON envelopes.
- **End-to-end money invariant:** `TestE2EMoneyLifecycle_DoubleEntryConservation` (`make golden`).
- **Frontend contract seam:** `internal/apierr/error-codes.json` ↔ `pg-react` `npm run check:error-codes`.
