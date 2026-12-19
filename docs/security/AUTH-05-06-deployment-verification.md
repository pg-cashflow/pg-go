# AUTH-05 & AUTH-06 — Deployment Verification Checklists

**Status:** Pending external Firebase Console and staging/production deployment verification.

---

## AUTH-05 — Firebase Phone Auth & OTP Abuse Controls

Repository evidence covers backend Firebase token-exchange rate limits (`internal/api/firebase_phone_limit.go`: 10 req/min, burst 15 per normalized phone) and IP rate limits (`internal/api/router_api.go`). The provider-side SMS-send and OTP-verification limits live in the Firebase / Google Cloud project and must be verified before production sign-off.

| Check | Where to Verify | Expected Configuration / Evidence | Status |
| --- | --- | --- | --- |
| Authorized domains allowlist | Firebase Console → Authentication → Settings → Authorized domains | Only production/staging domains (`localhost` removed or restricted to dev project) | [ ] Pending |
| Phone Auth SMS quota & daily cap | Firebase Console / Google Cloud Identity Platform → Quotas | Daily SMS spend/send cap configured; region allowlist restricted to target country (`+91`) if applicable | [ ] Pending |
| SMS pumping / Toll-fraud protection | Firebase Console → Authentication → Settings → SMS Pumping Protection | Enabled and set to block/challenge anomalous traffic | [ ] Pending |
| App Check enforcement | Firebase Console → App Check & backend `APP_CHECK_ENABLED=true` (enforcement derived from staging/production env) | ReCAPTCHA Enterprise / Play Integrity / App Attest enforced on web & mobile | [ ] Pending |
| reCAPTCHA Enterprise / invisible reCAPTCHA | Google Cloud Console → reCAPTCHA Enterprise | Score threshold & domain binding verified; no test keys in staging/prod | [ ] Pending |
| Billing & anomaly alerts | Google Cloud Billing → Budgets & Alerts | Alert configured for unexpected SMS/Identity Platform spend spikes | [ ] Pending |

---

## AUTH-06 — Multi-Replica Cache & Cross-Instance Revocation Verification

Repository evidence (`internal/auth/middleware.go:755–800` and `internal/config/validate.go:290–301`) enforces at startup that `AUTH_API_REPLICA_COUNT > 1` cannot be combined with `AUTH_CACHE_MODE=local`.

### Topology Matrix
| `AUTH_API_REPLICA_COUNT` | `AUTH_CACHE_MODE` | Startup Validation | Revocation Latency |
| --- | --- | --- | --- |
| `1` | `local` | Allowed | Bounded: 30s `tokenVersionCacheTTL`, 30s `tenantCacheTTL`, 10s `activeFamilyCacheTTL` (local revocations evict immediately) |
| `> 1` | `local` | **Rejected at startup** | N/A |
| `> 1` | `disabled` | Allowed | **Zero cross-instance staleness** (authoritative primary-DB lookup per request; DB outage fails closed `503`) |

### Staging / Production Verification Procedure
1. **Inspect deployed environment variables** on every API replica:
   - Confirm `AUTH_API_REPLICA_COUNT` matches the actual orchestrator replica count (e.g. Kubernetes/ECS/Cloud Run max instances).
   - Confirm `AUTH_CACHE_MODE=disabled` whenever `AUTH_API_REPLICA_COUNT > 1`.
2. **Cross-instance revocation test (2+ replicas behind load balancer):**
   - Authenticate User U on Replica A; capture access JWT `T1` and refresh cookie `R1`.
   - Call `POST /api/auth/logout` (or `POST /api/auth/revoke-sessions`) routed to Replica B.
   - Immediately send `POST /api/auth/refresh` with `R1` to Replica A → **must fail (401)** and not issue a new token.
   - Immediately send `GET /api/auth/sessions` with `T1` to Replica A → **must fail (401 `auth.accessRevoked`)** with zero 10s/30s grace window.
3. **Database-unavailable fail-closed test:**
   - With `AUTH_CACHE_MODE=disabled`, simulate DB connectivity loss on an authenticated request with a valid session → **must return HTTP 503 (`service.unavailable`)** (fail closed, never fall back to stale cache, never emit a false 401/403).
