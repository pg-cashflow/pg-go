# PG Cashflow — Consolidated UX Discovery, `/goal` Outcome & `/grill-me` Audit

**Date:** 2026-12-24  
**Status:** `Approved (Direction) — Provisional Pending Research & Security Gates` *(product strategy and UX direction approved on 2026-12-24 after 3-stage product-owner review; does not constitute production readiness, legal compliance, security approval, or implementation completion)*  
**Repositories Inspected (Read-Only):** `pg-go` (branch `div_dev`) and `pg-react` (branch `div_dev`)  
**Supersedes / Refines:** Working draft `previous-draft-2026-12-24.md` (audited against actual source code, migrations, ADRs, audits, and verification reports across both repositories)

---

## Evidence Standard & Confidence Taxonomy

Every claim in this document is explicitly classified so that implemented code, engineering inferences, untested UX hypotheses, and open unknowns are never conflated. Passing unit, lint, or static parity tests proves **code contract integrity**, not real-user comprehension or usability.

| Label | Meaning | Allowed Basis |
|---|---|---|
| **`Verified Fact`** | Directly observed in current source code, database migrations, accepted ADRs, or executed live/CI audit logs in `pg-go` or `pg-react`. | Exact file path + symbol/line or executed report. |
| **`Engineering Inference`** | Logical consequence deduced from verified cross-repo code or policy behavior (for example, predicting a 404 or 403 UX dead-end where frontend calls a removed or gated backend route). | Two or more `Verified Fact` artifacts compared directly. |
| **`Hypothesis`** | Plausible user behavior, comprehension claim, or workflow expectation not yet validated with live participants. | `docs/UX_SESSIONS.md`, `docs/UX_VALIDATION.md`, `docs/BRAND_VOICE.md`. |
| **`Unknown`** | Missing empirical data (customer frequency, willingness to pay, device/network profile, live authenticated portal behavior, legal retention sign-off, external sandbox behavior). | Absence of primary research or unexecuted gate. |

### Evidence Inventory

| Discovery Artifact | What Exists in Repositories | What Is Missing | Treatment Here |
|---|---|---|---|
| Problem Brief (`/goal`) | `pg-react/docs/BRAND_VOICE.md`, `pg-go/docs/ARCHITECTURE.md`, `pg-go/docs/ROADMAP_PLAN.md`, `pg-react/docs/architecture/frontend-handoff.md` | Quantified operator time-loss, churn drivers, market sizing, pricing validation | Synthesized `/goal` brief; business impact remains `Hypothesis` / `Unknown` |
| Personas | Role guards (`src/router.tsx`), API route groups (`internal/api/router_*.go`), ADR-032 | Customer interviews, demographic/device telemetry, role overlap frequency | Provisional role-based archetypes only; zero invented demographics |
| Jobs to Be Done | Critical user-language journeys in `pg-react/docs/UX_VALIDATION.md`, module specs `pg-go/docs/modules/M*.md` | Customer importance/satisfaction survey or interview ranking | Reframed JTBD + internal heuristic Opportunity Assessment |
| User Journey Maps | Heuristic passes in `pg-react/docs/UX_SESSIONS.md` (2026-09-16), live public audit in `pg-go/docs/audits/UX_UI_AUDIT_REPORT.md` (2026-12-23), live routes/components | Live usability recordings for T1, T2, O1–O4, J1, W1–W3, PO1; authenticated live audit | Grounded in exact implemented routes/handlers/bugs + desired state targets |
| Telemetry Plan | Operational `/metrics` (`router_public.go`), rollups (`cmd/daily-rollup`, `cmd/financial-summary`, `cmd/kpi-snapshot`) | Frontend product analytics SDK, approved behavioral event schema, baseline funnels | Proposed measurement definitions + server/client collection methods + DPDP rules |
| Primary User Research | **None** (0 interviews, 0 surveys, 0 support logs, 0 session recordings) | All primary qualitative and quantitative user research | Explicitly flagged as missing; validation protocol prescribed in §9–§10 |

---

## 1. Problem Brief (`/goal`)

### `/goal` Definition Block

| `/goal` Dimension | Specification | Evidence Status |
|---|---|---|
| **Product Outcome** | Make PG Cashflow's core rent-collection, identity-onboarding, daily warden operations, and financial reconciliation workflows **production-ready and self-explanatory**—so tenants, owners, wardens, joiners, and Platform Ops operate over one authoritative, evidence-backed double-entry ledger with minimal user friction and zero silent data or money loss. | `Verified Fact` (framing in `pg-react/docs/BRAND_VOICE.md`, `pg-react/docs/CRAFT.md`, `pg-go/docs/ARCHITECTURE.md`) |
| **Target Users** | **Primary (P0):** Active PG Tenants (`role: tenant` with `tenant_id`) and PG Owners/Operators (`role: owner`).<br>**Secondary (P1):** Managers/Wardens (`role: manager`) and Pending Tenants / Joiners (`role: tenant`, `tenant_id == null`).<br>**Internal Operational Persona (P2):** Platform Operations (`role: platform_ops` — explicitly **not** an ordinary customer persona), plus the engineering/product delivery team closing release gates. | `Verified Fact` (`pg-react/src/router.tsx:168-281`, `pg-go/internal/api/router_api.go:53-119`) |
| **Measurable Success Criteria** | 1. First-time strangers complete **T1, O2, J1, W2** unaided in moderated silent tests (`<= 1` domain clarification, `0` UI coaching, declining pauses across sessions per `pg-react/docs/UX_VALIDATION.md`).<br>2. **Zero** cross-repo broken flows (`404`/`403` dead-ends, `/undefined` search routes, duplicate proof forms, dropped invite codes) across all 5 portals.<br>3. **100%** of mandatory release-blocking UX/a11y/CI/security gates closed (`L01–L07` and `01–18` P0–P2 findings in `UX_UI_AUDIT_REPORT.md`; `PG17-2E/2F`, `CI-RACE-LINUX`, `REF-02`, `POUT-01`, `KYC-05/06`, authenticated portal live audit). *(Post-launch P3 polish notes `20–23` are tracked separately and are **not** launch blockers.)*<br>4. **Verified Due Resolution Rate** and unmatched-claim/reconciliation-exception SLAs tracked without unexplained period-close discrepancies (`pg-go/docs/finance_roi.md` §4). | `Proposed` target combining `pg-react/docs/UX_VALIDATION.md` & `pg-go/docs/audits/chunk2-5-closure/CHUNK2_5_VERIFICATION_REPORT.md` |
| **Scope** | Cross-repo UX discovery, `/goal` framing, `/grill-me` assumption interrogation, and prioritized remediation planning across `pg-go` (Go 1.26 modular monolith + PostgreSQL) and `pg-react` (React 19 + Vite + TanStack Router PWA). Strictly read-only except authoring this discovery document. | `Verified Fact` (`ORIGINAL_REQUEST.md`) |

### The Problem Being Solved

PG hostel operators currently coordinate bed allocation, rent dues, UPI/cash collections, screenshots, identity checks, utility sub-meters, meal headcounts, and staff payouts across informal registers and WhatsApp messages (`pg-react/docs/BRAND_VOICE.md`). *(Epistemic note: this registers/WhatsApp problem framing is documented product positioning, **not** independently validated customer research.)* Because payment evidence and tenancy status sit in separate conversations, tenants cannot tell whether a payment has been verified, owners must manually match screenshots and bank statements, wardens lack structured mobile workflows with enforceable evidence, and financial errors create reconciliation drift.

### Core Architecture Distinction (One Record ≠ One Interface)

- **One authoritative financial and property record across roles:** Dues, payment claims, verified settlements, allocations, deposits, and period closes share one server-authoritative property-scoped ledger (`pg-go`).
- **Different role-specific experiences, permissions, and actions:** A unified ledger does **not** imply a single interface or unrestricted data visibility. Each role (`tenant`, `owner`, `manager`, pending joiner, `platform_ops`) operates through its own shell, routes, and strictly enforced backend authorization boundary.

### Core Problem Hypothesis

> **`Hypothesis`:** When rent dues, payment proof, identity verification, room occupancy, and daily floor operations share one property-scoped, server-authoritative ledger with role-specific mobile-first interfaces, tenants stop calling to confirm receipt, owners close collections and monthly tie-outs faster without memory work, and wardens complete field duties reliably—provided navigation labels, state transitions, and capability boundaries match how first-time users actually think.

### Evidence & Gaps

- **`Verified Fact`:** Both codebases already implement extensive financial, security, and operational machinery—integer-paise double-entry ledgers, triple-path `dues` locking (`ADR-006`), Universal Lock Hierarchy (`ADR-008`), hybrid refund dispatch (`ADR-037`), two-person payout maker-checker (`ADR-009`), delegated manager capabilities (`ADR-032`), slot invites (`ADR-033`), and low-friction KYC (`ADR-005`).
- **`Verified Fact`:** Public-route Chrome audits (`pg-go/docs/audits/UX_UI_AUDIT_REPORT.md`, 2026-12-23) measured real rendering/accessibility defects (`2.35:1` dark CTA contrast, `54px–64px` mobile horizontal overflow, English-only prerendered Indic landing pages, missing `<main>`/skip links, and a previously crashing `/login` when `VITE_FIREBASE_APPCHECK_KEY` was absent).
- **`Unknown`:** There is zero primary evidence quantifying how often target owners lose money or time in registers/WhatsApp, whether first-time users understand terms like `"Passbook"` and `"UTR"`, or how authenticated portals perform under real sign-in across target Indian Android/iOS devices and mobile networks.

---

## 2. Personas (Provisional, Role-Based)

These are **provisional role archetypes** grounded strictly in `pg-go` authorization boundaries and `pg-react` routes/shells. No demographic attributes (names, ages, incomes, cities, or fabricated quotes) are invented, and materially distinct roles (Owner vs. Manager vs. Platform Ops; Active Tenant vs. Pending Joiner) are kept strictly separate.

### P0 — Active Tenant / Resident (`role: "tenant"`, `tenant_id != null`)

- **System Footprint (`Verified Fact`):** `TenantShell` (`pg-react/src/components/layout/TenantShell.tsx`), `TenantBottomNav` (`Home`, `Dues`, `Passbook`, `Perks`, `Meals`), routes `/tenant`, `/tenant/{dues,payments,rewards,community,profile,pay-return,kyc/return}`; API group `/api/tenant/*` (`pg-go/internal/api/router_tenant.go`).
- **Environment & Device Reality:** Phone-first (`max-w-[480px]` design target in `DESIGN_SYSTEM.md`), 4 locales (`en-IN`, `te-IN`, `ta-IN`, `kn-IN`), intermittent connectivity (aggregate-only 1h opt-in `passbookCache.ts`), Cashfree modal or WebView return checkout (`ADR-017`).
- **Primary Goals:** Know exact rent/utility dues, pay via UPI/Cashfree or submit UTR proof, confirm owner verification (and eventually access formal receipts) without calling the owner, manage KYC status/consent, and participate in meals/hazards/disputes/rewards.
- **Documented Friction & Risks:**
  - *IA & Payability (`Verified Fact` / `Hypothesis`):* Earlier bottom-nav `"Pay"` routed to history (`/tenant/payments`) and was renamed to **`Passbook`** on 2026-09-16 (`UX_SESSIONS.md`); live retesting with strangers has not occurred.
  - *Missing Receipt Download UI (`Verified Fact`):* `pg-go` implements `GET /tenant/payments/:id/receipt` (`router_tenant.go:38`, `handlers_tenant.go:249`), **but `pg-react` never calls it and has zero receipt download UI** (`pg-react/src/api/tenant.ts:1-54`; `pg-react/src/routes/tenant/payments.tsx:1-123` only copies raw reference IDs).
  - *Duplicate Proof Form Bug (`Verified Fact`):* In Cashfree mode (`PayPanel.tsx:320-335` and `446-468`), clicking `"Paid, not showing?"` renders **two identical `<ProofUploadForm>` components simultaneously**.
  - *Split KYC Enforcement (`Verified Fact` / `Engineering Inference`):* `TenantShell.tsx` omits `TenantKYCOnboardingGate`, letting unverified tenants open `/tenant/community` and `/tenant/rewards`, where `router_tenant.go:53-73` returns `403 auth.forbidden`, causing 6 failing queries on `/tenant/community` and silent 403s on dashboard `getTenantPoints`.
  - *Guardian & Minor Dead-End / Misleading Copy (`Verified Fact`):* `PayPanel.tsx:177-227` renders static banners for `GUARDIAN_CONSENT_REQUIRED` / `AGE_VERIFICATION_REQUIRED` with no actionable link, and omits `MINOR_NOT_SUPPORTED` (`payable.go:23-25`, `handlers_pay_checkout.go:175-186`), causing verified minors to fall through to `"Already paid or waived"`.
  - *Global Search 404 (`Verified Fact`):* Selecting any API search hit in `Cmd+K` (`GlobalSearch.tsx:85-95`) navigates to `"/undefined"` because `handlers_search.go:118-126` returns no `path` field.
- **Design Implications:** Keep payment initiation on `Dues`, keep history on `Passbook`, wire `/tenant/payments/:id/receipt` if formal receipts are promised, keep payment status strictly server-authoritative (never optimistic `"Paid"` or misleading `"Already paid or waived"` on minor blocks), fix duplicate fallback forms and Global Search paths, and align unverified-tenant UI state with backend `RequireKYCOnboardingPassed`.

### P0 — PG Owner / Operator (`role: "owner"`)

