---
name: crossroad-stack
description: Repository-aware stack router for PG Cashflow. Detects whether files belong to Go backend (pg-go), frozen embedded vanilla web shell (pg-go/web/), or sibling React/Vite app (pg-react/), and loads the matching conventions.
---

# Crossroad Stack Router (PG Cashflow)

**Critical rule:** Always detect the actual files and repository being modified before selecting conventions. **Never** assume `pg-react` is embedded inside `pg-go` — `pg-go/web/` is vanilla HTML/CSS/JS.

## Stack Routing Table

| Target | Detected from | Conventions Reference | Build / Typecheck / Test |
|--------|--------------|----------------------|--------------------------|
| **Go Backend** (`pg-go`) | `.go`, `go.mod`, `cmd/`, `internal/`, `migrations/` | `test-driven-development/references/go.md` | `go vet ./...`, `go test -race ./...`, `REQUIRE_DB=1 go test -count=1 ./...` |
| **PostgreSQL / Migrations** (`pg-go`) | `migrations/*.sql`, `scripts/sql/*.sql`, `internal/postgres/` | `test-driven-development/references/go.md` + `specifying-and-implementing/references/migration.md` | `go run ./cmd/migrate/`, `scripts/sql/ledger_controls_test.sql` |
| **Embedded Web Shell** (`pg-go/web/`) | `web/index.html`, `web/app.js`, `web/styles.css`, `web/sw.js` | `test-driven-development/references/embedded-web.md` + `.ux-profile.md` | Frozen dev shell — no React/JSX/TS/Vite; manual browser check + UX audit |
| **Sibling Frontend** (`pg-react/`) | Separate repo: `pg-react/src/`, `.tsx`/`.ts`, `vite.config.*`, `package.json` | `test-driven-development/references/react.md` | `npm run lint`, `npm run check:error-codes`, `npm run test` (Vitest), `npm run build` |

## Cross-Layer Changes

When a task spans more than one layer (e.g., DB migration + Go handler + `CONTRACT.md` + `pg-react` client):

1. Apply each layer's conventions independently — do not leak React idioms into `pg-go/web/` or skip DB integration tests for handler-only mocks.
2. Check contract parity:
   - Money stays integer **paise** end-to-end.
   - Error responses preserve `{ "error": "...", "code": "domain.reason" }` and match `internal/apierr/error-codes.json` + `CONTRACT.md`.
   - List envelopes match `CONTRACT.md`.
3. `pg-go/web/` note: `web/README.md` marks `/app/` as a **frozen operator shell** for local dev only. Do not add new product features there unless explicitly requested. Production SPAs are built into `internal/web/dist/`.
