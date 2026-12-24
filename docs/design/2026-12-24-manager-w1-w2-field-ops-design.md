# Technical Design: Manager W1 / W2 Field Operations (P0)

**Date:** 2026-12-24  
**Status:** `Draft — Architecture Approved (v7, Final Consistent Implementation Contract; Awaiting Explicit Code-Change Approval)`  
**Input Baseline:** [2026-12-24-pg-cashflow-discovery.md](../ux-discovery/2026-12-24-pg-cashflow-discovery.md) (`Approved (Direction) — Provisional Pending Research & Security Gates`)  
**Repositories Covered:** `pg-go` (backend) and `pg-react` (frontend)  
**Change Control:** Zero application code, schema, migration, or configuration changes are authorized by this document. Production launch remains **HOLD** until separate hard NO-GO gates close (`§10` of discovery baseline).

---

## 1. Scope & Boundary Alignment

| Tier | Included in This Design | Explicitly Excluded / Deferred |
|---|---|---|
| **P0 — W1 Kitchen** | Independent `kitchen.headcount` view; capability-gated flagged-inspections summary card (`inspections.write` required). | Meal-prep expense logging (`POST /manager/finance/meal-prep`). |
| **P0 — W2 Inspections** | Real-warden access to rooms/floors via new `/manager/{rooms,floors}` endpoints; keep mandatory photo-on-fail stepper (`inspection-new.tsx`). | Offline-first inspection queuing; changing mandatory photo-on-fail policy. |
| **P0 — W2 Meters** | Real-warden access to rooms/floors via new `/manager/{rooms,floors}` endpoints (`meters.tsx`). | New meter anomaly/pricing rules. |
| **P0 — W2 Violations** | Minimal active-tenant picker (`GET /manager/violation-tenants?q=...`); write-time active-tenant & property validation; `X-Property-ID` header; proper base64 error check. | Broader `tenants.view` access or full tenant directory. |
| **P0 — W2 Hazards** | Existing list + `Mark resolved` reliability, `X-Property-ID` hygiene, server-confirmed status updates, duplicate-submit guard, accessible error states, `>= 44×44 px` touch targets. | `open → in_progress → resolved` transitions, resolution notes/photos, staff assignment, bulk resolution, advanced filters (deferred beyond launch). |
| **Deferred — W3** | — | Interactive ADR-032 presets, capability lifecycle UI in `facility.tsx`, 7 unbuilt delegated manager screens (`slot-invites`, `tenants`, `dues`, `attendance/daily`, `finance/expenses`, `finance/meal-prep`, `payments/:id/refund/requests`). |

---

## 2. Verified Current-State Facts (Code Inspection)

