# Auth And Authorization

Auth is two systems, not one. Authentication identifies the caller. Authorization decides what the caller can touch. Conflating them ships flaws like "anyone with a valid token is admin" or "the route guard passed so the data layer trusts the body".

## The Discipline

For any change that touches auth, answer five questions:

1. **AuthN:** how does the system know who is calling, and what does it trust to know that? Cookie? Bearer token? Mutual TLS? Signed request?
2. **AuthZ:** what is this principal allowed to do, on which resources, in which scope (tenant, project, property, row)?
3. **Enforcement point:** middleware, service, data layer (RLS), or several. Pick on purpose.
4. **Failure mode:** closed by default. A missing rule denies, never allows.
5. **Auditability:** every auth-relevant decision logs principal, scope, outcome, and trace ID.

If any of those are vague, you are about to ship a hole.

## AuthN: Identify The Caller

Pick the right mechanism for the relationship:

- **User in a web app:** server-side sessions, sliding expiry, absolute timeout. See `boring-by-default.md` for why sessions beat JWT here.
- **Mobile or single-page app calling your API:** session cookie (with proper CSRF protection) or short-lived bearer token with refresh rotation. Not "JWT forever".
- **Service-to-service inside your network:** mutual TLS, or short-lived service tokens with audience claims. Validate `iss`, `aud`, `exp`, `nbf` every time.
- **Third party calling your webhook:** signature header (HMAC over the body with a shared secret, or asymmetric per the provider). Constant-time compare. Reject replays via timestamp + nonce.
- **CLI or admin tool:** per-operator credential with an audit log of every action. No shared service account.

The mechanism is not the security; the discipline is. A session can be hijacked, a JWT can be stolen, mTLS can be misconfigured.

### Session Management (Beyond "Sessions Over JWT")

- **Sliding expiry:** extends on activity, capped at an absolute maximum.
- **Absolute timeout:** every session has a hard end. Sensitive flows (admin, payments) have a tighter one.
- **Device / IP awareness:** at least track them. Diff between issuance and use is a signal, not a verdict.
- **Logout that actually logs out:** the session row is deleted, not just the cookie.
- **Multiple sessions per user:** explicit policy. Allowed (with a list and a revoke), or one at a time. Pick.
- **CSRF:** for session cookies on state-changing requests, either `SameSite=Lax` with a doubled token, or per-form token. Decide once.

### Tokens Are Bearer Credentials

- Short-lived access tokens (minutes), with refresh rotation. Each refresh issues a new refresh token and invalidates the previous one. Replay detection signals theft.
- Refresh token in an `HttpOnly`, `Secure` cookie, scoped to the auth endpoint. Not in `localStorage`.
- Audience (`aud`) and issuer (`iss`) claims validated on every check, not just signature.
- Revocation list / token-version check at the auth server at sensible cadence.
- Never in URLs. `Authorization` header or cookie only. URL parameters leak into proxies, logs, browser history, and `Referer` headers.

### OAuth2 Sanity

- **Authorization Code + PKCE** for any app, native or web.
- **Implicit flow:** do not use.
- **Resource Owner Password Credentials:** do not use.
- **Client Credentials:** service-to-service only, never user-facing.
- **State parameter:** random, single-use, validated on callback.
- **Redirect URI allowlist:** strict, exact/carefully matched. No wildcards.

## AuthZ: Decide The Model

- **RBAC (role-based):** roles map to permission sets. Good for small finite role taxonomies.
- **ABAC (attribute-based):** policy evaluates `(subject, resource, action, environment)`. Use only when policy variation needs it.
- **ReBAC (relationship-based):** permissions follow graph relationships. Move here when relationship complexity makes RBAC bloat.

**Default:** start with RBAC plus per-resource ownership checks at the data layer.

## Enforcement Layers (Defense in Depth)

- **Middleware:** rejects unauthenticated requests, attaches the principal. Coarse.
- **Service layer / handler:** knows the business context, enforces "can this principal do this action".
- **Data layer:** the last line. Row Level Security (RLS) on Postgres, query-level tenant/property filter as a non-bypassable abstraction.

Multi-tenant by default belongs at the data layer. App filters fail open; the DB does not forget.

## Multi-Tenancy

- Tenant/property column `NOT NULL` on every row that has tenant data.
- RLS policies (Postgres) so a query without a tenant filter returns nothing.
- Tenant in the principal context, not in the request body. The caller never tells you which tenant they are; the auth says.
- Cross-tenant operations are admin operations: explicit, audited, scoped, time-bounded.
- Impersonation logged: tagged with real principal and impersonated tenant.

## Anti-Patterns

- Auth at the top, ignored at the bottom (BOLA/IDOR).
- Trusting JWT claims as final truth without re-checking current user state / revocation.
- `if user.is_admin` scattered everywhere instead of centralized checks.
- Auth header/token in a query parameter "for convenience".
- One shared service account for everything.
- `CORS *` with credentials.
- Login throttling per IP only, not per account.
- Weak forgot-password / magic-link flows (long-lived tokens, account enumeration, no rate limit).

## Quick Decision Guide

| Question | Default | Deviate when |
|---|---|---|
| User web auth | Server-side session, sliding + absolute timeout | Stateless edge, no central store |
| Mobile / SPA | Session cookie or short-lived bearer with refresh rotation | Pure stateless and short-lived |
| Service-to-service | mTLS or short-lived service tokens with audience | Single-instance trust domain |
| Webhook receive | Signed request, replay protection (timestamp + nonce) | Internal only |
| AuthZ model | RBAC + per-resource ownership at the data layer | ReBAC when the graph dominates |
| Multi-tenant enforcement | DB-level (RLS on Postgres) | Single-tenant or admin-only feature |
| Token location | `Authorization` header or `HttpOnly` cookie | Never URL |
| Logout | Delete the session row / bump revocation version | Never just the cookie |
| Admin actions | Audited, time-bounded, scoped per resource | Never blanket admin |

## `pg-go` Notes

- Current `CONTRACT.md` Rev 14 uses Firebase ID token exchange → 30-day app JWT (`Authorization: Bearer <jwt>`) with `token_version` revocation, RBAC, feature capability grants, property/tenant scoping (`internal/requestscope`), Postgres RLS (`scripts/sql/rls_coverage_test.sql`), and TOTP MFA for privileged sessions.
- Do **not** unilaterally change JWT lifetime, token format, or auth contracts without explicit approval and a coordinated `pg-react` compatibility plan.
- See also: `security-discipline.md`, `boring-by-default.md`, `think-before-coding.md`.