- **System Footprint (`Verified Fact`):** `AppShell` (`RequireOwner`), `BottomNav` (`Home`, `Dues`, `UTRs`, `Tenants`, `More`), 15-item sidebar, routes `/owner/{dashboard,joins,kyc,reports,tenants,dues,payments,payouts,attendance,reconciliation,events,more,reminders,facility}` + 9 `/owner/finance/*` routes (`router.tsx:413-595`); `/api/owner/*` (`router_owner.go`).
- **Environment & Device Reality:** Uses both desktop (reconciliation, statements, P&L/tie-out, bulk setup) and mobile (quick UTR approval, WhatsApp reminders, walk-in joins).
- **Primary Goals:** Track occupancy and unpaid dues, send T-3/overdue reminders, verify UTR claims and bank statements, onboard/activate/vacate tenants with prorated deposit netting, delegate safely to wardens, and prepare payouts and monthly period closes with zero unexplained variance.
- **Documented Friction & Risks:**
  - *Three Adjacent Money Lists & Missing Bulk Cash UI (`Hypothesis` / `Verified Fact`):* `Dues` vs `UTRs` (`/owner/reports`) vs `Payments` (`/owner/payments`) plus `/owner/finance/unapplied-receipts` and `/owner/finance/refunds` create cognitive overlap; `"UTRs"` may confuse non-technical owners (`UX_SESSIONS.md`). Additionally, `pg-go` implements `POST /owner/dues/bulk-mark-paid/{preview,confirm}` (`router_owner.go:35-36`, `handlers_owner_dashboard.go:671,760`), **but `pg-react` has zero API calls or UI for bulk cash marking** (`src/api/dues.ts:1-43`, `owner/dues.tsx`).
  - *Broken Payout Approval UI (`Verified Fact` / `Engineering Inference`):* `owner/payouts.tsx:419-426` + `BatchApprovalModal.tsx:76-119` still call deleted `/owner/payouts/batches/:id/approve*` (`payouts.ts:110-131`), causing a **404 dead-end** instead of handing off to Platform Ops two-person maker-checker (`ADR-009` amendment).
  - *Broken Invite Link & Missing Waitlist (`Verified Fact`):* `SlotInviteCard.tsx:115,123` generates `/join?code=...` links that drop `?code=` for unauthenticated tenants (`RequireJoin` -> `/landing`), and `pg-react` exposes zero UI for `pg-go`'s waitlist endpoints.
  - *Manager Delegation Blindness (`Verified Fact`):* `owner/facility.tsx:171-181,608-624` exposes only 9 of 14 `delegableCapabilities` as read-only pills + `"Grant All Permissions"`, omitting interactive toggles, the 4 backend presets, deactivate/reactivate, and reset-credentials.
  - *Quarantine Visibility & Search 404 (`Verified Fact`):* `GET /owner/payments/quarantine` has no dedicated owner screen (`navIndex.ts:21` routes quarantine keywords to `unapplied-receipts`); `navIndex.ts:10-25` omits `/owner/payouts` and `/owner/attendance` (`13` vs `15` sidebar items); and API results from `Cmd+K` (`GlobalSearch.tsx:85-95`) route to `"/undefined"` because `handlers_search.go:118-126` omits `path`.
- **Design Implications:** Preserve progressive disclosure (daily collections vs accounting close), explain `due` vs `claim` vs `verified payment`, surface Platform Ops payout status clearly, and expose full ADR-032 delegation presets and lifecycle controls.

### P1 — Manager / Warden (`role: "manager"` or owner acting in `/manager/*`)

- **System Footprint (`Verified Fact`):** `ManagerShell` (`pg-react/src/components/layout/ManagerShell.tsx`), 6 sidebar/drawer items (`kitchen`, `inspections`, `meters`, `hazards`, `violations`, `profile`) + bottom sticky action bar (`ActionCtx`), `/api/manager/*` (`router_manager.go`) with 14 `delegableCapabilities` and `RequireManagerSensitiveMFA` on finance/refund routes.
- **Environment & Device Reality:** Mobile-first (`max-w-[720px]`, bottom thumb-zone CTA), first-access language prompt dialog (`ManagerShell.tsx:61-84`), works in hallways/kitchens/utility rooms under variable lighting and one-handed operation.
- **Primary Goals:** Check morning meal headcount, execute room/floor inspections with photo evidence on failures, log electricity/water sub-meter deltas, resolve tenant hazards and rule violations, and handle owner-delegated desk/finance tasks when authorized.
- **Documented Friction & Risks:**
  - **[CRITICAL] Inspections & Meters Call Owner-Only Endpoints (`Verified Fact`):** `pg-react/src/routes/manager/inspection-new.tsx:66-74` and `pg-react/src/routes/manager/meters.tsx:31-38` call `listOwnerRooms(propertyId)` (`GET /owner/rooms`) and `listOwnerFloors(propertyId)` (`GET /owner/floors`), while `pg-go/internal/api/router_api.go:63` locks `/api/owner/*` to `auth.RequireOwner(...)` and `router_manager.go` exposes no `/manager/rooms` or `/manager/floors`. Real wardens (`role: "manager"`) receive **`403 Forbidden`** and empty dropdowns (blocking W2 and W3—these screens only work when an Owner visits `/manager/*`).
  - **[MEDIUM] Kitchen-Only Manager 403 & Violations Raw UUID / Missing Property Header (`Verified Fact`):** `pg-react/src/routes/manager/kitchen.tsx:41-45` unconditionally queries `GET /manager/inspections` (`inspections.write` required in `router_manager.go:23`), throwing a `403` error banner for managers granted only `kitchen.headcount` (W1). `pg-react/src/routes/manager/violations.tsx:91-106` forces wardens to type a raw `Tenant ID` UUID instead of choosing from `GET /manager/tenants` (`router_manager.go:19`), and `logManagerViolation` (`src/api/gamification.ts:232-243`) omits `X-Property-ID`.
  - *Capability Blindness & 7 Missing Screens (`Verified Fact`):* `ManagerShell.tsx` never queries `GET /manager/me/capabilities` (`ADR-032` D5) and `router.tsx` has **zero routes** for 7 backend manager endpoints (`slot-invites`, `tenants`, `dues`, `attendance/daily`, `finance/expenses`, `finance/meal-prep`, `payments/:id/refund/requests`), plus zero UI for `RequireManagerSensitiveMFA` or ADR-032 §D7's solo-owner merged `"Today"` view.
  - *Scope Step Friction & Stale Doc Rule (`Verified Fact` / `Hypothesis`):* Inspection starts with a scope selector before item 1 (`inspection-new.tsx:226-267`). Note: `inspection-new.tsx:88-93` **already enforces mandatory photo on fail**, contradicting stale `UX_SESSIONS.md` notes.
  - *Hardcoded English Shell, Search 404 & Missing `role="alert"` (`Verified Fact`):* `UX_UI_AUDIT_REPORT.md` findings `15`, `21` flag non-localized strings and inaccessible error banners in manager routes; `GlobalSearch.tsx:85-95` navigates API hits to `"/undefined"`.
- **Design Implications:** Expose manager-scoped room/floor endpoints (or scoped read capability) so real wardens can inspect and log meters, gate `kitchen.tsx` inspection badges on `inspections.write`, replace raw `Tenant ID` input with a tenant picker + `X-Property-ID`, hide or explain ungranted capabilities via `/manager/me/capabilities`, keep one-item-per-step thumb-zone flows, and state photo requirements upfront.

### P1 — Pending Tenant / Joiner (`role: "tenant"`, `tenant_id == null`)

- **System Footprint (`Verified Fact`):** Public `/` (`invite.tsx`), `/login` (`login.tsx`), `/join` (`RequireJoin`, `join.tsx`), `/activation` (`RequireActivation`, `activation.tsx`); `/api/join/invite/:code` and `/api/join/{me,"",waitlist,waitlist/accept}` (`router_api.go:20,55-61`).
- **Environment & Device Reality:** First-time mobile onboarding via WhatsApp invite link or typed property code, Firebase Phone OTP or Google Sign-In, `localStorage` draft preservation (`pg_join_draft` in `join.tsx:27`).
- **Primary Goals:** Enter property via invite, authenticate cleanly, understand consent & identity verification, see clearly whether they are waiting on room assignment/waitlist or need to complete KYC/profile steps, and transition smoothly into active residency.
- **Documented Friction & Risks:**
  - *Broken `?code=` Deep Link (`Verified Fact`):* `SlotInviteCard.tsx` shares `${origin}/join?code=...`, but `RequireJoin` redirects unauthenticated users to `/landing`, dropping `?code=`, and `invite.tsx` does not parse `?code=`/`?invite=` query params.
  - *Hardcoded English & Silent Empty Submit (`Verified Fact`):* `UX_UI_AUDIT_REPORT.md` findings `05` and `06` report hardcoded English on `/`, `/activation`, and parts of `/join`, plus silent failure on empty invite submit in `invite.tsx:27-28`.
  - *Missing Waitlist UI & Post-Join KYC Surprise (`Verified Fact`):* `pg-react` has no waitlist join/accept screens despite `pg-go` waitlist endpoints; `join.tsx` collects guardian relation without DOB (`ADR-011`) and triggers `/tenant` activation where `PayPanel` later gates payment until owner KYC approval (`ADR-005`).
- **Design Implications:** Preserve invite query parameters end-to-end across `/`, `/login`, and `/join`; separate `"I have an invite"` vs `"Sign in"`; make waiting-for-owner-allocation vs waitlist vs action-needed unmistakable.

### P2 — Platform Operations (`role: "platform_ops"` — Internal Operational Persona, Not a Customer Persona)

- **System Footprint (`Verified Fact`):** `RequirePlatformOps` (`router.tsx:249-261`) rendering **bare `<Outlet />` with no shell**; `/platform/finance` (`PlatformFinanceView` in `pg-react/src/routes/platform/finance.tsx`, 1,392 lines, 4 tabs: Refund Dead Letters, Payout Exceptions, Reconciliation Cases, Payout Batch Approval Cases); `/api/platform/*` (`router_api.go:75,94-119`).
- **Environment & Device Reality:** Internal privileged desktop/tablet operator workflow; zero live usability or authenticated browser audit evidence exists yet (`UX_UI_AUDIT_REPORT.md` §6).
- **Primary Goals:** Execute independent two-person maker-checker payout batch approvals (`ADR-009` amendment) and payout reconciliation cases (`migrations/124`), reconcile or requeue refund dead letters (`ADR-037`), and monitor background worker health (`GET /api/platform/workers/health`).
- **Documented Friction & Risks:**
  - *No Shell, Logout, Search Index, or Landmarks (`Verified Fact`):* `UX_UI_AUDIT_REPORT.md` findings `07`, `10`, `11`, `13`, `14`, `15`, `22`, `23` document missing `PlatformShell`, logout button, `<main>`, skip link, `ErrorBoundary`, `htmlFor`/`id` label bindings, `tablist`/`tab` ARIA roles, `role="alert"`, and hidden 3-character minimum validation rules on disabled submit buttons; `navIndex.ts:46-57` returns `[]` for `platform_ops`.
  - *Missing Workers Health UI (`Verified Fact`):* `GET /api/platform/workers/health` (`router_public.go:53-70`, `router_api.go:95`) has no frontend UI surface in `/platform/finance`.
- **Design Implications:** Wrap `/platform/*` in a lightweight `PlatformShell`, fix form/tab/alert accessibility, surface worker health status, and keep maker-checker evidence requirements strict and auditable.

---

## 3. Jobs to Be Done (with Opportunity Assessment)

Jobs below synthesize `pg-react/docs/UX_VALIDATION.md` and implemented module workflows (`pg-go/docs/modules/M*.md`, `router_*.go`). They have **not** been ranked by customer interviews; the priority ordering below is **product-owner-approved direction (provisional until real-user validation)**.

### Product-Owner-Approved Priority Ordering (Top 6 Primary Workflows)

1. **Tenant (`JTBD-T1` / `T2`)** — pay rent, prove payment, verify status, and download an official receipt.
2. **Owner (`JTBD-O1` / `O2`)** — collect rent, verify payment claims, send reminders, and bulk-mark cash collections as paid *(subject to security review gate on confirmation policy)*.
3. **Manager / Warden (`JTBD-W1` / `W2`)** — complete inspections, kitchen headcount, meters, hazards, and violations (existing critical P0 workflows).
4. **Pending Tenant (`JTBD-J1`)** — complete joining/KYC and understand room allocation status.
5. **Owner (`JTBD-O3`)** — onboard and activate new residents.
6. **Platform Operations (`JTBD-PO1`)** — manage privileged financial exceptions and two-person payout approvals under strict ADR-009.

Secondary jobs (`JTBD-T3`, `JTBD-O4`, `JTBD-O5`) and deferred manager delegation (`JTBD-W3`) are retained separately below.

### Primary & Secondary Jobs by Role