| Area | Verified Code Reality | Impact |
|---|---|---|
| **Rooms & Floors 403** | `pg-react/src/routes/manager/inspection-new.tsx:66-74` and `meters.tsx:31-38` call `listOwnerRooms` (`GET /owner/rooms`) and `listOwnerFloors` (`GET /owner/floors`). `pg-go/internal/api/router_api.go:63` locks `/api/owner/*` to `auth.RequireOwner(...)`. `router_manager.go` has no room/floor routes. | Real wardens (`role: "manager"`) hit `403 Forbidden` with empty dropdowns. |
| **`RequireAnyCapability` Semantics** | `pg-go/internal/auth/capability.go:56-107` implements true **OR semantics** (`if hit.ok { allowed = true; break }`). Owners bypass capability checks (`lines 75-78`); managers without `claims.PropertyID` receive `403`. | Safe to use `capOf("inspections.write", "meters.write")` directly without chaining middleware. |
| **Kitchen Unconditional Inspections Call** | `pg-react/src/routes/manager/kitchen.tsx:41-45` unconditionally fetches `GET /manager/inspections`, which requires `inspections.write` (`router_manager.go:23`). | Kitchen-only managers see a `403` error banner on their default landing screen. |
| **Violations UUID & Write Validation** | `pg-react/src/routes/manager/violations.tsx:91-106` requires manual raw `Tenant ID` UUID typing. `logManagerViolation` (`src/api/gamification.ts:225-236`) omits `X-Property-ID`. `ManagerLogViolation` (`pg-go/internal/api/handlers_gamification.go:629-635`) checks `tenant.PropertyID == *claims.PropertyID` but **does not check active tenancy status** and **ignores `base64.StdEncoding.DecodeString` error** (`line 639`). | Poor field UX (cannot memorize UUIDs); inactive/vacated tenants in the same property could be targeted via raw POST; corrupt base64 silently dropped. |
| **Owner Access, Property Context & `ManagerMyCapabilities`** | `pg-go/internal/api/router_api.go:67-68` wraps `/api/manager/*` with `auth.RequireManagerOrOwner(...)` followed by `h.ResolveOwnerPropertyScope()` (`handlers_owner.go:350-395`), which verifies `property_owners` membership rather than trusting JWT/`X-Property-ID` alone. **Edge cases:** (a) if both header and query are empty AND `claims.PropertyID == nil`, `ResolveOwnerPropertyScope()` calls `c.Next()` without setting property scope; (b) `ResolveOwnerPropertyScope()` prefers `X-Property-ID` over `?property_id=` without rejecting mismatches; (c) `handlers_manager_capabilities.go:10-32` returns `{ "capabilities": [] }` for Owners unless rows exist. | Handlers must fail closed without an active property, reject header/query mismatches, and return explicit `is_owner: true` so `ManagerShell` never misreads an Owner's empty list as zero permissions. |
| **Hazards Property Context & Idempotency** | `listManagerHazards` (`src/api/gamification.ts:206-214`) sends `X-Property-ID` + `?property_id=...`; `resolveManagerHazard` (`lines 216-223`) **omits `X-Property-ID`**. `ManagerListHazards` (`handlers_gamification.go:753-759`) validates query `property_id` vs `claims.PropertyID`; `ManagerResolveHazard` (`line 772`) uses `propertyIDFromClaims(c)` and checks `hz.PropertyID == pid`. `ResolveHazardWithRole` (`line 803-810`) returns `domain.ErrHazardAlreadyResolved` (`409 Conflict`). `hazards.tsx:64` button height is `h-10` (`40px`, below the `44px` minimum target). | Contract inconsistency between query param vs header; non-idempotent conflict on concurrent/retried resolve; touch target 4px below spec. |

---

## 3. Proposed API Contracts (`pg-go`)

All new routes mount inside `manager` in `pg-go/internal/api/router_manager.go` using existing `capOf(...)` (`auth.RequireCapability` / `auth.RequireAnyCapability`). Zero database migrations required.

### 3.0 Canonical Authoritative Property-Scope Contract (Applies to All 12 W1/W2 Endpoints)

**Every** property-scoped W1/W2 endpoint listed in `§4.3` — **all 12 routes**:
`GET /api/manager/me/capabilities`, `GET /api/manager/kitchen/headcount`, `GET /api/manager/inspections`, `POST /api/manager/inspections`, `POST /api/manager/inspections/items/:id/resolve`, `GET /api/manager/rooms`, `GET /api/manager/floors`, `POST /api/manager/meter-readings`, `GET /api/manager/violation-tenants`, `POST /api/manager/violations`, `GET /api/manager/hazards`, and `POST /api/manager/hazards/:id/resolve` — MUST consume the **same middleware-resolved trusted property ID** through `propertyIDFromClaims(c)` (`internal/api/handlers_public.go:1268-1279`):

| Caller | Authoritative Property Source |
|---|---|
| **Manager** | Validated `claims.PropertyID` (set into `requestscope` by `propertyIDFromClaims(c)`) |
| **Owner** | Property ID resolved by `ResolveOwnerPropertyScope()` (`handlers_owner.go:350-395`) after verifying `property_owners` membership — works even when `claims.PropertyID` is `nil` |
| **Either Role** | Fail closed (`403 apierr.CodeAuthNoPropertyScope`) when no active property context is resolved; reject (`403`) if `X-Property-ID` and/or `?property_id=` disagree with the resolved property ID or with each other |

- **`X-Property-ID` and `property_id` are consistency assertions, never authorization credentials.**
- **`is_owner: true` is a capability bypass only, never a property-access bypass.**
- All DB filters, transaction queries, and RLS context MUST use that exact resolved `pid`.

