# TDD Reference: Go & PostgreSQL (`pg-go`)

Module: `github.com/pg-cashflow/pg-go` (Go 1.26, Gin v1.12, `pgx/v5`, `testify`, PostgreSQL 17 / `pgvector:pg17` in CI).

## Test Commands

```powershell
# Single test (fast red-green loop)
go test -v -count=1 ./internal/<pkg> -run TestName

# Concurrency / race check
go test -race -count=1 ./internal/<pkg> -run TestName

# Database integration (never skip silently!)
$env:REQUIRE_DB = "1"
go test -count=1 -v ./internal/postgres -run TestName

# Golden double-entry money lifecycle
make golden

# Admission/onboarding slice
make test-admission

# Static check & full coverage gate
go vet ./...
go test -race -coverprofile=coverage.out ./... -timeout 10m
go run ./scripts/check-coverage.go -profile=coverage.out -require-all
```

## Go-Specific Conventions

1. **Table-driven tests:** Prefer `[]struct{ name string; ... }` with `t.Run(tc.name, ...)` for boundary and role-matrix cases.
2. **Money as integer paise (`int64`):** Never use `float64` for rupee/paise math, percentages without explicit integer/bps rounding, or totals. Test zero, negative, overflow-adjacent, and exact-match cases (e.g., cash payment exact due amount).
3. **PostgreSQL integration over mock SQL:** Use real PostgreSQL (`REQUIRE_DB=1`) for `internal/postgres/` queries, transactions, constraints, triggers, and `SELECT ... FOR UPDATE` locking. Check `scripts/sql/ledger_controls_test.sql` when touching ledger tables or triggers.
4. **Migrations:** Make `migrations/*.sql` safe to run via `go run ./cmd/migrate/` and test idempotency/constraints on PG17.
5. **Authorization & tenant isolation:** Every new/changed handler route must verify role, capability grant, and property/tenant scope (`internal/requestscope`). Update/verify `TestRouteRoleAuthorizationMatrix` when adding routes.
6. **Error contract:** Return domain-qualified codes matching `internal/apierr/error-codes.json` and `CONTRACT.md` (no ad-hoc bare strings for client-handled errors).
7. **Concurrency & idempotency:** Test duplicate transaction IDs, duplicate Cashfree webhooks, and concurrent state transitions under `-race` with real transactions.
8. **No silent skips:** Never rely on `t.Skip` when DB tests should run; CI enforces `go run ./scripts/audit_skips.go`.
9. **Context propagation:** Pass `ctx` through DB/HTTP calls; assert no leaked goroutines or dangling transactions.