| Role | Job ID | Type | Job Statement (Situation → Motivation → Expected Outcome) | Code / Doc Basis |
|---|---|---|---|---|
| **Tenant** | **JTBD-T1** | Primary | When rent or utility dues open, I want to see the exact due amount and pay via Cashfree or UPI, then submit proof if needed, so the ledger records it without uncertainty. | `UX_VALIDATION.md`, `PayPanel.tsx`, `ADR-017` |
| **Tenant** | **JTBD-T2** | Primary | After paying, I want to check my Passbook and access authoritative verification/receipt evidence so I know whether the owner verified it without calling or messaging. *(Note: `GET /tenant/payments/:id/receipt` exists in `pg-go` but is not yet wired in `pg-react`.)* | `UX_VALIDATION.md`, `tenant/payments.tsx`, `src/api/tenant.ts`, `passbookCache.ts`, `handlers_tenant.go:249` |
| **Tenant** | **JTBD-T3** | Secondary | While living in the PG, I want to complete KYC safely, RSVP for meals, vote on menus, report hazards, dispute failed inspections, and track streak rewards in my preferred language. | `tenant/community.tsx`, `tenant/rewards.tsx`, `TenantKYCCard.tsx` |
| **Owner** | **JTBD-O1** | Primary | When dues approach or pass due date, I want to see unpaid residents, send WhatsApp/SMS reminders with due codes, and record cash payments accurately. *(Note: single-due cash is wired in `pg-react`; bulk mark-cash-paid exists in `pg-go` only.)* | `UX_VALIDATION.md`, `owner/dues.tsx`, `src/api/dues.ts`, `owner/reminders.tsx`, `handlers_owner_dashboard.go:671,760` |
| **Owner** | **JTBD-O2** | Primary | When a tenant submits a UTR slip or bank/gateway creates an unmatched/quarantined payment or refund request, I want to match, resolve, or refund it cleanly against the right due. | `UX_VALIDATION.md`, `owner/reports.tsx`, `owner/finance/{unapplied-receipts,refunds}.tsx` |
| **Owner** | **JTBD-O3** | Primary | When someone wants a bed, I want to issue a room-bound slot invite (or waitlist offer), review their KYC, assign terms, and activate them with zero bed double-booking. | `UX_VALIDATION.md`, `ADR-033`, `owner/joins.tsx`, `owner/kyc.tsx` |
| **Owner** | **JTBD-O4** | Secondary | At payout or month-end, I want to prepare verified payee payout batches, track Platform Ops release, reconcile settlements, and close financial periods with zero unexplained difference. | `owner/payouts.tsx`, `owner/finance/close.tsx`, `ADR-009` |
| **Owner** | **JTBD-O5** | Secondary | As operations scale, I want to configure floors/rooms, delegate scoped warden capabilities safely, and handle tenant move-out proration and deposit deductions. | `owner/facility.tsx`, `owner/tenants.tsx`, `ADR-007`, `ADR-032` |
| **Manager** | **JTBD-W1** | Primary | Each morning, I want to read meal headcounts and record room/floor inspections with clear photo-on-fail rules from my phone so operational records are complete and indisputable. | `UX_VALIDATION.md`, `manager/kitchen.tsx`, `inspection-new.tsx` |
| **Manager** | **JTBD-W2** | Primary *(P0)* | During daily rounds, I want to enter meter deltas, triage hazards, and log rule violations cleanly from my phone using real tenant/room selectors. | `manager/{meters,hazards,violations}.tsx`, `router_manager.go` |
| **Manager** | **JTBD-W3** | Deferred | When granted owner-delegated desk, expense, or refund capabilities (with MFA when required), I want role-scoped UI screens for those tasks. *(**Deferred beyond initial launch:** 7 additional unbuilt manager screens & ADR-032 interactive presets.)* | `router_manager.go`, `ADR-032` |
| **Joiner** | **JTBD-J1** | Primary | When sent a PG invite link/code, I want to authenticate, review identity consent, submit details, and clearly know if I am waiting for room allocation/waitlist or ready to enter. | `UX_VALIDATION.md`, `invite.tsx`, `login.tsx`, `join.tsx` |
| **Platform Ops** | **JTBD-PO1** | Primary | When an owner attests a payout batch or a refund/payout enters dead-letter/exception state, I want an accessible, auditable two-person maker-checker queue and worker health view to resolve it safely. | `platform/finance.tsx`, `ADR-009`, `ADR-037`, `router_api.go:94-119` |

### Opportunity Assessment (Internal Engineering & Heuristic Assessment — Unvalidated)

> **Epistemic Notice:** Importance/Risk and Current Friction ratings below are **qualitative internal engineering/heuristic estimates** derived from code defects, security registers, and `UX_SESSIONS.md` / `UX_UI_AUDIT_REPORT.md` — **not** user-surveyed Opportunity Scores.

| Job ID | Importance / Business Risk | Current Implementation Friction / Gap | Opportunity Priority | Validation Needed |
|---|---|---|---|---|
| **JTBD-O4 — P0 Broken-Button / Handoff Fix** *(narrow P0 slice)* | **Critical** (real money-out & compliance) | `BatchApprovalModal.tsx` calls deleted `/owner/payouts/batches/:id/approve*` (404 dead-end); zero handoff guidance to Platform Ops | **Immediate P0** (strict ADR-009: remove approve button, show *Awaiting Platform Ops Verification*) | Verify owner-to-Platform-Ops handoff & live PG17 approval flow *(broader payout/settlement/period-close workflow remains secondary `JTBD-O4`)* |
| **JTBD-W1 / W2** (Warden Inspections, Meters & Kitchen) | **Critical** (core field ops) | `inspection-new.tsx` & `meters.tsx` call owner-only `/owner/{rooms,floors}` (403 for real wardens); `kitchen.tsx` unconditionally calls `/manager/inspections` (403 for kitchen-only managers); `violations.tsx` demands raw UUID + omits `X-Property-ID` | **Immediate P0** (cross-repo runtime bug) | Add manager room/floor read access, gate inspection badge, add tenant picker, test W1/W2 as real `manager` role |
| **JTBD-T1** (Pay & Prove) | **Critical** (core revenue rail) | `PayPanel.tsx` renders duplicate `<ProofUploadForm>` in Cashfree mode; `MINOR_NOT_SUPPORTED` falls through to `"Already paid or waived"`; guardian dead-end; `UX_SESSIONS.md` unconfirmed live | **Immediate P0** | Fix duplicate form & minor status banner; run silent T1 test with first-time tenants |
| **JTBD-T2 — P0 Formal Receipt Delivery** *(narrow P0 slice)* | **Critical** (payment proof & trust) | `GET /tenant/payments/:id/receipt` exists in `pg-go` but has zero UI in `pg-react` | **Immediate P0** (verified payments only; never issue for unverified claims) | Wire receipt download in `Passbook` and verify against real settled/pending states |
| **JTBD-J1** (Join & Invite) | **High** (top-of-funnel drop-off) | `?code=` dropped by `RequireJoin`; `/` & `/activation` hardcoded English; empty submit silent; waitlist UI deferred | **P0** (`?code=` handoff & i18n) / **Deferred** (waitlist UI) | Fix `?code=` handoff & i18n; run silent J1 test |
| **JTBD-T2 — Passbook & KYC-Gate UX** *(broader P1 slice)* | **High** (support call volume & trust) | `/tenant/community` & `/tenant` dashboard fire 403s for unverified tenants; `/tenant/kyc/return` H1 mismatch; `"Passbook"` untested live | **P0** (KYC-gate alignment + H1 fix) / **P1** (`"Passbook"` comprehension test) | Align UI to unchanged `RequireKYCOnboardingPassed`; run silent T2 test |
| **JTBD-O1 / O2 / Navigation** (Collections, UTRs, Bulk Cash, Search) | **High** (ledger integrity & daily ops) | Global Search `Cmd+K` routes API hits to 404 `/undefined` (`handlers_search.go` omits `path`); `bulk-mark-cash-paid` unwired in `pg-react`; 3+ money lists (`Dues`/`UTRs`/`Payments`/`Unapplied`); no quarantine UI | **P0** (`Cmd+K` fix, UTR review, bulk-cash UI *after mandatory security review*) / **P1** (IA polish & quarantine screen) | Fix `GlobalSearch` routing; complete bulk-cash confirmation security review before P0 UI; run silent O1/O2 tests |
| **JTBD-O3** (Join / Slot / KYC Review) | **High** (bed capacity & compliance) | Waitlist backend unexposed in UI (**Deferred**); guardian consent UI missing in `owner/kyc.tsx` (**Deferred** pending DPDP Rule 10 legal sign-off) | **P0** (existing join/KYC activation) / **Deferred** (waitlist & guardian review UI) | Verify `owner/joins` + `owner/kyc` live |
| **JTBD-W3** (Manager Delegation & Missing Screens) | **Medium-High** (field ops & security) | `facility.tsx` read-only 9/14 pills (no presets/lifecycle); `ManagerShell` lacks `/manager/me/capabilities` + 7 manager workflows | **Deferred** (7 unbuilt screens & ADR-032 interactive presets) | Revisit post-launch after core W1–W2 workflows are reliable |
| **JTBD-PO1** (Platform Ops Recovery) | **Critical** (privileged controls) | Bare `<Outlet />` without `PlatformShell`/logout/skip-link/a11y bindings; `workers/health` not rendered; untested live | **P0** (`PlatformShell`, a11y, maker-checker, worker health) / **P1** (authenticated live audit) | Wrap in `PlatformShell`; complete authenticated live audit |

---

## 4. User Journey Maps (Current State & Desired State)

Current states below cite **verified code routes, APIs, and documented audit findings**. Desired states represent design targets to validate with users.

### T1 — Tenant: Rent Is Due — Pay and Prove It (`Verified Fact` + `Hypothesis`)

| Stage | Current State (Verified Code & Audit Reality) | Friction / Failure Mode | Desired State |
|---|---|---|---|
| **1. Open & Locate Due** | Lands on `/tenant` (`TenantDashboardView`) or taps `Dues` (`/tenant/dues`) in `TenantBottomNav`. Nav `"Pay"` was renamed to **`Passbook`** (`UX_SESSIONS.md`, 2026-09-16). | Unverified tenants see a KYC banner, and `getTenantPoints` silently 403s on dashboard (`router_tenant.go:55`). First-time comprehension of `Dues` vs `Passbook` untested live. | Plain-language due sentence (`"₹8,500 due 5 Sep"`), single obvious **Pay** CTA (`>= 44px`), and clear inline KYC prompt only when verification is missing. |
| **2. Initiate PayPanel** | Expands `PayPanel` -> `GET /tenant/dues/:id/pay` (`PayPanel.tsx:41`). | If `GUARDIAN_CONSENT_REQUIRED` / `AGE_VERIFICATION_REQUIRED` (`PayPanel.tsx:177-205`), renders static warning box with **no recovery CTA**; if `MINOR_NOT_SUPPORTED` (`payable.go:23-25`, `handlers_pay_checkout.go:175-186`), falls through to `"Already paid or waived"` (`PayPanel.tsx:218-228`); if KYC unverified (`403` / `KYC_REQUIRED`), opens `TenantKYCCard` modal. | Unverified users see clear inline explanation + single path to verify; unsupported minor/age states show truthful explanation and actionable support/owner guidance (never `"Already paid or waived"`). |
| **3. Checkout Execution** | **Cashfree mode (`ADR-017`):** `usePayDue` loads Cashfree SDK with `redirectTarget: "_modal"`, evaluates `paymentDetails` > `redirect` > `error`; calls `POST /tenant/dues/:id/pay/verify` + 2s polling up to 60s (`CONFIRMING` -> `STILL_PENDING`), or 10s quiet `CHECKING` on `error`; WebView redirect hits `/tenant/pay-return` (`router.tsx:638`) or `/payment/return` (`router.tsx:409`). **Manual mode:** shows `upi://pay`, QR blob, `PG-XXXXXX` copy button, and `ProofUploadForm`. | Clicking `"Paid, not showing?"` in Cashfree mode (`PayPanel.tsx:429`) sets `showFallbackForm=true`, rendering **two duplicate `<ProofUploadForm>` blocks** (`PayPanel.tsx:320-335` and `446-468`). Dual return routes (`/payment/return` vs `/tenant/pay-return`) risk routing confusion. | Single fallback proof form in Cashfree mode; unified return handling; uninterrupted `CONFIRMING` / `STILL_PENDING` progress with zero double-pay temptation. |
| **4. Outcome & Receipt** | `DuePaymentTimeline` renders `"UTR submitted / owner verifying"` (`PayPanel.tsx:238-259`) or `"Already paid or waived"` (`payable: false`). | No live participant confirmation that tenants distinguish `"UTR submitted"` from `"Verified"` without calling the owner. | Truthful, evidence-backed status naming the next actor (`"Owner verifying your UTR"` / `"Verified · Receipt ready"`). |

### T2 — Tenant: Confirm Payment & Offline Passbook (`Verified Fact` + `Hypothesis`)

| Stage | Current State (Verified Code & Audit Reality) | Friction / Failure Mode | Desired State |
|---|---|---|---|
| **1. Open History** | Taps `Passbook` (`/tenant/payments`) -> `GET /tenant/payments` (`src/api/tenant.ts:17-20`; `tenant/payments.tsx:1-123` renders matched label, date, amount, and copy-reference button). Opt-in aggregate summary cached for 1h in `localStorage` (`src/lib/passbookCache.ts:12,186-248`). | **Receipt Download UI Missing:** `pg-go` implements `GET /tenant/payments/:id/receipt` (`router_tenant.go:38`, `handlers_tenant.go:249`), but `pg-react` never calls it and provides no receipt download/view UI. Comprehension of `"Passbook"` untested live. Unverified tenants clicking into `Community` or `Rewards` hit 403 errors (`router_tenant.go:53-73`) with generic `QueryErrorBanner`. | Clear Passbook timeline with wired receipt view/download (`GET /tenant/payments/:id/receipt`), explicit pending/unverified distinction, and graceful read-only offline summary when opted in (<= 1h). |
| **2. KYC Return Edge** | Returning from DigiLocker hits `/tenant/kyc/return` (`router.tsx:643`), `TenantKYCReturnView`. | `TenantShell.tsx:26` `ROUTES_WITH_OWN_H1` checks `"/tenant/kyc-return"` instead of `"/tenant/kyc/return"`, risking duplicate `<h1>` headings on return. | Fix `ROUTES_WITH_OWN_H1` to `"/tenant/kyc/return"`; clear status handoff back to `Dues` or `Profile`. |

