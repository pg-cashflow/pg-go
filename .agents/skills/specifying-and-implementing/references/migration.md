# Migration Workflow (Schema, API Contract, Data, Dependencies)

Read before implementing any PostgreSQL migration (`migrations/`), breaking/additive API change (`CONTRACT.md`, `internal/apierr/error-codes.json`), money/ledger data transformation, or dependency upgrade (`go.mod` / `package.json`).

## Stage It: Expand → Migrate → Verify → Contract

1. **Expand:** Add new columns/tables/nullable fields/indexes or additive error codes without breaking existing readers or writers. Ensure `go run ./cmd/migrate/` is idempotent/reversible.
2. **Migrate:** Backfill or dual-write data in bounded batches. Keep money in integer paise and preserve double-entry conservation invariants.
3. **Verify:**
   - Run `REQUIRE_DB=1 go test -count=1 ./...` against PG17 (and `scripts/sql/ledger_controls_test.sql` if ledger/triggers touched).
   - If error codes or API shapes changed, verify `internal/apierr/error-codes.json` matches `CONTRACT.md` (and `pg-react` `npm run check:error-codes` when coordinating across repos).
4. **Contract:** Drop deprecated columns/paths only after all readers/writers (including `pg-react` and scheduled CLIs) have moved off them.

## Rollback Plan

Before executing step 1, document:
- How to revert the migration or disable the feature flag.
- What happens to rows written during the transition.
- Whether `pg-react` (separate deploy cadence) remains compatible during rollback.
