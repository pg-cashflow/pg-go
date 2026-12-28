# TDD Reference: Sibling Frontend (`pg-react/`)

**Repository boundary:** Apply these conventions **only** when explicitly working in the separate sibling `pg-react/` repository — never inside `pg-go/web/`.

## Stack

- React 19, TypeScript, Vite, TanStack Router, Vitest, `lucide-react`.
- Mirrors Go domain types in `packages/types/index.ts` (API source of truth is `pg-go/CONTRACT.md`).

## Verification Commands (run inside `pg-react/`)

```powershell
npm run lint
npm run check:error-codes   # compares against pg-go/internal/apierr/error-codes.json
npm run test                # Vitest
npm run build
```

## Conventions

1. **Test behavior, not implementation details:** Render components/routes and assert visible outcomes, accessibility roles, and API error handling (`code` → localized message).
2. **Money:** Keep amounts in integer paise from API; format only at presentation boundaries.
3. **Contract parity:** If Go API shapes or error codes change in `pg-go`, update `packages/types/index.ts` and re-run `npm run check:error-codes`.
4. **UX standards:** Follow `.ux-profile.md` (Stripe-like neutral surfaces, 1px borders, weights 400/500/600, 12px floor, WCAG 2.1 AA, `prefers-reduced-motion`).