### O1 / O2 — Owner: Collections, UTR Review, Quarantine & Refunds (`Verified Fact` + `Hypothesis`)

| Stage | Current State (Verified Code & Audit Reality) | Friction / Failure Mode | Desired State |
|---|---|---|---|
| **O1: Find Unpaid & Nudge / Mark Cash** | Owner views `/owner/dues` (single-due `markCashPaid`, `waiveDue`, `matchDue`, QR) or `/owner/reminders` (under `More` on mobile `BottomNav`). `pg-go` also exposes `POST /owner/dues/bulk-mark-paid/{preview,confirm}` (`router_owner.go:35-36`, `handlers_owner_dashboard.go:671,760`). | **Bulk Cash UI Missing:** `pg-react/src/api/dues.ts:1-43` and `owner/dues.tsx` have zero API calls or UI for bulk mark-cash-paid. Reminders sit under `More` on phone; `Dues` vs `UTRs` vs `Payments` split causes hesitation (`UX_SESSIONS.md` O2); `Cmd+K` search (`GlobalSearch.tsx:85-95`) hits `/undefined` on API hits and omits `/owner/payouts` & `/owner/attendance` in `navIndex.ts`. | Direct overdue-due-to-reminder link; working `Cmd+K` search navigation; clear distinction between unpaid due, pending UTR slip, and settled payment; **approved P0 bulk-mark-cash-paid UI** *(subject to mandatory security review of confirmation policy before implementation — preview, explicit amount + final confirmation, per-payment audit trails, and idempotency)*. |
| **O2: Verify UTR / Resolve Unapplied & Quarantine** | Owner opens `UTRs` (`/owner/reports`) to confirm/reject slips (`POST /owner/payment-reports/:id/{confirm,reject}`), `/owner/finance/unapplied-receipts` for race-loser captures, and `/owner/finance/refunds` for `needs_review` refunds (`ADR-037`). | First-time comprehension of `"UTRs"` unverified (`UX_SESSIONS.md`). `GET /owner/payments/quarantine` (`router_owner.go:66`) has **no dedicated UI** (`navIndex.ts:21` aliases it to `unapplied-receipts`). | Plain subtitle on `UTRs` (`"Payment slips waiting for review"`), contextual links from due rows, and clear owner visibility for quarantined orders & refund approvals. |

### O3 & J1 — Joiner & Owner: Invite -> KYC -> Waitlist/Allocation -> Activation (`Verified Fact`)

| Stage | Current State (Verified Code & Audit Reality) | Friction / Failure Mode | Desired State |
|---|---|---|---|
| **J1.1 Enter Invite** | Owner generates slot invite in `SlotInviteCard.tsx` (`${origin}/join?code=...`). Public user enters code at `/` (`invite.tsx`) or clicks `/join?code=...`. | **Broken Deep Link:** `RequireJoin` (`router.tsx:263`) redirects unauthenticated users from `/join?code=...` to `/landing`, dropping `?code=`; `invite.tsx` does not read `?code=`/`?invite=`. Empty submit fails silently (`invite.tsx:27-28`); `/` is hardcoded English (`UX_UI_AUDIT_REPORT.md` `05`, `06`). | Clicking `/join?code=...` or `/?invite=...` preserves the invite code through `/login` into `/join`, validates empty input inline, and renders in the user's selected locale. |
| **J1.2 Auth & Profile** | `/login` (Firebase Phone OTP / Google) -> `/join` (`join.tsx`) -> `POST /api/join` (`pg_join_draft` in `localStorage`). | Waitlist endpoints (`POST /join/waitlist`, `POST /join/waitlist/accept`) exist in `pg-go` (`M-admission.md`) with **zero UI** in `pg-react`. `join.tsx` does not collect DOB (`ADR-011`) and has hardcoded English strings (`UX_UI_AUDIT_REPORT.md` `05`). | Localized copy and explicit consent & age-policy disclosure. *(**Deferred beyond initial launch:** waitlist UI [`C5`] and minor/guardian DOB/consent flows [`ADR-011` / `C10`, pending DPDP Rule 10 legal sign-off].)* |
| **O3 / J1.3 Allocate & Activate** | Owner opens `/owner/joins` (`GET /owner/join-requests`, `POST /owner/join-requests/:id/activate`) and `/owner/kyc` (`GET /owner/kyc/queue`, `POST /owner/kyc/:id/{approve,reject}`). Pending tenant clicks Continue on `/join` -> `/activation` -> `/tenant`. | Returning tenant token refresh (`getIdToken(true)`) is invisible (`UX_SESSIONS.md` J1); `owner/kyc.tsx` lacks guardian-consent OTP/approval controls (`router_owner.go:158-161`). | Explicit `"Waiting for owner to assign your room"` state with auto-polling/refresh, plus clear owner KYC review controls. *(**Deferred:** guardian consent/review UI pending legal sign-off.)* |

### O4 & PO1 — Owner Payout Batch -> Platform Ops Two-Person Maker-Checker & Recovery (`Verified Fact`)

| Stage | Current State (Verified Code & Audit Reality) | Friction / Failure Mode | Desired State |
|---|---|---|---|
| **O4.1 Owner Batch Creation** | Owner verifies bank payee (`verify-provider`, 24h cooling-off in `owner/payouts.tsx:31-46`) and creates batch (`POST /owner/payouts/batches`). | Works for creating `draft` batches, but `owner/payouts.tsx:419-426` renders `"Review & Approve"` on `draft` batches -> opens `BatchApprovalModal.tsx` -> calls **deleted** `POST /owner/payouts/batches/:id/approve*` (`payouts.ts:110-131`) -> **404 failure**. (`BatchApprovalModal.tsx:58` still carries obsolete `"Solo owners approve via step-up OTP"` comment.) | Owner sees `"Awaiting Platform Ops Verification"` status on attested draft batches with zero broken approve button; dispatch/CSV export activates only after Platform Ops checker approval. |
| **PO1.1 Platform Ops Approval & Recovery** | `platform_ops` user signs in -> `/platform/finance` (`PlatformFinanceView`): 4 tabs (Refund Dead Letters, Payout Exceptions, Reconciliation Cases, Payout Batch Approval Cases). | Bare `<Outlet />` without `PlatformShell`, logout, `<main>`, skip link, error boundary, `htmlFor`/`id`, `tablist`/`tab`, `role="alert"`, or visible 3-char rule (`UX_UI_AUDIT_REPORT.md` `07`, `10`, `11`, `13`, `14`, `15`, `23`). `GET /api/platform/workers/health` has **no UI**. Authenticated route has **never been live-audited**. | Lightweight `PlatformShell` with full WCAG 2.2 AA accessibility, live worker health indicator, and clear two-person maker-checker audit trail. |

### W1 / W2 / W3 — Warden / Manager: Kitchen, Inspections, Meters & Delegated Ops (`Verified Fact`)

| Stage | Current State (Verified Code & Audit Reality) | Friction / Failure Mode | Desired State |
|---|---|---|---|
| **W1 Kitchen** | Lands on `/manager/kitchen` -> `GET /manager/kitchen/headcount` AND unconditionally `GET /manager/inspections` (`kitchen.tsx:41-45`). | **`403` for Kitchen-Only Managers:** `router_manager.go:23` requires `inspections.write` on `GET /manager/inspections`, so managers granted only `kitchen.headcount` hit a `403` error banner on their default landing page. `ManagerShell.tsx` never checks `/manager/me/capabilities`. | Check `/manager/me/capabilities` upfront; conditionally render the flagged-inspections summary only when `inspections.write` is granted; clearly show property context. |
| **W2 Inspection** | `/manager/inspections/new` (`inspection-new.tsx`): Step 0 scope (`room`/`floor`/`common_bathroom`), calls `listOwnerRooms`/`listOwnerFloors` (`lines 66-74`), 5 checklist items (Pass/Fail), bottom `ManagerShell` sticky `Next` / `Submit` bar. | **[CRITICAL] Broken for Real Wardens:** `GET /owner/rooms` and `GET /owner/floors` are locked to `RequireOwner` (`router_api.go:63`), and `router_manager.go` has no manager room/floor endpoints—so real wardens (`role: "manager"`) get **`403 Forbidden`** and empty room/floor dropdowns. Step 0 scope precedes item 1 (`UX_SESSIONS.md`). **Code truth:** `itemReady` (`inspection-new.tsx:88-93`) **already requires photo on fail** and marks notes optional—`UX_SESSIONS.md` was stale. | Expose capability-gated `/manager/rooms` & `/manager/floors` endpoints (or wire frontend to them); keep mandatory photo-on-fail rule, state requirement before Fail is tapped, and validate on physical phones. |
| **W2 Meters, Hazards & Violations *(P0)*** | `/manager/meters` calls `listOwnerRooms`/`listOwnerFloors` (`meters.tsx:31-38`); `/manager/violations` logs rule violations (`violations.tsx:91-106`, `gamification.ts:232`); `/manager/{hazards,profile}` exist. | **[CRITICAL]** Real wardens hit **`403 Forbidden`** on `meters.tsx` room/floor dropdowns. `violations.tsx` forces manual typing of raw `Tenant ID` UUIDs instead of picking from `GET /manager/tenants`, and `logManagerViolation` omits `X-Property-ID`. | **P0:** Fix manager room/floor access in `meters.tsx`, add tenant selector + `X-Property-ID` in `violations.tsx`, and keep hazard/profile flows reliable for real `manager` roles. |
| **W3 Delegated Desk, Expense & Refund Work *(Deferred)*** | `owner/facility.tsx` manages wardens & `ManagerMfaBootstrapModal`; `router_manager.go` defines **7 capability-gated backend workflows** (`slot-invites`, `tenants`, `dues`, `attendance/daily`, `finance/expenses`, `finance/meal-prep`, `payments/:id/refund/requests`) and `RequireManagerSensitiveMFA`. | `facility.tsx` renders 9/14 read-only capability pills (no interactive presets/lifecycle controls); `ManagerShell.tsx` never queries `/manager/me/capabilities`; ADR-032 §D7 solo-owner merged `"Today"` view has zero UI route. | **Deferred beyond initial launch:** interactive presets (`front_desk`, `operations`, `finance_assistant`, `custom`), capability lifecycle controls, full 14-capability UI in `facility.tsx`, and the 7 additional unbuilt manager screens. |

---

## 5. Success Metrics & Telemetry Plan

> **Governance Status:** All metrics and event schemas below are **Proposed** and require explicit product-owner and privacy/legal sign-off before implementation. Operational metrics (`/metrics`, daily financial rollups) already exist in `pg-go`, whereas **frontend product/UX analytics do not currently exist** in `pg-react`.

### North-Star Candidate (Proposed)

| Metric | Explicit Definition | Proposed Measurement Method |
|---|---|---|
| **Verified Due Resolution Rate** | `(Number of monthly dues reaching verified terminal ledger state ['paid' or explicitly 'waived'] within billing window with unexplained reconciliation difference == 0) / (Total billed dues in period) × 100%` | **Server-authoritative SQL rollup** over `dues`, `payment_allocations`, `refund_allocations`, and `ledger_period_tie_out` (via `cmd/financial-summary` / `cmd/kpi-snapshot`), segmented by collection mode (`cashfree`, `manual_upi`, `cash`). Excludes voided/cancelled test records. |

### Governance & Approval Gates for Metrics and Telemetry (`Approved Direction`)

| Gate | Requirement | Status |
|---|---|---|
| **Product** | North-Star candidate (**Verified Due Resolution Rate**) approved | Approved (Candidate) |
| **Finance** | Metric numerator/denominator, waived/adjusted/refunded/disputed rules, billing-period boundaries, and reconciliation exclusions approved | **Open — Required Before Use** |
| **Privacy / Legal** | Event schema, minimisation, retention, access controls, deletion requirements, and DPDP compliance reviewed *(do **not** claim DPDP compliance merely because the event schema is minimised)* | **Open — Required Before Collection** |
| **Engineering** | Server-side measurement verified; security/audit logs kept strictly separate from product analytics | **Open** |
| **Launch** | Zero unapproved telemetry collection | **Enforced** |

### Proposed UX Outcome Metrics (Definitions & Measurement Methods Proposed — Not Yet Measured)

*(All 14 metrics below remain **Proposed** with `Baseline Status: Unknown` — none represent existing product-analytics instrumentation.)*