### 3.1 `GET /api/manager/rooms`
- **Authorization:** Authenticated `manager` (or `owner` capability bypass) + `RequireAnyCapability("inspections.write", "meters.write")` (OR semantics).
- **Property Scoping:** Canonical contract (`§3.0`). Filter DB query by resolved `pid` with RLS intact.
- **Response (`200 OK` — minimal field-ops DTO, never reusing full Owner DTO):**
```json
{
  "rooms": [
    {
      "id": "room-uuid",
      "label": "Room 101",
      "floor_id": "floor-uuid",
      "room_number": "101"
    }
  ]
}
```
- **Empty State:** `200 OK` with `{ "rooms": [] }`.

### 3.2 `GET /api/manager/floors`
- **Authorization:** Authenticated `manager` (or `owner` bypass) + `RequireAnyCapability("inspections.write", "meters.write")` (OR semantics).
- **Property Scoping:** Identical to `GET /api/manager/rooms`.
- **Response (`200 OK` — minimal field-ops DTO):**
```json
{
  "floors": [
    {
      "id": "floor-uuid",
      "label": "First Floor"
    }
  ]
}
```
- **Empty State:** `200 OK` with `{ "floors": [] }`.

### 3.3 `GET /api/manager/violation-tenants?q=...`
- **Authorization:** Authenticated `manager` (or `owner` capability bypass) + `RequireCapability("inspections.write")`. Does **not** require `tenants.view`.
- **Rate Limiting:** Apply existing `h.UserOrIPRateLimit(...)` middleware (same pattern as `/api/search` at `router_api.go:77`) to prevent repeated directory enumeration.
- **Property Scoping:** Canonical contract (`§3.0`).
- **Query Params & Unicode-Aware Enumeration Controls:**
  - **Encoded URL query transport & malformed percent-encoding:** parse the raw URL query explicitly (via `url.QueryUnescape` on the raw query value — never silently ignoring `c.Query` parse errors). Reject **malformed percent-encoding** (e.g., `%ZZ`, trailing `%`) and raw percent-encoded `q` exceeding **1,024 bytes** with `400 Bad Request` (`apierr`). *(Permits 64 Telugu/Tamil/Kannada runes = 192 UTF-8 bytes = 576 percent-encoded bytes without rejecting valid Indic searches at the transport layer.)*
  - **Decoded UTF-8 validity & byte limit:** reject invalid UTF-8 (`!utf8.ValidString(q)`) and decoded `len(q) > 256` UTF-8 bytes with `400 Bad Request` (`apierr`).
  - **Decoded, trimmed Unicode rune count (`utf8.RuneCountInString(strings.TrimSpace(q))`):**
    - `< 2` runes: return `200 OK` with `{ "tenants": [] }` (never dump the first 20 tenants on an empty query).
    - `> 64` runes: deterministically reject with `400 Bad Request` (`apierr`) — **never silently truncate**.
  - Escape SQL `LIKE` wildcard characters (`\`, `%`, `_`) before parameterized `ILIKE` search across tenant full name and room label (zero string interpolation).
  - Bounded limit: **max 20 rows** (hard-capped server-side regardless of client input).
- **Canonical Eligibility Filter:** Return **only active tenants** per canonical domain rule (`domain.TenantStatusActive == "active"`, `internal/domain/tenant.go:14`) currently belonging to the resolved `pid`. Exclude `pending_allocation`, waitlisted applicants, `vacated` tenants, and tenants from any other property.
- **Response (`200 OK` — minimal DTO only):**
```json
{
  "tenants": [
    {
      "id": "tenant-uuid",
      "full_name": "Tenant Name",
      "room_label": "Room 101"
    }
  ]
}
```
- **Explicit Data Minimisation & Client Hygiene:** Never return phone numbers, email, KYC status, Aadhaar-derived fields, dues, payment history, or guardian details. Frontend must **not** persist picker results in `localStorage` or analytics, and must clear cached picker queries on logout and property switch.
- **Empty State:** `200 OK` with `{ "tenants": [] }`.

### 3.4 `GET /api/manager/me/capabilities` (Unambiguous Owner Bypass)
- **Authorization:** Mounted inside `manager` (`auth.RequireManagerOrOwner` + `ResolveOwnerPropertyScope`, `router_api.go:67`).
- **Owner Property Resolution (`handlers_owner.go:350-395`):**
  - Existing `ResolveOwnerPropertyScope()` verifies `property_owners` membership before authorizing an Owner for the requested property — never trusting `X-Property-ID` alone.
  - All W1/W2 handlers must **fail closed** if no active property is resolved (when header, query param, and `claims.PropertyID` are all absent -> reject `400`/`403`) and **reject (`403`)** if `X-Property-ID` and `?property_id=` are both present and disagree.
- **Unambiguous Response Shape (`handlers_manager_capabilities.go`):**
  - For Owners (`claims.Role == domain.RoleOwner`): return **exact** shape — do **not** manufacture manager capability grants for Owners:
```json
{
  "capabilities": [],
  "is_owner": true
}
```
  - For Managers (`claims.Role == domain.RoleManager`): return `{ "capabilities": [...activeCaps], "is_owner": false }`.
- **Integration Test Required:** Confirm parent `RequireManagerOrOwner` + `ResolveOwnerPropertyScope` passes Owners through for owned property A, rejects property B (`403`), and fails closed without an active property selection.

### 3.5 Existing Write-Route Hardening (No Breaking Contract Change)
- **`POST /api/manager/violations` (`ManagerLogViolation`):**
  1. **Property Scoping:** Canonical contract (`§3.0`).
  2. **Pre-parse HTTP request body cap:** Wrap `c.Request.Body` with `http.MaxBytesReader(c.Writer, c.Request.Body, 3<<20)` (**3 MiB** exact cap) **before** JSON decoding (`ShouldBindJSON`). Map `*http.MaxBytesError` explicitly to **HTTP `413 Request Entity Too Large`** (`apierr`).
  3. **Atomic, race-safe tenancy validation:** Inside the violation-creation DB transaction, lock/revalidate the target tenant row using canonical tenancy status (`status = 'active'` per `domain.TenantStatusActive` AND `property_id = pid`, e.g., `SELECT ... FOR SHARE` or conditional insert) so a tenant cannot be vacated between picker selection and submission.
  4. **No existence disclosure:** Return a **generic** `404` / invalid-target `apierr` response for both cross-property and ineligible (`vacated` / `pending_allocation`) tenant IDs.
  5. **Strict evidence limits & validation (matching repo 2 MiB standard in `handlers_join.go:61` & `handlers_pay_reports.go:21`):**
     - **Max encoded base64 length (checked BEFORE decoding):** `2,796,204` bytes (`4 * ceil(2 MiB / 3)`). Reject larger with HTTP `413` (`apierr`).
     - **Max decoded image size:** `2 << 20` bytes (**2 MiB**). Reject larger with HTTP `413` (`apierr`).
     - **Allowed image formats:** `image/jpeg`, `image/png`, `image/webp` verified via magic bytes / `http.DetectContentType` (reject mismatches or decode errors with HTTP `400`).
     - Never silently ignore `base64.StdEncoding.DecodeString` errors.
- **`GET /api/manager/hazards` & `POST /api/manager/hazards/:id/resolve`:**
  1. Preserve existing capability check (`RequireAnyCapability("complaints.respond", "inspections.write")`).
  2. **Property Scoping:** Canonical contract (`§3.0`). Preserve `?property_id=` on `GET /api/manager/hazards` and send `X-Property-ID` on both list and resolve from `pg-react`. Reject (`403`) if header, query param, or resolved `pid` disagree.
  3. **Atomic, transactional, idempotent resolution:**
     - **Invariant:** The status `UPDATE` and the resolution audit-event `INSERT` MUST commit in the **same database transaction**. If audit-event insertion fails, the status change MUST roll back.
     - Use atomic conditional update:
       ```sql
       UPDATE ... SET status = 'resolved', resolved_by = $3, resolved_at = NOW()
       WHERE id = $1 AND property_id = $2 AND status IN ('open', 'in_progress');
       ```
     - First successful terminal transition wins. If the conditional `UPDATE` affects **0 rows**, re-read strictly scoped by **`WHERE id = $1 AND property_id = $2` (resolved `pid`)**:
       - Missing or cross-property hazard -> return generic `404` (**never** disclose state across properties).
       - `current.Status == "resolved"` -> return `200 OK` `{ "status": "resolved", "already_resolved": true }`.
       - `current.Status == "rejected"` -> return `200 OK` `{ "status": "rejected", "already_terminal": true }` (**never** mislabel a rejected hazard as `already_resolved: true`).
       - In both terminal cases, never overwrite original `resolved_by` / `resolved_at` or insert duplicate audit records.
     - **P0 UI action:** Keep the frontend button strictly as `Mark resolved` (preserve any existing backend `rejected` support only for API backward compatibility; do not introduce new terminal actions in P0 UI).

---

## 4. Authorization & Capability Architecture (`pg-react`)

### 4.1 Single Shared Capability Fetch in `ManagerShell`
- Fetch `GET /api/manager/me/capabilities` **once** inside `ManagerShell` (`pg-react/src/components/layout/ManagerShell.tsx`) and expose via a shared hook/context (e.g., `useManagerCapabilities()`).
- **Non-blocking:** Do **not** block rendering the shell while capabilities load.
- **Owner Bypass:** Treat `is_owner === true` from `GET /api/manager/me/capabilities` as full access across `/manager/*` routes — never interpret an empty `capabilities` array as zero permissions when `is_owner === true`.
- **Fail closed for optional features:** While capabilities are loading or if the capability query fails, **do not** fetch `/api/manager/inspections` or display optional capability-gated cards/links.
- **Invalidation & Revocation Visibility (Cross-Session):** Because there is **no real-time push mechanism**, do **not** claim instantaneous revocation visibility. Instead:
  1. Refresh capabilities on **window focus** (`refetchOnWindowFocus: true`).
  2. Use a **single-flight / deduplicated** refresh triggered **only** when a response has HTTP `403` **AND** the dedicated machine-readable error code **`auth.capabilityDenied`** (`apierr.CodeAuthCapabilityDenied`, to be added to `pg-go/internal/apierr/error-codes.json` and `pg-react` parity when implementation begins, returned solely at `internal/auth/capability.go:150` when `!allowed`). *(Note: `internal/auth/capability.go:150` currently emits generic `auth.forbidden`, which overlaps property-scope denials; adding `auth.capabilityDenied` separates capability denial from `auth.noPropertyScope` and `auth.forbidden` property-scope errors, which MUST **never** trigger a capability refresh.)*
  3. **Exclude `GET /api/manager/me/capabilities` itself** from triggering refresh recursion.
  4. **Never automatically replay** the failed mutation after refreshing capabilities.
  5. Remove restricted nav links/controls immediately once the refreshed capability response arrives.
  6. Invalidate on property switch, manager/session change, and local grant/revocation events.
- **Backend remains authoritative:** Frontend gating improves UX; every API endpoint independently enforces its capability check.

### 4.2 Direct Route-Level Capability Gate & Navigation Visibility Matrix

Add a shared route-level gate component (e.g., `<RequireManagerCapability>`) wrapping each screen so **bookmarked or manually typed URLs** are gated identically to nav links. When capabilities are **loading** or **unauthorized**, do **not** dispatch the screen's protected queries; render an understandable restricted-access state instead of a raw `403` error.

| Screen / Route | Required Capability *(or `is_owner === true`)* | Direct URL & Nav Behaviour When Missing / Loading |
|---|---|---|
| Kitchen (`/manager/kitchen`) | `kitchen.headcount` | Do not fetch headcount/inspections; render restricted-access state. |
| Flagged-inspections summary card (`kitchen.tsx`) | `inspections.write` | **Do not fetch** `/manager/inspections` and hide card. |
| Inspections (`/manager/inspections`, `/new`) | `inspections.write` | Hide nav link; direct URL renders restricted-access state (zero protected queries). |
| Meter readings (`/manager/meters`) | `meters.write` | Hide nav link; direct URL renders restricted-access state (zero protected queries). |
| Violations (`/manager/violations`) | `inspections.write` | Hide nav link; direct URL renders restricted-access state (zero protected queries). |
| Hazards (`/manager/hazards`) | `complaints.respond` **OR** `inspections.write` | Hide nav link; direct URL renders restricted-access state (zero protected queries). |

### 4.3 Component-Level & Explicit Property-Header Changes (Target Scope)
**Every** property-scoped request used by the included W1/W2 screens MUST explicitly transmit the selected `propertyId` via the shared API client's **`X-Property-ID`** header (never assuming that passing `propertyId` into a helper automatically sends it), enabling Owners with `claims.PropertyID == nil` to operate consistently across `/manager/*`:

- `GET /api/manager/me/capabilities`
- `GET /api/manager/kitchen/headcount`
- `GET /api/manager/inspections`
- `POST /api/manager/inspections`
- `POST /api/manager/inspections/items/:id/resolve`
- `GET /api/manager/rooms` *(new)*
- `GET /api/manager/floors` *(new)*
- `POST /api/manager/meter-readings`
- `GET /api/manager/violation-tenants` *(new)*
- `POST /api/manager/violations`
- `GET /api/manager/hazards` *(plus existing `?property_id=` query parameter)*
- `POST /api/manager/hazards/:id/resolve`

1. **`src/api/gamification.ts`:**
   - Add `listManagerRooms(propertyId)`, `listManagerFloors(propertyId)`, `searchManagerViolationTenants(propertyId, q)`.
   - Pass `X-Property-ID` header on `logManagerViolation(body, propertyId)` and `resolveManagerHazard(hazardId, status, propertyId)`.
2. **`src/routes/manager/inspection-new.tsx` & `meters.tsx`:** Replace `listOwnerRooms`/`listOwnerFloors` with `listManagerRooms`/`listManagerFloors`.
3. **`src/routes/manager/kitchen.tsx`:** Gate `inspectionsQuery` with `enabled: !!propertyId && hasCap("inspections.write")` and render the flagged card only when `hasCap("inspections.write")`.
4. **`src/routes/manager/violations.tsx`:** Replace raw `Tenant ID` text input with a debounced searchable picker backed by `GET /manager/violation-tenants?q=...`, displaying `full_name` and `room_label` (opaque `id` stored internally; never ask warden to type a UUID). Pass `propertyId` on submit.
5. **`src/routes/manager/hazards.tsx`:** Pass `propertyId` to `resolveManagerHazard`; update UI only on server confirmation (no optimistic `"resolved"`); prevent duplicate clicks via `disabled={resolveMut.isPending}`; raise `Mark resolved` button height to `min-h-[44px]` (`h-11`); add accessible `role="alert"` / `role="status"` feedback and mobile-safe wrapping.

---

## 5. Threat Cases & Security Mitigations

| # | Threat / Failure Mode | Mitigation |
|---|---|---|
| **T1** | Manager without `inspections.write` or `meters.write` calls `/manager/{rooms,floors}` | `RequireAnyCapability("inspections.write", "meters.write")` returns `403`. |
| **T2** | Developer accidentally chains two `RequireCapability` middlewares (enforcing AND instead of OR) | Use single `capOf("inspections.write", "meters.write")` call; unit test single-cap managers explicitly. |
| **T3** | Cross-property spoofing via tampered `X-Property-ID` header or `property_id` query param | Server consumes canonical resolved `pid` from `propertyIDFromClaims(c)` (`§3.0`), rejects client-assertion mismatches with `403`, and enforces RLS in DB queries using `pid`. |
| **T4** | PII leakage via violation tenant picker (`phone`, `email`, KYC, dues) | Dedicated minimal DTO (`id`, `full_name`, `room_label`); capped at 20 results; server-side parameterized search. |
| **T5** | Client tampers with `tenant_id` on `POST /manager/violations` (other property, vacated, or pending tenant) | Independent server-side transactional validation checking both `tenant.property_id == pid` (canonical resolved `pid` from `§3.0`) AND active residency status (`domain.TenantStatusActive`). |
| **T6** | Corrupt or oversized `evidence_base64` on violation submission | Explicitly return `400` on decode error and keep existing image size/type limits enforced. |
| **T7** | Stale frontend capability cache after owner revokes a capability | Backend enforces live/fresh checks authoritatively; frontend invalidates on property/session changes and handles unexpected `403` cleanly. |
| **T8** | Duplicate or concurrent hazard resolution submissions (retries, second client, slow mobile network) | Frontend disables submit while pending (`isPending`) + backend atomic conditional `UPDATE` returns authoritative state idempotently without duplicate audit events or overwriting original actor/time. |
| **T9** | `kitchen.tsx` fires unauthorized `/manager/inspections` request before capabilities finish loading | Fail closed: `enabled: !!propertyId && hasCap("inspections.write")`. |
| **T10** | Repeated directory enumeration via `GET /manager/violation-tenants` | Require `>= 2` chars, cap `q` at 64 chars, escape SQL `LIKE` wildcards, cap results at 20 rows, apply `UserOrIPRateLimit`, never persist picker results in `localStorage`/analytics. |
| **T11** | Owner acting in `/manager/*` loses UI controls due to empty `manager_capabilities` | Explicit `is_owner: true` in `GET /manager/me/capabilities` + integration test confirming `RequireManagerOrOwner` passes Owners through. |

---

## 6. Acceptance Criteria

### W1 Kitchen & Shared Capabilities
- Manager with `kitchen.headcount` only sees breakfast/lunch/dinner counts and fires **zero** requests to `/manager/inspections`.
- Manager with `kitchen.headcount` + `inspections.write` sees both headcount and flagged-inspections summary.
- Manager with `inspections.write` only sees inspections features; kitchen headcount is hidden.
- Manager with neither capability sees no unauthorized kitchen or inspection controls.
- If `/manager/me/capabilities` fails, optional inspection features fail closed with zero false `403` calls.

### W2 Inspections & Meters
- Manager with `inspections.write` only -> `GET /manager/rooms` & `/floors` return `200`.
- Manager with `meters.write` only -> `GET /manager/rooms` & `/floors` return `200`.
- Manager with both -> `200`; manager with neither -> `403`.
- Manager requesting another property -> `403`.
- Empty property -> `200` with empty arrays `[]`.
- Existing `/owner/rooms` and `/owner/floors` remain unchanged.

### W2 Violations
- Manager with `inspections.write` (and **without** `tenants.view`) can search and pick an active tenant via `full_name` + `room_label`.
- Pending, waitlisted, vacated, and cross-property tenants never appear in picker results and are rejected on `POST /manager/violations`.
- Manager without `inspections.write` receives `403` on both picker and POST.
- Picker returns strictly `{ id, full_name, room_label }` capped at 20 results.
- Invalid `evidence_base64` returns `400`.
- No raw UUID input is ever shown to the warden.

### W2 Hazards
- Listing and resolving hazards send `X-Property-ID` and are strictly property-scoped (`403` on mismatch).
- `Mark resolved` updates UI only after server confirmation; errors display clearly (`role="alert"`) and leave hazard unresolved.
- Repeated taps while pending do not dispatch duplicate mutations.
- Primary touch target is `>= 44×44 px` and usable at `320px–390px` viewport width.

### Additional Cross-Cutting Acceptance Tests (Mandatory)

| Test | Expected Result |
|---|---|
| **Owner with `claims.PropertyID == nil` selects owned property A** | Frontend sends `X-Property-ID: A` on **all 12** W1/W2 property-scoped routes (`me/capabilities`, `kitchen/headcount`, `inspections` GET/POST/resolve, `rooms`, `floors`, `meter-readings`, `violation-tenants`, `violations`, `hazards` GET/resolve); `ResolveOwnerPropertyScope()` verifies `property_owners` and all succeed |
| **Owner selects unowned property B** | Rejected (`403`) by `ResolveOwnerPropertyScope()` |
| **Owner sends request with no active property selection** | Fails closed (`403 apierr.CodeAuthNoPropertyScope`); no property-unscoped data returned |
| **Unauthorized manager opens bookmarked direct URL** | `<RequireManagerCapability>` blocks protected queries and displays restricted-access state (no raw `403`) |
| **Violation request at exact body/image limit & +1 byte** | Exactly `3 MiB` body / `2 MiB` decoded passes size check; `+1 byte` returns HTTP `413` (`*http.MaxBytesError` mapped cleanly) **before** JSON/base64 decoding |
| **Picker query percent-encoded Unicode (`te-IN`/`ta-IN`/`kn-IN`), malformed `%` escape & invalid UTF-8** | 64 Telugu runes (`192` UTF-8 bytes / `576` percent-encoded bytes via `encodeURIComponent`) **accepted**; malformed percent-encoding (e.g. `%ZZ`, trailing `%`), `> 1,024` encoded bytes, invalid UTF-8, `> 256` decoded UTF-8 bytes, or `65` runes deterministically rejected (`400`); `< 2` runes returns `[]` |
| **Hazard resolve hits `rejected`, missing, or cross-property hazard** | Zero-row re-read scoped by `(id, pid)`: `rejected` returns `{ "status": "rejected", "already_terminal": true }` (never `already_resolved: true`); missing/cross-property returns generic `404` |
| **Hazard audit-event insert fails during resolve** | Entire transaction rolls back; hazard stays `open`/`in_progress` with no partial state |
| **Capability refresh error code, recursion & mutation replay** | Single-flight refresh triggers **only** on `403` + `auth.capabilityDenied`; `auth.noPropertyScope` & property-scope `auth.forbidden` do **not** trigger refresh; `/manager/me/capabilities` excluded from recursion; failed mutation is **not** replayed automatically |
| **Capability revoked from another session** | Backend rejects (`403`); frontend refreshes capabilities on `403` and window focus and removes restricted controls |
| **`X-Property-ID` header and `property_id` query disagree** | Rejected (`403`) |
| **Header and query match authorized property** | Allowed (`200`) |
| **Tenant becomes vacated before violation submission** | Rejected inside transaction with generic invalid-target / not-found response |
| **Tenant from another property is submitted** | Generic rejection; zero cross-property existence disclosure |
| **Violation evidence exceeds encoded-size limit** | Rejected **before** base64 decoding |
| **Picker query `< 2` chars / wildcard characters (`%`, `_`, `\`)** | `< 2` returns `[]`; wildcards escaped literally; rate-limited |
| **Two clients resolve the same hazard concurrently** | Single authoritative resolution, single audit event, original actor/timestamp preserved; second request gets authoritative current state (`200`) |

---

## 7. Test Strategy

### `pg-go` Backend Tests (Unit + Integration)
- **OR-semantics middleware test:** Verify `RequireAnyCapability("inspections.write", "meters.write")` allows `inspections.write` only, `meters.write` only, and both; denies neither (`403`).
- **Property isolation & RLS tests:** Spoofed `X-Property-ID` / `property_id` returns `403` on `/manager/rooms`, `/manager/floors`, `/manager/violation-tenants`, `/manager/violations`, `/manager/hazards`, `/manager/hazards/:id/resolve`.
- **DTO minimality test:** Assert JSON response keys for rooms, floors, and violation-tenants contain **only** the approved minimal fields (no extra PII/owner fields).
- **Eligibility & tamper tests:** Verify pending/waitlisted/vacated/other-property tenants are excluded from `GET /manager/violation-tenants` and rejected on `POST /manager/violations`; verify corrupt `evidence_base64` returns `400`; verify search cap `<= 20`.
- **Regression:** Existing `/owner/rooms` and `/owner/floors` tests unchanged and green.

### `pg-react` Frontend Tests (Vitest + RTL)
- **`ManagerShell` capability context:** Loading state (fail-closed), error state (fail-closed), capability subsets (`kitchen` only, `inspections` only, both, neither), invalidation on property/session change.
- **`kitchen.tsx`:** Assert zero `/manager/inspections` calls for `kitchen.headcount`-only managers; summary visible for dual-cap managers.
- **`inspection-new.tsx` & `meters.tsx`:** Assert calls go to `/manager/{rooms,floors}` (zero calls to `/owner/{rooms,floors}`).
- **`violations.tsx`:** Search picker renders `full_name` + `room_label`, submits opaque `id` + `X-Property-ID`, shows empty state when no active tenants, never renders a raw UUID input.
- **`hazards.tsx`:** Sends `X-Property-ID` on list & resolve; server-confirmed transition only; failure keeps hazard unresolved and renders `role="alert"`; rapid double-click fires exactly 1 mutation; touch target class `>= 44px`.

---

## 8. Rollout & Verification Sequence (When Implementation Is Approved)

1. Implement `pg-go` endpoints + `ManagerLogViolation` hardening + Go tests (`go test ./internal/api/... ./internal/auth/...`).
2. Implement `pg-react` API helpers + `ManagerShell` capability context + screen updates + Vitest tests (`npm run lint && npx tsc --noEmit && npx vitest run`).
3. Verify real `manager` role manually across all 4 capability combinations (`kitchen`-only, `inspections`-only, `meters`-only, combined) on mobile viewport (`390×844`).
4. **Do not** treat closing W1/W2 as production launch clearance — separate hard NO-GO gates (`Neon vs PG-LIVE`, `CI-on-hold`, `PG17-2E/2F`, `REF-02`, `POUT-01`, `KYC-05/06`, `neondb_owner` rotation, authenticated live audit) remain in force.
