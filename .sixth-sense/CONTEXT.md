# PG Cashflow Domain Context (`.sixth-sense/CONTEXT.md`)

> Living domain knowledge base for Sixth Sense workflows. **Not** a replacement for `CONTRACT.md`, `docs/` ADRs, `.ux-profile.md`, or `.sixth-sense/spec.md` — link to canonical sources instead of duplicating them.

## Canonical Sources

- **HTTP API Contract:** [CONTRACT.md](../CONTRACT.md) (Rev 14, route parity with `internal/api/router.go`)
- **Error Code Registry:** `internal/apierr/error-codes.json` (synced with `CONTRACT.md` and `pg-react` `npm run check:error-codes`)
- **UX / UI Standards:** [.ux-profile.md](../.ux-profile.md)
- **Embedded Web Shell Note:** [web/README.md](../web/README.md)
- **CI Gates:** [.github/workflows/ci.yml](../.github/workflows/ci.yml)

## Core Domain Invariants

1. **Money:** All monetary amounts are integer **paise** internally (₹15,000 = `1500000`). Avoid floating-point monetary calculations. Double-entry ledger conservation is verified by `TestE2EMoneyLifecycle_DoubleEntryConservation` (`make golden`) and `scripts/sql/ledger_controls_test.sql`.
2. **API Contracts:** Errors use `{ "error": "human message", "code": "domain.reason"? }`. Lists are wrapped in named envelopes (`{ properties }`, `{ tenants }`, `{ dues }`, `{ payments }`, etc.) per `CONTRACT.md`. `Accept-Language` drives deterministic BCP-47 locale resolution with `en-IN` default.
3. **Security & Isolation:** Firebase ID token exchanged for a 30-day app JWT; subsequent calls use `Authorization: Bearer <jwt>`. Authorization fails closed with RBAC, feature capability grants, property/tenant scoping (`internal/requestscope`), and token-version revocation. TOTP MFA protects privileged sessions.
4. **Architecture:** Go 1.26 modular monolith (`github.com/pg-cashflow/pg-go`, Gin v1.12, `pgx/v5`), Neon / PostgreSQL 17 (`pgvector/pgvector:pg17` in CI), Cashfree payment integration, Firebase Admin, WebPush/SMS/email.
5. **Repository & Frontend Boundaries:**
   - `pg-go/web/` — **frozen** minimal operator shell for local dev (vanilla HTML/CSS/JS: `index.html`, `app.js`, `styles.css`, `sw.js`). Production SPA builds live in `internal/web/dist/`.
   - `pg-react/` — **separate** sibling repository (React 19, TypeScript, Vite, TanStack Router, Vitest, `lucide-react`). Never assume it is embedded in `pg-go`.
6. **UX Conventions (from `.ux-profile.md`):** Stripe-inspired neutral surfaces, subtle 1px borders, single interactive accent; 60/30/10 colour budget; weights 400/500/600 only; `12px` text floor; 8pt/4pt grid; WCAG 2.1 AA; zero horizontal overflow at `375px`/`1280px`; `transform`/`opacity` motion with `prefers-reduced-motion`.

## Decision Log (Minimal)

| ID | Status | Summary | Reference |
|----|--------|---------|-----------|
| D-00 | Accepted | Tenant isolation architecture, fail-closed security, and route parity | `CONTRACT.md` (ADR-029 ref) |
| D-01 | Accepted | Ledger controls & double-entry integrity suite | `ci.yml` (ADR-015 / ADR-016 refs) |
| D-02 | Accepted | Project-local Sixth Sense installation with `opus-review: true` & `opus-routing: true`; production deployment remains on HOLD | `.sixth-sense/model-preferences.md` |

Use `domain-modeling` to add settled decisions after `roundtable` or `dylan-dog` Premortem.