| Metric | Explicit Definition | Proposed Measurement Method | Baseline Status |
|---|---|---|---|
| **Unaided Critical-Task Completion Rate** | `(Number of first-time external participants completing T1, O2, J1, or W2 without UI coaching and <= 1 domain clarification) / (Total first-time participants tested per journey) × 100%` | **Moderated silent-test protocol** (`pg-react/docs/UX_VALIDATION.md` prediction sheets, min 5 strangers per role per test wave); scored binary (`success` vs `success_with_help`/`fail`). | `Unknown` (0 live sessions recorded) |
| **First-Action Accuracy** | `(Participants whose first interactive tap matches the designed primary entry path for the task) / (Total participants tested) × 100%` | **Moderated silent-test observation + prediction sheet** comparing pre-session written prediction vs observed first tap (`First tap` field). | `Unknown` |
| **Time to Task Completion** | Elapsed seconds from moderator task prompt (or client journey start event) to authoritative end-state confirmation (`p50` & `p90`, per role and journey). | **Dual:** (a) stopwatch timing during moderated silent tests (`UX_VALIDATION.md`); (b) post-approval client telemetry delta `timestamp(end_event) - timestamp(start_event)` scoped by pseudonymous `journey_session_id`. | `Unknown` |
| **Pause & Wrong-Path Rate** | **Pause count:** mean observable hesitations (`>= 3s` cursor/thumb stall) per task. **Wrong-path rate:** `(Participants entering a non-completing route/tab) / (Total participants) × 100%`. | **Moderated silent-test logging** (`Pauses` & `Wrong paths` fields in prediction sheet); complemented post-launch by client navigation transition sequences (`route_from -> route_to` without PII). | `Unknown` |
| **Join Activation Funnel Conversion** | `(Unique invite starts reaching active tenant status with assigned room & verified/usable session) / (Total unique invite code lookups or /join?code= entries) × 100%`, plus median dwell time per stage. | **Server-authoritative join state transitions** (`join_requests` timestamps across `invite_lookup` -> `authenticated` -> `kyc_submitted` -> `pending_allocation` -> `activated`) correlated with pseudonymous `join_session_id`. | `Unknown` |
| **Silent-Test Urge-to-Speak Count** | Total count per session of instances where an observer feels compelled to explain UI controls or labels (`UX_VALIDATION.md`). | **Moderated silent-test sheet tally** (`Urges to speak (count)`), tracked across iterative IA test waves to confirm downward trend. | `Unknown` |

**Required Metric Coverage Additions (tracked within the 14-metric governance envelope once Privacy/Finance approve):**
- **Payment proof & verification completion** and **receipt availability & successful downloads** (authoritative server events on `GET /tenant/payments/:id/receipt` — verified payments only).
- **Bulk cash-entry accuracy & duplicate prevention** (batch preview-to-confirm mismatch rate, duplicate-blocked count, partial-failure/retry count).
- **KYC-gate comprehension & successful continuation** (unverified tenant prompt views → KYC initiation → completion without raw `403` errors) and **manager task completion** (real `role: "manager"` completion across W1/W2/W3).

### Proposed Operational & Financial Health Metrics (Definitions & Measurement Methods Proposed — Not Yet Measured)

| Metric | Explicit Definition | Proposed Measurement Method | Existing / Proposed Source |
|---|---|---|---|
| **Unmatched Claim & Quarantine Backlog / Age** | Count of pending `payment_reports` + `unapplied_gateway_receipts` + `payment_intent_quarantine` (`status != 'resolved'`) and age in hours of the oldest unresolved item per property. | **Server SQL / job aggregation** on `payment_reports`, `unapplied_gateway_receipts`, and `payment_intent_quarantine` (`migrations/123`), exposed to owner/Platform Ops dashboards. | Partially in DB; quarantine UI missing |
| **Payment Checkout-to-Ledger Latency** | Elapsed seconds from `POST /tenant/dues/:id/pay` intent creation to authoritative `GatewaySettle` commit (`p50` / `p95`), plus webhook retry & `STILL_PENDING` rate (`%` of Cashfree checkouts hitting 60s timeout). | **Server-side** (`payment_intents.created_at` to `payments.settled_at` + `/metrics` webhook latency) paired with **client-side** `ADR-017` state counter (`CONFIRMING` vs `STILL_PENDING` vs `CHECKING`). | Backend `/metrics` exists; client counter proposed |
| **Reconciliation Discrepancy & Period-Close Block Rate** | `ABS(Reconciliation Control Total - Ledger Rent Revenue Credits)` in integer paise (`pg-go/docs/finance_roi.md` §4), and `%` of monthly closes blocked by `difference_paise != 0`. | **Server-authoritative tie-out query** (`GET /owner/finance/tie-out`, `POST /owner/finance/tie-out/close`) audited in `finance_period_closes`. | Implemented in `pg-go` |
| **Refund Dead-Letter & Payout Exception Rate** | `(Refund commands in 'dead_letter'/'needs_review' + payout items in exception/manual_review) / (Total refund + payout items dispatched) × 100%`, plus median time-to-resolution. | **Server-side outbox & Platform Ops case tables** (`payment_commands`, `platform_payout_reconciliation_cases`, `migrations/124`, `178`). | Implemented in `pg-go`; `/platform/finance` |
| **KYC Completion & Manual Review Turnaround** | `(Tenants reaching 'verified' status) / (Tenants initiating consent) × 100%`, split by `digilocker` / `qr` / `upload`, and median hours from `pending_manual_review` to owner decision. | **Server-authoritative `kyc_verification` & `kyc_audit_log` state timestamps** (anonymized aggregate counts; zero Aadhaar PII). | Tables exist in `pg-go` |
| **Inspection Completion & Evidence Compliance** | `(Submitted inspections with 100% failed items backed by valid photo hashes) / (Total inspections started) × 100%`. | **Server-side** check on `inspections` + `inspection_items` paired with **client-side** step abandonment telemetry (`step_0`..`review`) if telemetry approved. | Server check exists; client step events proposed |
| **PWA Runtime Health & Stale-SW Recovery** | `(Fatal boot/chunk error boundaries + AppCheck failures) / (Total client app boots) × 100%`, plus count of `safeImport` `_chunk_retry` reloads. | **Client-side non-PII error beacon** (strictly scrubbed of tokens/URLs/PII) + synthetic CI probe (`L01`/`L07` checks). | Proposed (requires privacy sign-off) |

### Proposed Event Taxonomy & DPDP / Privacy Rules (`Proposed`)

- **Authority Split:** Money and state transitions (`payment.verified`, `refund.dispatched`, `payout.approved`, `kyc.consent_recorded`, `join.activated`) MUST be emitted **only by `pg-go` server transactions**. Client telemetry may record only UI interaction timing, viewport/locale, and navigation paths (`tenant.due_viewed`, `paypanel.fallback_toggled`, `inspection.step_viewed`, `sw.chunk_retry`).
- **Minimum Event Envelope:** `event_name`, `utc_timestamp`, `role`, `portal`, `app_version`, `locale`, `viewport_bucket` (`mobile|tablet|desktop`), `pseudonymous_user_key`, `pseudonymous_property_key`, `journey_session_id`, `outcome`, `normalized_error_code`.
- **Strictly Prohibited in Analytics (DPDP Act 2023 & `aadhaar-data-policy.md`):** Never log or emit raw 12-digit Aadhaar/VID, `masked_uid`, `identity_hash`, document images/OCR text, phone numbers, emails, JWTs/cookies, full 12-digit UTR strings, free-text notes, bank account/IFSC/VPA details, or raw webhook payloads.

---

## 6. Design Principles

1. **Evidence Before "Paid" *(Financial Truth Before Convenience)*:** Never show optimistic `"Paid"` or issue an official receipt after tapping Pay, uploading a screenshot, or returning from Cashfree checkout. Reflect the authoritative server ledger state (`confirming`, `UTR submitted — owner verifying`, `needs_review`, `verified`, `waived`), the next responsible actor, and receipt traceability across both tenant and owner portals (`CRAFT.md`, `ADR-017`, `ADR-006`).
2. **Put the Action Where the Job Happens:** Navigation labels and entry points must match the user's task, not database table names. Keep payment initiation on `Dues`, payment history on `Passbook`, contextual links from overdue dues to reminders and submitted UTR claims, and zero dead-end buttons (for example, remove broken owner payout approval CTAs where Platform Ops holds release authority per `ADR-009`).
3. **One Property Truth, Role-Specific Work *(UX Clarity Without Authorization Relaxation)*:** Tenant, Owner, Manager, Joiner, and Platform Ops share one property-scoped source of truth (`pg-go`), while seeing only actions permitted by their role, capability grants (`ADR-032`), and KYC/onboarding stage (`ADR-005`). KYC-gated users receive meaningful explanations and next actions while backend `RequireKYCOnboardingPassed` remains strictly authoritative. Never silently render controls that will fail `403` at the API or relax backend authorization for UX convenience.
4. **Dignity & Data Minimisation by Default:** Gate consent explicitly before identity verification, keep Aadhaar-derived data off analytics and persistent raw storage (`aadhaar-data-policy.md`), keep `FEATURE_MINOR_ONBOARDING=false` until DPDP Rule 10 guardian controls are legally approved, and keep unverified tenants informed of dues/history rather than stranded behind unexplained 403 banners.
5. **Field-First Clarity Across Devices & Languages:** Design for 320px+ screens, `>= 44px` touch targets, `>= 16px` mobile inputs, thumb-zone primary bars (`ManagerShell`), WCAG 2.2 AA contrast (`>= 4.5:1` text, `>= 3:1` control borders), keyboard/screen-reader landmarks, and **verified rendered localization** across `en-IN`, `te-IN`, `ta-IN`, and `kn-IN`—not just JSON key parity.

---

## 7. Assumptions & Risks (`/grill-me`)

### 7.1 Verified Implementation Facts (Not User Validation)

- Distinct route trees and guards exist for Owner, Tenant, Manager, Joiner, and Platform Ops (`pg-react/src/router.tsx`, `pg-go/internal/api/router_*.go`).
- Cashfree modal checkout (`ADR-017`), integer-paise double-entry ledgers (`ADR-006`/`008`), hybrid refund outbox (`ADR-037`), and Platform Ops two-person payout batch approval (`ADR-009` + `migrations/178`) are implemented in `pg-go` and partially/mostly wired in `pg-react`.
- Post-Nov-22 security remediations verified on disk: `migrations/122_refund_approval_requests_rls.sql` enforces property-scoped RLS on `refund_approval_requests`, `migrations/123_payment_intent_quarantine_worker.sql` implements durable quarantine recovery, `migrations/179_webhook_idempotency_claims.sql` enforces webhook claim fencing, and `ERR-PARITY-01` reached `100/100` error-code parity (`CHUNK2_5_VERIFICATION_REPORT.md`).

### 7.2 Challenged Assumptions & Cross-Repo Contradictions (`/grill-me` Findings)

