---
name: roundtable
description: Focused adversarial design interview to stress-test large or ambiguous requests before writing a spec or code. Persists settled decisions to .sixth-sense/CONTEXT.md via domain-modeling when appropriate.
---

# Roundtable

Use when a request is large, ambiguous, cross-layer, or touches money, auth, tenant isolation, or schema design. Skip for small, well-defined tasks or pure feasibility questions.

## Protocol

1. **Read context first:** Check `.sixth-sense/CONTEXT.md`, `CONTRACT.md`, and relevant code/tests before asking — never ask the user facts you can verify from the repo.
2. **Interrogate assumptions, not trivia:** Probe the decisions that actually change architecture or risk:
   - Exact domain rules and edge cases (money rounding/paise, partial payments, idempotency, retries).
   - Tenant/property scoping, RBAC role matrix, and fail-closed authorization.
   - Backward compatibility between `pg-go` API, `internal/apierr/error-codes.json`, and sibling `pg-react/`.
   - Whether `pg-go/web/` (frozen shell) should stay untouched.
   - Migration/rollback strategy and production-hold impact.
3. **Challenge with concrete failure scenarios:** e.g., "What happens if Cashfree retries this webhook concurrently?" or "What if a manager lacks the capability grant?"
4. **Keep rounds tight:** Group independent frontier questions together; state trade-offs and a clear recommendation for each.
5. **Persist settled decisions:** Ask (if not yet confirmed) whether to record decisions in `.sixth-sense/CONTEXT.md` via `domain-modeling` (`D-01`, `D-02`, ...), then hand off to `specifying-and-implementing`.

## Exit Criteria

Roundtable ends when there are no unresolved high-impact ambiguities and the user agrees on the approach. Only then draft `.sixth-sense/spec.md` and run `dylan-dog` Premortem.
