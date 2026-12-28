# Security Discipline

Security is not a milestone. It is the question asked of every diff: what does this expose, what does it trust, what could it leak.

## The Per-Change Audit

Before considering any change done, answer four questions about the diff:
1. **What does this expose?** New endpoint, new response field, new admin path, new accessible file.
2. **What does it trust?** Client inputs, token claims, headers, third-party payloads, env vars at startup.
3. **What can leak through it?** Logs, error messages, response bodies, stack traces, file paths in 404s.
4. **Is the default closed?** New resource requires explicit allow; new endpoint requires explicit auth; new field requires explicit allowlist for update/exposure.

## Deny By Default

- **New endpoint:** requires auth unless explicitly public.
- **New role / permission:** starts empty, grows by explicit grant.
- **New updateable field:** not mass-assignable unless explicitly allowlisted.
- **New CORS origin / CSP source:** rejected unless on the allowlist.
- **New third party:** HTTPS, signature verified, timeout set, error handling decided before first call.

## Common Failures By Context

**HTTP endpoints:**
- **BOLA / IDOR:** `/resource/:id` without enforcing ownership/property scope at the data layer.
- **Mass assignment:** binding request JSON directly onto DB models without an explicit field allowlist.
- **SSRF:** fetching user-supplied URLs without host allowlisting / private-IP blocking.
- **Open redirects:** redirecting to unvalidated URL parameters.
- **Parameter pollution:** unexpected arrays or duplicate query params; normalize and validate at boundary.

**Workers / consumers:**
- Executing untrusted payload data in shell/eval.
- Trusting webhook payloads without cryptographic signature verification and replay checks.
- Privilege escalation via unverified user/tenant IDs inside job payloads.

**Integrations:**
- Secrets in query strings/URLs.
- Skipped TLS verification (`InsecureSkipVerify: true`).
- Missing outbound HTTP timeouts (`http.Client{Timeout: ...}`).

**CLIs / admin scripts:**
- Running over-privileged on user-supplied paths; missing audit trail; inline secrets.

## Injection Across Layers

Parameterize everywhere:
- **SQL:** parameterized placeholders (`$1, $2` in `pgx`); never concatenate user input into SQL strings.
- **Shell:** `exec.Command(bin, arg1, arg2...)` with argument slice, never shell string interpolation.
- **HTML:** auto-escaping templates; avoid raw HTML injection.
- **Headers:** reject CR/LF (`\r`, `\n`) in user-controlled header values.

## Secrets and PII

- **Secrets:** never in code, commits, PRs, or logs. Load from env / secret manager. Redact `Authorization`, cookies, API keys, webhook secrets in loggers.
- **PII:** not in logs by default (structured redaction at the logger); never in client-facing error messages; encrypted in transit and at rest where required; honor deletion requests.

## Error Surfaces That Leak

- Generic external message, specific internal log.
- Never return raw `err.Error()`, SQL errors, or stack traces to HTTP clients.
- No "user not found" vs "wrong password" distinction (avoid account enumeration).
- Return `404` rather than `403` when hiding whether a foreign tenant's resource ID exists.

## Boring Security Headers

Default on web responses:
- `Strict-Transport-Security` (with `max-age` and `includeSubDomains` over HTTPS)
- `Content-Security-Policy` (no unsafe inline scripts where feasible, documented evolution)
- `X-Content-Type-Options: nosniff`
- `Referrer-Policy: strict-origin-when-cross-origin` or stricter
- Cookies: `Secure`, `HttpOnly`, `SameSite=Lax` (or `Strict` for sensitive flows)
- CORS: explicit origin allowlist, never `*` with credentials

## Quick Decision Guide

| Situation | Reflex |
|---|---|
| New endpoint | Auth required by default, explicit public allowlist |
| Per-ID resource access | Ownership/property check at the data layer (and RLS) |
| Update endpoint | Explicit allowlist of updateable fields |
| User-supplied URL | Allowlist hosts, block private/metadata IPs |
| Outbound call with credentials | Header (not URL), verify TLS, explicit timeout |
| Webhook receiver | Verify signature (constant-time), replay check, treat payload as hostile |
| Logging a request | Redact tokens, passwords, secrets, full PII |
| Error response to client | Generic + stable `code`; internal details only in structured logs |
| Crypto | Standard library / vetted library; never roll your own |