| # | Contradiction / Challenged Assumption | Evidence in `pg-go` vs `pg-react` | User / Production Impact |
|---|---|---|---|
| **C1** | **Broken Owner Payout Approval UI vs Deleted Backend Routes** | `pg-go/internal/api/router_owner.go:182-184` deleted `/owner/payouts/batches/:id/approve*` per amended `ADR-009` (`PAYOUT-02`), moving release authority to Platform Ops (`/platform/payouts/approval-cases*`). Yet `pg-react/src/routes/owner/payouts.tsx:419-426` still renders `"Review & Approve"` on `draft` batches, opening `BatchApprovalModal.tsx:76-119`, which calls `POST /owner/payouts/batches/:id/approve*` (`src/api/payouts.ts:110-131`). Additionally, `pg-go/docs/ARCHITECTURE.md:81` still mentions `"step-up OTP for solo owner"`. | Owners clicking `"Review & Approve"` hit an **unrecoverable HTTP 404** with zero guidance that Platform Ops must approve release. |
| **C2** | **Duplicate Proof Form in `PayPanel.tsx`, Dual Return Routes & H1 Mismatch** | `pg-react/src/components/shared/PayPanel.tsx:320-335` AND `446-468` both render `<ProofUploadForm>` when `showFallbackForm === true` in `cashfree` mode. Dual return routes (`/payment/return` vs `/tenant/pay-return`) exist; `TenantShell.tsx:26` checks `"/tenant/kyc-return"` while `router.tsx:643` mounts `"/tenant/kyc/return"`; `GET /owner/payments/quarantine` (`router_owner.go:66`) has no dedicated UI (`navIndex.ts:21` routes keywords to `unapplied-receipts`). | Tenants clicking `"Paid, not showing?"` see **two duplicate proof upload forms**; KYC return screen can emit duplicate `<h1>` landmarks; quarantined orders lack explicit owner visibility. |
| **C3** | **Stale `UX_SESSIONS.md` Inspection Failure Rule** | `UX_SESSIONS.md` (and `previous-draft-2026-12-24.md`) claimed inspection failure accepts photo *or* notes. Actual `pg-react/src/routes/manager/inspection-new.tsx:88-93,346` strictly requires `!current.photoError && !isValidatingPhoto && !!current.photo` and labels `"Failure Notes (Optional)"`. | Documentation contradicted code; actual UI enforces mandatory photo, though field reliability under poor lighting/connectivity remains untested. |
| **C4** | **Slot Invite `?code=` Link Dropped by `RequireJoin`** | `SlotInviteCard.tsx:115,123` generates `${origin}/join?code=...` for tenants, but `router.tsx:263` wraps `/join` in `RequireJoin`, which redirects unauthenticated users to `/landing` (dropping `?code=`), and `invite.tsx` at `/` does not read `?code=`/`?invite=`. | Prospective tenants tapping a WhatsApp slot-invite link land on `/landing` with **lost invite context** and cannot auto-bind their room terms. |
| **C5** | **Waitlist Backend Implemented with Zero UI** | `pg-go` implements `POST /join/waitlist`, `POST /join/waitlist/accept`, `GET /owner/waitlist`, and `POST /owner/waitlist/:room_id/offer` (`router_api.go:59-60`, `router_owner.go:15-16`, `M-admission.md`), while `pg-react` has **zero** waitlist screens or API calls. | Full rooms offer no waitlist recovery to joiners or waitlist offer controls to owners despite backend support. |
| **C6** | **Split Tenant KYC Onboarding Gate (`router_tenant.go` vs `TenantShell.tsx`)** | `pg-react` keeps `TenantKYCOnboardingGate.tsx` unmounted in `TenantShell.tsx` (matching ADR-005 low-friction read-only access), while `pg-go/internal/api/router_tenant.go:53-73` still enforces `RequireKYCOnboardingPassed()` (`403 auth.forbidden`) on `/points`, `/rewards`, `/inspections`, `/meal-rsvp`, `/menu-poll`, `/hazards`, `/complaints`, `/violations`, `/leaderboard`, `/referrals`. Meanwhile `config.go:199` defaults `FEATURE_KYC_DIGILOCKER=true` (ADR-005 Nov 25 amendment), whereas Nov 22 Patch 1 had briefly set it `false`. | Unverified tenants entering `/tenant/community` hit 6 simultaneous 403 failures (`QueryErrorBanner`), and `/tenant` dashboard's `getTenantPoints` silently 403s. |
| **C7** | **ADR-032 Manager Capability Blindness & 7 Missing Manager Screens** | `handlers_owner_managers.go:22-74` implements **14** `delegableCapabilities` + **4** presets (`front_desk`, `operations`, `finance_assistant`, `custom`), `GET /manager/me/capabilities`, lifecycle endpoints (`deactivate`, `reactivate`, `reset-credentials`, `repair`, `mfa-bootstrap`), and `GET /manager/finance/today`. `owner/facility.tsx:171-181,608-624` renders only **9** read-only pills + `"Grant All Permissions"` (no checkboxes/presets/lifecycle). `ManagerShell.tsx:86-93` ignores `/manager/me/capabilities` and omits **7** capability-gated manager workflows (`slot-invites`, `tenants`, `dues`, `attendance/daily`, `finance/expenses`, `finance/meal-prep`, `payments/:id/refund/requests`), MFA step-up UX, and ADR-032 §D7 solo-owner merged `"Today"` view. | Owners cannot granularly delegate capabilities via UI; managers either lack screens for delegated work or see controls they are unauthorized to use. |
| **C8** | **Platform Ops Workers Health & Shell Gap** | `pg-go` exposes `GET /api/platform/workers/health` (`router_api.go:95`, `router_public.go:53-70`), while `pg-react/src/routes/platform/finance.tsx` does not surface it and `RequirePlatformOps` renders bare `<Outlet />` without a shell, logout, or WCAG landmarks/labels (`UX_UI_AUDIT_REPORT.md` `07`, `10`, `11`, `13`, `14`, `15`, `23`). | Platform Ops cannot see degraded background workers in UI and suffers severe accessibility and session-exit defects. |
| **C9** | **Stale `frontend-handoff.md` Documentation** | `pg-react/docs/architecture/frontend-handoff.md` still cites 54 error codes (actually **100/100**), ADR-004 DigiLocker-first ("Cashfree discontinued OTP-based Aadhaar"), and omits `/owner/finance/*`, `/owner/payouts`, `/owner/attendance`, `/owner/kyc`, and `/platform/finance`. | Engineers and reviewers relying on `frontend-handoff.md` inherit outdated error counts, outdated KYC rationale, and incomplete portal maps. |
| **C10** | **Minor / Guardian Onboarding (`ADR-011`) Incomplete UI vs Disabled Gate + False `"Already paid or waived"` Copy** | `pg-go` has guardian consent routes (`router_owner.go:158-161`) gated behind `FEATURE_MINOR_ONBOARDING=false` (`config.go:200`, `c3_be_05_test.go`: `MINOR_NOT_SUPPORTED`), and `payable.go:23-25` + `handlers_pay_checkout.go:175-186` return `200 OK` `{ mode: "manual", payable: false, availability_status: "MINOR_NOT_SUPPORTED" }` for verified minors. `PayPanel.tsx:177-227` handles `GUARDIAN_CONSENT_REQUIRED` / `AGE_VERIFICATION_REQUIRED` with no action link and **omits `MINOR_NOT_SUPPORTED`**, falling through to `if (!pay.payable ...)` (`lines 218-228`). `join.tsx` lacks DOB input, and `owner/kyc.tsx` lacks guardian review UI. | KYC-verified minor tenants see **`"Already paid or waived"`** on unpaid dues instead of an unsupported-minor notice; guardian/age blocks leave tenants with no self-service or owner UI path. |
| **C11** | **Infrastructure & CI Reality Contradiction** | `pg-go/docs/ARCHITECTURE.md` lists `Neon / Postgres` (and live tests ran on Neon `pg_test` PG `18.7`), whereas `ROADMAP_PLAN.md` & `ADR-035` plan self-managed `PG-LIVE VM` / managed Postgres and state GitHub Actions CI is on hold indefinitely—yet `CHUNK2_5_VERIFICATION_REPORT.md` depends on hosted `.github/workflows/ci.yml` (`pgvector/pgvector:pg17`) to close `PG17-2E`/`PG17-2F` and `CI-RACE-LINUX`. | Ambiguous production DB target and release verification path; PG 18.7 test passes do not guarantee PG 17 parity until reconciled. |
| **C12** | **Backend-Implemented Receipt & Bulk-Cash Flows Unwired in `pg-react`** | `pg-go` implements `GET /tenant/payments/:id/receipt` (`router_tenant.go:38`, `handlers_tenant.go:249`) and `POST /owner/dues/bulk-mark-paid/{preview,confirm}` (`router_owner.go:35-36`, `handlers_owner_dashboard.go:671,760`—note `handlers_owner_dashboard.go:753-813` verifies re-entered `confirmed_total_paise` without step-up OTP, unlike `ROADMAP_PLAN.md` §1). In `pg-react`, `src/api/tenant.ts:1-54` + `tenant/payments.tsx:1-123` only copy ref IDs (zero receipt UI), and `src/api/dues.ts:1-43` + `owner/dues.tsx` only expose single-due `markCashPaid`. | Tenants cannot download formal receipts and owners cannot perform bulk cash reconciliation from the UI despite working backend endpoints. |
| **C13** | **[CRITICAL] Manager Inspections & Meters Call Owner-Only `/owner/{rooms,floors}` Routes** | `pg-react/src/routes/manager/inspection-new.tsx:66-74` and `pg-react/src/routes/manager/meters.tsx:31-38` call `listOwnerRooms` (`GET /owner/rooms`) and `listOwnerFloors` (`GET /owner/floors`), while `pg-go/internal/api/router_api.go:63` restricts `/api/owner/*` to `auth.RequireOwner(...)` and `router_manager.go` has no `/manager/rooms` or `/manager/floors`. | **Complete functional failure for real wardens (`role: "manager"`):** inspections and meter readings receive `403 Forbidden` and empty room/floor dropdowns (only masked when an Owner tests `/manager/*`). |
| **C14** | **[CRITICAL] Global Search (`Cmd+K`) Routes API Hits to 404 `/undefined` + `navIndex.ts` Gaps** | `pg-go/internal/api/handlers_search.go:118-126` returns `{ type, id, title, subtitle }` with **no `path` field**, whereas `pg-react/src/api/search.ts:14-20` types `path: string` and `GlobalSearch.tsx:85-95` navigates to `row.item.path` -> `"/undefined"` -> `NotFoundView`. Additionally, `navIndex.ts:10-58` omits `/owner/payouts` and `/owner/attendance` from `OWNER_NAV` (13 vs 15 sidebar items) and returns `[]` for `platform_ops`. | Every API search hit in `Cmd+K` across Owner, Manager, and Tenant portals navigates to a **404 Not Found** screen. |
| **C15** | **[MEDIUM] Kitchen-Only Manager `403` & Violations Raw UUID / Missing `X-Property-ID`** | `pg-react/src/routes/manager/kitchen.tsx:41-45` unconditionally queries `GET /manager/inspections` (requires `inspections.write` in `router_manager.go:23`). `pg-react/src/routes/manager/violations.tsx:91-106` requires manual raw `Tenant ID` UUID entry instead of selecting from `GET /manager/tenants`, and `logManagerViolation` (`src/api/gamification.ts:232-243`) omits `X-Property-ID`. | Kitchen-only wardens see a `403` error banner on their default landing screen; wardens cannot realistically look up tenant UUIDs in the field to log violations. |

### 7.3 Unvalidated User Hypotheses

- **`Hypothesis`:** First-time tenants understand `"Passbook"` vs `"Dues"` without explanation (`UX_SESSIONS.md` T1).
- **`Hypothesis`:** Non-technical PG owners understand `"UTRs"` and `"Unapplied Receipts"` without plain-language subtitles (`UX_SESSIONS.md` O2).
- **`Hypothesis`:** Prospective tenants clearly understand when they are waiting for owner room assignment vs needing to submit KYC/documents (`UX_SESSIONS.md` J1).
- **`Hypothesis`:** Wardens can reliably capture and upload `< 500 KB` fail photos in real rooms under low light and cellular data (`inspection-new.tsx`).
- **`Hypothesis`:** WhatsApp intents (`wa.me`) and Android SMS relay match how target owners actually prefer sending rent nudges (`REMINDERS.md`, `ROADMAP_PLAN.md`).
- **`Hypothesis`:** Tenants, owners, and wardens use `kn-IN`, `ta-IN`, and `te-IN` comfortably with the translated catalog once hardcoded English strings (`548` literals) and prerendered `/landing` drift are resolved (`UX_UI_AUDIT_REPORT.md`).

### 7.4 Known Risks

| Risk | Likelihood | Impact | Mitigation (Preserving Security / Financial / DPDP Invariants) |
|---|---|---|---|
| **Broken Warden Inspections/Meters, Kitchen 403 & Violations UUID Input** (`C13`, `C15`) | High | High | Add capability-gated `/manager/rooms` & `/manager/floors` endpoints (or wire UI cleanly), gate `kitchen.tsx` inspection summary on `inspections.write`, add tenant selector + `X-Property-ID` in `violations.tsx`. |
| **Global Search `Cmd+K` 404 `/undefined` & `PayPanel` `MINOR_NOT_SUPPORTED` Mislabeling** (`C14`, `C10`) | High | High | Derive deterministic client routes by `(type, id)` or return safe server `path` in `handlers_search.go`; update `navIndex.ts` for all 15 owner routes + `platform_ops`; handle `MINOR_NOT_SUPPORTED` explicitly in `PayPanel.tsx` before `!pay.payable`. |
| **Broken Payout & Duplicate Proof UX in Production** (`C1`, `C2`) | High | High | Remove obsolete `BatchApprovalModal` approve calls in `pg-react`; show Platform Ops maker-checker status; remove duplicate `<ProofUploadForm>` block in `PayPanel.tsx` without weakening server ledger verification. |
| **Release Pipeline App Check Crash, Embedded `dist/` 404 & Vitest / CI Instability** (`L01`, `L07`, `01`) | Medium-High | High | Require `VITE_FIREBASE_APPCHECK_KEY` in release build gate (fail fast; never disable App Check); add branded boot error boundary with SW cache-clear/reload recovery; clean-wipe & sync `pg-go/internal/web/dist/` (closing `TestCacheControlHeaders` 404 on `/fonts/ibm-plex-sans-21.woff2`); triage the 8 Node `v26.13.1` Vitest MSW/timer/Body-stream failures so CI matches local passes. |
| **Public Landing Accessibility, Overflow & Indic Prerender Failures** (`L02`, `L03`, `L04`, `02–06`) | High | High | Fix dark-mode prerendered CTA contrast (`2.35:1` -> `>= 7:1`); add `flex-wrap` in `prerender-landing.mjs:220`; localize prerendered `/landing` and `/`, `/activation`, `/join`; remove duplicate `ThemeToggle`. |
| **Join Drop-Off from Lost `?code=`** (`C4`; *waitlist UI `C5` deferred*) | High | Medium-High | Preserve `?code=`/`?invite=` across `/`, `/login`, and `/join` (P0). Waitlist UI (`C5`) is **approved as deferred** beyond initial launch. |
| **Unverified-Tenant 403 Errors on Community / Dashboard** (`C6`) | High | Medium | **Approved P0 decision:** Align UI gating/messaging on `/tenant/community`, `/tenant/rewards`, and dashboard `points` to backend `RequireKYCOnboardingPassed` — **keep backend authorization unchanged**, never swallow unrelated `403`s, and never relax backend policy for UX convenience. |
| **Manager Capability & MFA Blindness** (`C7`) | Medium-High | Medium-High | **P0:** Fix existing manager inspection, kitchen, meter, and violation workflows (no false `403`s for real wardens). **Deferred beyond initial launch:** interactive ADR-032 capability presets, capability lifecycle controls in `facility.tsx`, and the 7 additional unbuilt manager screens. |
| **Authenticated Portals Never Live-Audited** (`UX_UI_AUDIT_REPORT.md` §6) | High | High | Execute read-only authenticated Chrome + keyboard + Indic audit across Platform Ops, Owner, Manager, and Tenant before launch. |
| **Open External / Sandbox / PG17 / Legal Gates** (`REF-02`, `POUT-01`, `KYC-05/06`, `AUTH-01/03`, `PG17-2E/2F`, `CI-RACE-LINUX`) | Medium | High | Maintain deployment **HOLD** until Cashfree refund/payout/KYC sandbox tests, Firebase/CORS checks, PG17 CI parity, `neondb_owner` rotation, and legal KYC retention sign-off pass. |

---

## 8. Constraints & Boundaries

### Technical Constraints (`Verified Fact`)

- **Backend:** Go 1.26 modular monolith (`cmd/server`, `cmd/migrate`, 13 job binaries in `cmd/*`) with 4-role PostgreSQL topology (`pgapp_app`, `pgapp_maint`, `pgapp_worker`, `pgapp_platform_ops`) and forced RLS (`docs/ARCHITECTURE.md`, `internal/config/config.go`). Scale design envelope: `1–10` properties, `50–500` tenants, `5–20` staff (design target, not measured load ceiling).
- **Frontend:** React 19 + TypeScript + Vite 8 + TanStack Router + TanStack Query v5 + Tailwind v4 PWA (`src/sw.ts` keeps `/api/*` strictly `NetworkOnly`; `src/lib/passbookCache.ts` allows opt-in, user-isolated, aggregate-only Passbook summary caching for max `1 hour`).
- **Money & State Invariants:** Integer paise only; double-entry balanced journals; Universal Lock Hierarchy (`ADR-008`); triple-path `dues` locking (`ADR-006`); hybrid transactional outbox for refunds (`ADR-037`); atomic signed snapshots for Platform Ops two-person payout approval (`ADR-009`, `migrations/178`); strict `ADR-017` Checkout precedence (`paymentDetails > redirect > error`).
- **PWA Auth Boundary (`ADR-036`):** Pure PWA uses 15m in-memory JWT + 30d `HttpOnly` `SameSite=Strict` `pg_refresh_token` cookie + minute-12 Web Locks refresh. Native app-resume biometrics (`BiometricPrompt`/`LocalAuthentication`) and FCM are deferred until a Capacitor wrapper is built (`window.pgBiometricGate` seam).

### User, Accessibility & Localization Constraints (`Verified Fact`)

- Minimum supported viewport `320px` with zero horizontal overflow; `>= 44px` touch targets; thumb-zone bottom bars on field/tenant flows; `>= 16px` phone form inputs; WCAG 2.2 AA contrast (`>= 4.5:1` text, `>= 3:1` `--border-control` borders); semantic `.t-*` typography and `DESIGN_SYSTEM.md` token discipline (`npm run lint:palette`, `lint:type`).
- Four supported locales (`en-IN`, `te-IN`, `ta-IN`, `kn-IN`) with `1,396` catalog keys and `100/100` error-code parity—subject to closing `548` remaining hardcoded strings (`check-i18n.mjs`) and prerendered Indic HTML drift.

### Business & Compliance Constraints (`Verified Fact`)

- **DPDP Act 2023 & Aadhaar Act (§8A):** DPDP Sections 3–17 and Rules 3, 5–16 (including Rule 6 safeguards, Rule 8 retention/erasure, Rule 10 verifiable parental consent) follow the scheduled **May 13, 2027** commencement note (`aadhaar-data-policy.md` §4). Zero persistent raw 12-digit Aadhaar storage; AES-256-GCM encryption (`KYC_DOC_CRYPTO_KEY`); atomic erasure on `RevokeConsent`/`VacateTenant`; category retention schedule (`KYC-05`) remains **draft pending legal sign-off**.
- **Minor & KYC Policy Gates:** `FEATURE_MINOR_ONBOARDING` defaults `false` (`config.go:200`, `MINOR_NOT_SUPPORTED`); `FEATURE_KYC_DIGILOCKER` defaults `true` (`config.go:199`, `ADR-005` Nov 25 amendment); Aadhaar OTP remains `410 Gone` (`router_tenant.go:30-31`).
- **Mandatory Two-Person Payout Control:** Even solo-owner properties require Platform Ops maker + independent checker approval before batch dispatch/export (`ADR-009` amendment, `M7-go-live-checklist.md` §4).

### Scope Boundaries & Approved Product-Owner Decisions (2026-12-24)

- **In Scope (P0 Launch):**
  - Core **Tenant** rent payment, proof submission, verification status, and **formal receipt download** (`GET /tenant/payments/:id/receipt`, verified payments only).
  - Core **Owner** dues review, UTR verification, reminders, **bulk-mark-cash-paid** *(preview, explicit amount + final confirmation, per-payment audit trail/idempotency — **security review gate required on confirmation policy/step-up OTP before implementation**)*, and payout visibility/submission strictly under **ADR-009** (*Awaiting Platform Ops Verification*; **zero owner self-approval**).
  - Existing critical **Manager/Warden** workflows (kitchen headcount, room/floor inspections, meter readings, hazards, and violations — fixing `403` and UUID defects).
  - **Pending Tenant** onboarding, invite `?code=` handoff, and KYC completion; clear **KYC-gated states** aligned to backend `RequireKYCOnboardingPassed` for Community, Rewards, and Dashboard points.
  - Explicit **`MINOR_NOT_SUPPORTED`** rejection notice in `PayPanel.tsx` (`FEATURE_MINOR_ONBOARDING=false`; never `"Already paid or waived"`).
  - **Platform Ops** `/platform/finance` shell, WCAG 2.2 AA accessibility, worker health panel, and strict maker-checker controls.
- **Deferred Beyond Initial Launch:**
  - Waitlist UI (`C5`).
  - Seven unbuilt delegated manager screens (`C7`).
  - ADR-032 interactive capability presets in `facility.tsx` (`C7`).
  - Guardian consent & guardian review UI (`ADR-011` / `C10`, gated on legal DPDP Rule 10 sign-off).
- **Out of Scope (Do Not Imply Current Support):** Native iOS/Android Capacitor biometric app; offline-first payment, KYC, or inspection mutations (only opt-in 1h aggregate Passbook viewing exists); minor tenant onboarding at launch while `FEATURE_MINOR_ONBOARDING=false`; owner-only payout self-approval bypasses; AI credit scoring or secondary commercial use of KYC data.
- **Open Production Infrastructure Gate (`C11`):** Production PostgreSQL hosting (**Neon** vs. self-managed **PG-LIVE VM / ADR-035**) and the **CI-on-hold** release gate remain explicitly **open**. Do not launch until hosting target, ADR/doc reconciliation, backup/restore ownership, and repeatable deployment verification are approved.
- **Future / Deferred:** Capacitor native wrapper (`ADR-036`), FCM push (`ROADMAP_PLAN.md`), minor/guardian onboarding post-legal sign-off (`ADR-011` / `KYC-05`), and multi-owner Cashfree Easy Split / PA-PG licensing (`ADR-006`).

---

## 9. Research Summary

### Epistemic Classification Summary

| Category | Summary of Current Standing |
|---|---|
| **`Verified Fact`** | Complete backend/frontend route topology, financial/security ADRs (004–011, 032–037, ADR-017), **2026-12-23 verification snapshot** (`CHUNK2_5_VERIFICATION_REPORT.md`: `pg-go` 10/10 Chunk 2–5 offline packages; `pg-react` `59/59` Vitest files / `330/330` tests, `100/100` error-code parity; live PG `18.7` RLS/IDOR/DB-05/webhook-idempotency passes), **2026-12-24 read-only baseline check in this workspace** (`pg-go`: `go vet ./...` PASS, `TestGate07_LockSafetyStaticLinter` PASS, 10/10 Chunk 2–5 offline packages PASS, `go test -p 2 -count=1 ./...` `55/56` packages PASS with 1 pre-existing `internal/web` `TestCacheControlHeaders` 404 failure on `/fonts/ibm-plex-sans-21.woff2` from stale embedded `dist/` corroborating Finding `01`; `pg-react`: `npm run lint` [`oxlint`, palette, typography, `check-i18n.mjs` 1,396 keys / 548 literals, `check-policy-parity.mjs`], `npx tsc --noEmit`, `tsc -b`, `check-company.test.mjs` `7/7`, and `check:error-codes` `100/100` all PASS, while `vitest run` on Node `v26.13.1` passed `62/70` files and failed `8/70`—`auth.test.ts`, `client.test.ts`, `contract.test.ts`, `refunds.test.ts`, `timeout.test.ts`, `financeIdempotency.test.ts`, `refreshMfaFlags.test.ts`, `usePayDue.test.tsx`—due to fetch/MSW/timer timeouts & `Body` stream errors), live public-route Chrome audit (`UX_UI_AUDIT_REPORT.md`), and the **15 cross-repo contradictions / runtime failures** documented in §7.2 (`BatchApprovalModal` 404, `PayPanel` duplicate form & `MINOR_NOT_SUPPORTED` fallthrough, `?code=` drop, split KYC gate, missing manager/waitlist/quarantine/receipt/bulk-cash UIs, `/platform/finance` a11y gaps, real-warden 403s on `/owner/{rooms,floors}` & `/manager/inspections`, `Cmd+K` 404 `/undefined`, violations UUID/`X-Property-ID` gaps). |
| **`Engineering Inference`** | Predicting specific user failures where frontend UI calls deleted routes (owner payout approve -> 404) or owner-only routes (`role: "manager"` -> 403 on inspections/meters), hits unaligned backend gates (`/tenant/community` -> 403, `kitchen.tsx` -> 403), drops `?code=` on `/join`, navigates `Cmd+K` hits to `"/undefined"`, mislabels `MINOR_NOT_SUPPORTED` as `"Already paid or waived"`, or renders duplicate forms in Cashfree fallback mode. |
| **`Hypothesis`** | All comprehension and preference claims from `UX_SESSIONS.md` and `UX_VALIDATION.md` (whether strangers understand `Passbook`, `UTRs`, `pending_allocation`, mandatory inspection photo in field conditions, WhatsApp vs SMS preference, or Indic UI clarity). |
| **`Unknown`** | Real-world task completion rates, drop-off percentages, customer willingness to pay, support-ticket drivers, network/device constraints on Indian PG sites, authenticated portal live Chrome metrics, PG `17.x` CI parity, and legal KYC retention durations. |

### Missing Primary User Research & Concrete Validation Plan

No customer interviews, user surveys, support logs, analytics funnels, or live usability recordings exist in either repository. To close this gap without fabricating evidence:

1. **Moderated Silent Usability Sessions (`pg-react/docs/UX_VALIDATION.md`):** Recruit 5 first-time participants per core role (Tenant, Owner, Warden/Manager, Joiner) who did **not** build the app. Run T1, T2, O1, O2, O3, J1, and W2 using prediction sheets, zero UI coaching, and `<= 1` domain clarification. Record first tap, pauses (`>= 3s`), wrong paths, urges to speak, and comprehension answers.
2. **Contextual Field Inquiry & Indic Language Verification:** Shadow wardens doing real room inspections/meter reads on mid-range Android devices over mobile data, and test `kn-IN`, `ta-IN`, `te-IN` copy comprehension with native speakers (closing `AUDIT_AUTH_KYC_I18N_THEME.md` human linguistic QA).
3. **Authenticated Live Browser Audit (`UX_UI_AUDIT_REPORT.md` §6):** Execute the 6 structural/accessibility probes across Desktop (`1440×900`), Tablet (`768×1024`), and Mobile (`390×844`) plus real `Tab` focus checks for Platform Ops, Owner, Manager, and Tenant after authorized sign-in (strictly read-only; no real money moves).

---

## 10. Recommended Next Steps

Aligned to the approved **3-tier implementation priority** (§8):

### P0 — Launch Critical (Core Product & Release Integrity)

| Action Item | Primary Owner(s) | Exit / Acceptance Evidence |
|---|---|---|
| **Fix real-warden `403`s & manager field defects** (`C13`, `C15`): add `/manager/{rooms,floors}` + wire `inspection-new.tsx` & `meters.tsx`; gate `kitchen.tsx` inspection summary on `inspections.write`; replace raw UUID input in `violations.tsx` with tenant selector + `X-Property-ID`; verify hazard triage flows under real `manager` roles. | Full-stack (`pg-go` + `pg-react`) | Tests pass under real `manager` role; zero `403` dead-ends in W1/W2 (kitchen, inspections, meters, hazards, violations). |
| **Fix `Cmd+K` search, `PayPanel`, invite handoff & H1** (`C2`, `C4`, `C10`, `C14`): fix `GlobalSearch.tsx` `"/undefined"` 404 routing & `navIndex.ts`; remove duplicate `<ProofUploadForm>`; show explicit **`MINOR_NOT_SUPPORTED`** rejection notice (`FEATURE_MINOR_ONBOARDING=false`; never `"Already paid or waived"`); preserve `/join?code=` across `RequireJoin` & `invite.tsx`; fix `TenantShell.tsx` `ROUTES_WITH_OWN_H1` (`"/tenant/kyc/return"`). | Full-stack (`pg-go` + `pg-react`) | Zero `403`/`404` dead-ends in T1, J1, or `Cmd+K`; explicit minor-unsupported message verified. |
| **Strict ADR-009 payout handoff** (`C1`): remove `BatchApprovalModal.tsx` approval action & deleted `/owner/payouts/batches/:id/approve*` calls; show *Awaiting Platform Ops Verification*; zero Owner self-approval. | Frontend + Product | Owner sees status & audit trail only; Platform Ops maker-checker controls intact. |
| **Formal Tenant receipt download** (`C12`): wire `GET /tenant/payments/:id/receipt` in `Passbook` — verified payments only; never issue for unverified claims. | Frontend + Backend | Receipt download works for settled payments and is blocked/absent for unverified claims. |
| **Owner bulk-mark-cash-paid** (`C12`): complete **mandatory security review of confirmation policy** (step-up OTP vs. threshold vs. amount re-entry, batch idempotency, partial-failure/retry handling) **before** implementing the P0 UI (`preview` + explicit amount + final confirmation + per-payment audit trail). | Security + Backend + Frontend | Signed-off security policy + verified batch preview/confirm/audit/idempotency tests. |
| **KYC-gate UI alignment** (`C6`): keep backend `RequireKYCOnboardingPassed` unchanged; show clear KYC completion prompt / locked state on Community, Rewards, and Dashboard points without hiding unrelated `403`s. | Frontend | Zero raw `403` banners for unverified tenants; backend authorization unchanged. |
| **Platform Ops shell, a11y & worker health** (`C8`, `07–15`, `23`): wrap `/platform/finance` in `PlatformShell` with logout, WCAG 2.2 AA form/tab/alert/landmark fixes, `navIndex` entries, and `/api/platform/workers/health` panel. | Frontend | `/platform/finance` passes `probe-core.js` & `probe-focus.js`; worker health visible. |
| **Release & public audit blockers** (`L01–L04`, `L07`, `01–06`): enforce `VITE_FIREBASE_APPCHECK_KEY` in release build; add branded boot error boundary with SW recovery; clean-wipe & sync `pg-go/internal/web/dist/` (resolving `TestCacheControlHeaders` 404); fix dark-mode CTA contrast, mobile footer `flex-wrap`, Indic prerender parity, duplicate `ThemeToggle`, and 8 Node `v26.13.1` Vitest failures (`62/70` -> `70/70`). | Frontend + Release/Ops | `probe-core.js` shows `contrastFail=0`, `overflow=0px` at `390px` across all 4 locales; `internal/web` and `vitest run` pass `100%`. |

### P1 — Post-Core Stabilization (Validation, Governance & Operational Completeness)

| Action Item | Primary Owner(s) | Exit / Acceptance Evidence |
|---|---|---|
| **Primary user research & silent usability sessions:** run T1, T2, O1, O2, J1, W2 with 5 first-time participants per role + native-speaker Indic linguistic QA (`kn-IN`, `ta-IN`, `te-IN`). | Product / UX Research | Completed prediction sheets establishing real baselines (moving metrics from `Unknown`). |
| **Authenticated portal live audits:** read-only Chrome + keyboard audit across Platform Ops, Owner, Manager, and Tenant (`UX_UI_AUDIT_REPORT.md` §6). | QA / UX | `0` P0/P1 findings across all 4 authenticated portals. |
| **Finance & Privacy telemetry approvals:** approve North-Star definition (**Verified Due Resolution Rate**), event schema, minimisation, retention, and DPDP legal review before collecting any behavioral telemetry. | Finance + Privacy/Legal + Engineering | Signed-off metric definitions and telemetry contract. |
| **Cross-repo documentation reconciliation & post-launch polish:** update `frontend-handoff.md` & `ARCHITECTURE.md` § Payout summary (`C1`, `C9`); address non-blocking P3 polish notes (`20–23`), `"Passbook"`/`"UTRs"` IA refinements, and quarantine screen visibility. | Docs + Frontend | Docs match implemented code and ADRs; P3 backlog triaged. |

### Pre-Launch Hard NO-GO Gates (Must Close *Before* Production Launch)

*(Explicitly **not** post-launch stabilization tasks — production launch remains **HOLD** until every gate below closes.)*

| Action Item | Primary Owner(s) | Exit / Acceptance Evidence |
|---|---|---|
| **External, CI, infra & legal hard gates (`C11`):** reconcile **Neon vs. PG-LIVE VM (`ADR-035`)** + CI-on-hold; define backup, restore, monitoring & maintenance ownership; establish repeatable migration/deployment verification; execute `CI-RACE-LINUX` & `PG17-2E/2F` on PG 17; close `REF-02`, `POUT-01`, `AUTH-01/03`, `KYC-05/06`, `C3-CF-01`, `C3-KMS`; rotate exposed `neondb_owner` password; obtain legal sign-off on KYC retention schedule (`aadhaar-data-policy.md` §4.4). | Backend + Platform Ops + Legal | `CHUNK2_5_VERIFICATION_REPORT.md` & `SECURITY_OPEN_ITEMS_REGISTER.md` updated from `NO-GO` to `GO`. |

### Deferred — Future Functionality (Explicitly Out of Initial Launch)

- Waitlist UI (`C5`).
- Seven unbuilt delegated manager screens (`C7`).
- ADR-032 interactive capability presets in `facility.tsx` (`C7`).
- Guardian consent & guardian review UI (`ADR-011` / `C10`, pending DPDP Rule 10 legal sign-off).
- Native Capacitor wrapper, biometric resume (`ADR-036`), and FCM push.

---

## 11. Source Register

All file paths below were verified directly on disk across `c:\Users\divak\Downloads\pg-go` and `c:\Users\divak\Downloads\pg-react`.

### `pg-go` (`c:\Users\divak\Downloads\pg-go`)

- `CONTRACT.md` — authoritative HTTP & error-code contract
- `docs/ARCHITECTURE.md` — system architecture, pool topology, module map, invariants
- `docs/ROADMAP_PLAN.md` — PG-LIVE VM decision, CI-on-hold note, bulk mark-paid & delivery slices
- `docs/M7-go-live-checklist.md` — production payout & two-person maker-checker checklist
- `docs/SECURITY_OPEN_ITEMS_REGISTER.md` — Chunks 2–5 open/closed security, KYC, and sandbox items
- `docs/finance_roi.md` — money taxonomy, double-entry ledger scenarios, zero-tolerance tie-out rules
- `docs/compliance/aadhaar-data-policy.md` — DPDP Act 2023 (May 13, 2027 legal timing), Aadhaar minimization, draft retention matrix
- `docs/compliance/chunk3-external-dependencies.md` — Chunk 3 external dependency closure scope
- `docs/audits/UX_UI_AUDIT_REPORT.md` — 2026-12-23 live public-route Chrome audit & source findings (`L01–L07`, `01–23`)
- `docs/audits/PG_Cashflow_End_to_End_Audit_2026-11-22.md` — Nov 2026 end-to-end audit baseline
- `docs/audits/chunk2-5-closure/CHUNK2_5_VERIFICATION_REPORT.md` — Chunks 2–5 offline/WSL/PG18.7 verification & `ERR-PARITY-01` closure
- `docs/audits/chunk2-5-closure/CHUNK2_5_CLOSURE_REGISTER.md` — Chunks 2–5 closure tracking
- `docs/adr/004-tenant-identity-digilocker.md` — historical DigiLocker-first ADR (superseded by ADR-005)
- `docs/adr/005-low-friction-tenant-kyc-policy.md` — current low-friction KYC policy (OCR + Secure QR + manual review + default DigiLocker)
- `docs/adr/006-payment-collection-cashfree.md` — Cashfree PG abstraction, triple-path `dues` lock, race-loser handling, SAQ-A
- `docs/adr/007-deposit-liability-accounting.md` — deposit liability, daily proration, departure netting
- `docs/adr/008-gateway-clearing-reconciliation.md` — Universal Lock Hierarchy, Resolve-then-Lock, `gateway_clearing`, derived statuses
- `docs/adr/009-payout-approval-lifecycle.md` — payout batch lifecycle & 2026-12-20 Platform Ops two-person maker-checker amendment
- `docs/adr/011-minor-tenant-dpdp-compliance.md` — minor protection, guardian KYC, gamification isolation
- `docs/adr/032-delegated-manager-capabilities.md` — `manager_capabilities`, fail-closed Migration 084 addendum, solo-owner `"Today"` view
- `docs/adr/033-slot-invites-and-occupancy.md` — room-bound `slot_invites` and bed reservation
- `docs/adr/035-deployment-vps-managed-postgres.md` — VPS + managed Postgres deployment target
- `docs/adr/036-biometric-auth-pwa-vs-native-wrapper.md` — Pure PWA session model vs future Capacitor biometric wrapper
- `docs/adr/037-chunk5-hybrid-refund-dispatch.md` — hybrid transactional outbox refund dispatch
- `docs/modules/M-admission.md` — admission, waitlist, slot-invite, and referral journeys
- `internal/api/router_api.go`, `router_public.go`, `router_owner.go`, `router_tenant.go`, `router_manager.go` — HTTP route groups & auth/capability middleware
- `internal/api/middleware_kyc.go` — `KYCOnboardingGateState`, `RequireKYCVerified`, `RequireKYCOnboardingPassed`
- `internal/api/handlers_owner_managers.go` — 14 `delegableCapabilities` and 4 capability presets
- `internal/api/handlers_tenant.go` — `TenantPaymentReceipt` (`GET /tenant/payments/:id/receipt`)
- `internal/api/handlers_owner_dashboard.go` — `BulkMarkCashPaidPreview` & `BulkMarkCashPaidConfirm`
- `internal/api/handlers_search.go` — `Search` response shape (`type`, `id`, `title`, `subtitle` without `path`)
- `internal/api/payable.go`, `internal/api/handlers_pay_checkout.go` — `tenantPayability` & `TenantDuePay` (`MINOR_NOT_SUPPORTED`)
- `internal/api/c3_02_age_payability_test.go`, `internal/api/c3_be_05_test.go` — `AGE_VERIFICATION_REQUIRED` & `MINOR_NOT_SUPPORTED` guards
- `internal/config/config.go` — `FeatureKYCDigiLocker` (`:199`), `FeatureMinorOnboarding` (`:200`), env validation
- `internal/apierr/error-codes.json` — canonical 100 machine-readable error codes
- `migrations/122_refund_approval_requests_rls.sql` — forced property-scoped RLS on `refund_approval_requests`
- `migrations/123_payment_intent_quarantine_worker.sql` — durable quarantine recovery for superseded Cashfree orders
- `migrations/178_platform_ops_payout_approval_snapshots.sql` — signed two-person payout approval snapshots
- `migrations/179_webhook_idempotency_claims.sql` — webhook idempotency claim fencing

### `pg-react` (`c:\Users\divak\Downloads\pg-react`)

- `docs/adr/ADR-017-cashfree-web-checkout.md` — modal checkout state machine, verification & polling backstop
- `docs/UX_SESSIONS.md` — heuristic session log (2026-09-16)
- `docs/UX_VALIDATION.md` — critical journeys & moderated silent-test protocol
- `docs/DESIGN_SYSTEM.md` — semantic tokens, `.t-*` typography, 44px touch targets, QA checklist
- `docs/BRAND_VOICE.md` — one-ledger product promise & copy rules
- `docs/CRAFT.md` — slow/fast lanes & money/auth invariants
- `docs/MOBBIN_DECISIONS.md` — pattern adoption log
- `docs/REMINDERS.md` — reminder specification
- `docs/architecture/frontend-handoff.md` — role workflows & route documentation (flagged for stale counts/routes)
- `docs/implementation/auth-kyc-i18n-theme.md` — auth/theme/i18n implementation notes & caveats
- `src/router.tsx` — TanStack Router route tree, role guards, `AuthRedirect`, `RequirePlatformOps`
- `src/sw.ts` — service worker (`NetworkOnly` on `/api/*`, navigation exclusions)
- `src/lib/passbookCache.ts` — opt-in 1h aggregate-only offline Passbook summary cache
- `src/lib/navIndex.ts` — Cmd+K role navigation index (omits `/owner/payouts` & `/owner/attendance`; `[]` for `platform_ops`; `unapplied-receipts` quarantine keywords)
- `src/api/search.ts` & `src/components/search/GlobalSearch.tsx` — `SearchResult.path` expectation vs `"/undefined"` navigation
- `src/api/dues.ts` & `src/routes/owner/dues.tsx` — single-due `markCashPaid` only (no bulk mark-cash-paid)
- `src/api/tenant.ts` & `src/routes/tenant/payments.tsx` — Passbook ref-copy only (no `GET /tenant/payments/:id/receipt` call)
- `src/api/gamification.ts` — `listOwnerRooms`, `listOwnerFloors`, `listManagerInspections`, `logManagerViolation` (omits `X-Property-ID`)
- `src/components/shared/PayPanel.tsx` — Cashfree + manual UPI checkout, duplicate `<ProofUploadForm>` defect, `MINOR_NOT_SUPPORTED` fallthrough to `"Already paid or waived"`
- `src/components/shared/TenantKYCCard.tsx` — fail-closed DigiLocker/QR/Upload UI & 10-min expiry handling
- `src/components/shared/TenantKYCOnboardingGate.tsx` — unmounted full-screen KYC gate component
- `src/components/layout/TenantShell.tsx` — `ROUTES_WITH_OWN_H1` (`"/tenant/kyc-return"` mismatch)
- `src/components/layout/ManagerShell.tsx` — 6 nav items, bottom sticky bar, language prompt, missing `/manager/me/capabilities`
- `src/components/owner/BatchApprovalModal.tsx` & `src/routes/owner/payouts.tsx` & `src/api/payouts.ts` — obsolete owner payout approval calls vs deleted `pg-go` routes
- `src/components/owner/SlotInviteCard.tsx` & `src/routes/invite.tsx` & `src/routes/join.tsx` — `/join?code=` link vs `RequireJoin` drop & hardcoded English
- `src/routes/owner/facility.tsx` & `src/routes/owner/kyc.tsx` — 9/14 read-only manager capability pills & KYC review
- `src/routes/manager/inspection-new.tsx`, `meters.tsx`, `kitchen.tsx`, `violations.tsx` — `/owner/{rooms,floors}` 403s, unconditional `/manager/inspections` 403, raw `Tenant ID` UUID input, and mandatory photo-on-fail stepper
- `src/routes/tenant/dashboard.tsx`, `src/routes/tenant/community.tsx`, `src/routes/tenant/kyc-return.tsx`, `src/routes/tenant/pay-return.tsx`
- `src/routes/platform/finance.tsx` — 4-tab Platform Ops finance & recovery view
- `scripts/prerender-landing.mjs` — prerendered landing HTML (`flex-wrap` omission & `"Aadhaar KYC"` drift)
