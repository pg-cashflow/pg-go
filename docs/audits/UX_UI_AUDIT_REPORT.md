# PG Cashflow — UX/UI Audit Report

**Status:** `PARTIAL — PUBLIC LIVE AUDIT COMPLETE · /login VERIFIED · AUTHENTICATED JOURNEYS AWAITING USER SIGN-IN`
**Date:** 2026-12-23
**Browser:** Chrome `159.0.8154.113` (isolated profile `%TEMP%\chrome-audit-profile`, CDP bound to `127.0.0.1:9222`)
**Served Target:** `pg-go/internal/web/dist/` (synced locally from clean `pg-react` HEAD `5d17310`, built `2026-12-23 07:51:51`, previewed at `http://127.0.0.1:8088`)
**Backend Target:** `pg-go` HEAD `0a585cb` — **LIVE** at `http://127.0.0.1:8080` (Neon `pg_test`, `AUTO_MIGRATE=0`, `/healthz` `200 {"status":"ok"}`). Embedded SPA parity, headers (`no-cache, must-revalidate` on HTML; `immutable` on hashed assets), `404` on missing dotted assets, and `404` on unauthenticated `GET /api/me` **verified directly on `127.0.0.1:8080`** matching `:8088` 100%.
**Viewports Tested Live:** Desktop (`1440×900`), Tablet (`768×1024`), Mobile (`390×844`)
**Locales Tested Live:** `en-IN` (full public), `kn-IN` / `ta-IN` / `te-IN` (mobile spot-check on `/landing`, `/login`)
**Excluded:** Frozen legacy operator shell (`pg-go/web/` at `/app/`)
**Raw Probe Output:** `scratch/results/live-public-audit.json` · **Screenshots:** 21 PNGs in artifact `screenshots/`

> **Evidence distinctions:**
> - **LIVE** = directly measured in Chrome `159.0.8154.113` against the rendered DOM / screenshot.
> - **SOURCE** = verified in `pg-react` / `pg-go` source files (pending live authenticated confirmation where noted).
> - **Local sync ≠ release baseline:** `pg-go/internal/web/dist/` was synced locally for audit only; Finding 01 remains **open** until incorporated into the committed release artifact.
> - **No UI code was modified during this audit.**

---

## 1. Executive Summary

| Workstream | Status |
| --- | --- |
| Production SPA build provenance | Synced locally (open in committed release baseline) |
| Six structural probes (`probe-*.js`) | **Executed live** across 8 public routes × 3 viewports (`exit 0`) |
| Public route sweep (`probe-routes.js`) | **6 / 6 PASS** (`0` broken links) |
| Public screenshot & visual pass | **21 PNGs captured** across 3 viewports + 3 Indic locales |
| Real `Tab` focus & `:focus-visible` test | **Complete** on `/landing`, `/`, `/login` (public) |
| WCAG 2.2 token contrast + live computed contrast | **Complete** on public routes (dark mode default) |
| Policy & i18n static parity checks | **PASS** (`1,396` keys, 100% parity across 4 locales) |
| Authenticated journeys (Platform Ops / Owner / Manager / Tenant) | **Ready — awaiting user sign-in** in visible Chrome (`127.0.0.1:9222`, `http://127.0.0.1:8080/login`) |

### Counts (separated by verification layer)

- **Live-confirmed public-route defects:** `1` Critical (P0), `3` Major (P1), `3` Accessibility (P1–P3 — `L02` reclassified to Accessibility/P1 per WCAG 1.4.3 AA; `L06` AAA focus outline; `14` missing `<main>` / skip link), `1` Note (P3 — `L05` verified passing WCAG 2.5.8 AA spacing exception)
- **Source/static findings (pending live auth verification or covering non-rendered views):** `1` Critical (P0 — release baseline), `6` Major (P1), `8` Accessibility (P1–P3), `4` Note (P3)

---

## 2. Live Public-Route Measurements (`1440×900`, `768×1024`, `390×844`)

| Route | VP | `h1` | `main` | Skip Link | Overflow | Contrast Fail | Min–Max Ratio | Tap `<24px` | Unnamed | Console / Net Err |
| --- | --- | ---: | ---: | --- | ---: | ---: | --- | ---: | ---: | --- |
| `/landing` | 1440 | 1 | 1 | false | `0px` | **2** | `2.35–16.17` | **16** | 0 | 0 / 0 |
| `/landing` | 768 | 1 | 1 | false | `0px` | **2** | `2.35–16.17` | **14** | 0 | 0 / 0 |
| `/landing` | 390 | 1 | 1 | false | **`54px`** | **2** | `2.35–16.17` | **10** | 0 | 0 / 0 |
| `/` (invite) | 1440 / 768 / 390 | 1 | **0** | false | `0px` | 0 | `7.06–16.17` | **1** | 0 | 0 / 0 |
| `/login` | 1440 / 768 / 390 | **0** (crash) | **0** | false | `0px` | 0 | `16.17` | **1** | 0 | 0 / 0* |
| `/terms` | 1440 / 768 / 390 | 1 | 1 | false | `0px` | **1** | `2.35–16.17` | **7** | 0 | 0 / 0 |
| `/privacy` | 1440 / 768 / 390 | 1 | 1 | false | `0px` | **1** | `2.35–16.17` | **7** | 0 | 0 / 0 |
| `/refund-policy` | 1440 / 768 / 390 | 1 | 1 | false | `0px` | **1** | `2.35–16.17` | **7** | 0 | 0 / 0 |
| `/contact` | 1440 / 768 / 390 | 1 | 1 | false | `0px` | **1** | `2.35–16.17` | **7** | 0 | 0 / 0 |
| `/audit-missing-route` | 1440 / 768 / 390 | 1 | **0** | false | `0px` | 0 | `7.06–16.17` | 0 | 0 | 0 / 0 |

*\*`/login` threw a caught React/router error boundary displaying `"Something went wrong! Hide Error / Missing VITE_FIREBASE_APPCHECK_KEY in production/staging build"`.*

### Live `Tab` focus measurements (Desktop `1440×900`, real CDP `Tab` keypresses)

| Route | Stop | Element | `:focus-visible` | Outline | Occluded | Semantics |
| --- | ---: | --- | --- | --- | --- | --- |
| `/landing` | 1–4 | `PG Cashflow`, `Portals`, `The Ledger`, `Aadhaar KYC` | `true` | `1.6px solid rgb(80–84, 186–189, 160–162)` | `null` | `ok` |
| `/` (invite) | 1 | `button "Change theme"` (duplicate #1) | `true` | `1.6px solid rgb(79, 187, 160)` | `{"tag":"svg"}` | `ok` |
| `/` (invite) | 2 | `button "Change language"` | `true` | `1.6px solid rgb(79, 187, 160)` | `null` | `ok` |
| `/` (invite) | 3 | `button "Change theme"` (duplicate #2) | `true` | `1.6px solid rgb(79, 187, 160)` | `null` | `ok` |
| `/` (invite) | 4 | `a "PG Cashflow"` | `true` | `1.6px solid rgb(79, 187, 160)` | `null` | `ok` |
| `/login` | 1 | `button "Show Error"` | `true` | `1.6px solid rgb(79, 187, 160)` | `null` | `ok` |

### Live Indic locale spot-checks (Mobile `390×844`)

| Locale | Route | `<html lang>` | Overflow | Clipped | `h1` Rendered | Scripts Detected |
| --- | --- | --- | ---: | ---: | --- | --- |
| `en-IN` | `/landing` | `en-IN` | **`54px`** | 0 | `"Live dignified. Settle transparently."` | Latin only |
| `kn-IN` | `/landing` | `kn-IN` | **`64px`** | 0 | `"Live dignified. Settle transparently."` | Latin only (`kannada: false`) |
| `ta-IN` | `/landing` | `ta-IN` | **`64px`** | 0 | `"Live dignified. Settle transparently."` | Latin only (`tamil: false`) |
| `te-IN` | `/landing` | `te-IN` | **`64px`** | 0 | `"Live dignified. Settle transparently."` | Latin only (`telugu: false`) |

`landing-kn-IN-mobile.png`, `landing-ta-IN-mobile.png`, and `landing-te-IN-mobile.png` are all **exact 15,160-byte duplicates** of English content, confirming prerendered `/landing` never updates its copy for Indic locales.

---

## 3. Verified Findings

### Critical (P0)

#### L01 · [Critical / P0 — resolved locally, OPEN in CI/release pipeline] · [LIVE] · `/login` (all 3 viewports & all 4 locales)
**`/login` previously crashed unconditionally with an unstyled router error screen because `VITE_FIREBASE_APPCHECK_KEY` was missing in the build.**
- **Local verification update (2026-12-23):** After adding an authorized non-production `VITE_FIREBASE_APPCHECK_KEY` to Git-ignored `pg-react/.env.local`, rebuilding (`index-CeoPxNAj.js`, `login-CGkzLykX.js`, `firebase-rmm4KXlB.js`, `205` files), and syncing cleanly into `pg-go/internal/web/dist/`, `/login` **now renders cleanly on `http://127.0.0.1:8080/login`** across `1440×900`, `768×1024`, and `390×844` (`hasErrorBoundary: false`, `0` console errors, `0` exceptions, `0` contrast failures, `0px` overflow, `0` unnamed controls; screenshots: `login-fixed-desktop.png`, `login-fixed-tablet.png`, `login-fixed-mobile.png`).
- **Still OPEN in release pipeline:** Across both `pg-react` and `pg-go`, the only references outside this report are `pg-react/.env.example:13` (empty placeholder) and `pg-react/README.md:30` — **0 references** exist in any CI/CD workflow, Dockerfile, Cloud Build, or deploy script. Do **not** disable App Check or use a dummy key — supply the authorized key in CI and add a branded route-level `errorComponent` so users never see raw env-var errors.

#### L07 · [Major / P1] · [LIVE] · `/login` (PWA `sw.js` update path)
**After replacing a broken build with a fixed build, the existing PWA service worker (`sw.js`) continues serving the cached broken chunk (`firebase-B3Da0BSi.js`) and crashes `/login` until a fresh profile loads or the user clicks `"Update Now"`.**
- **EVIDENCE** (`scratch/verify_login_live.mjs`, previous Chrome profile before fresh profile):
  ```text
  hasErrorBoundary: true
  textSnippet: "Something went wrong! Show Error A new version of PG Cashflow is available. Later Update Now"
  consoleErrors: ["Error: Missing VITE_FIREBASE_APPCHECK_KEY in production/staging build\n    at http://127.0.0.1:8080/assets/firebase-B3Da0BSi.js:3:7360"]
  ```
- **FIX:** Add a clean branded error boundary with a one-click `"Reload latest version"` action that calls `registration.update()` / skips waiting on fatal boot errors, so returning users cannot get stuck on a broken cached SW bundle.

#### L02 · [Accessibility / P1] · [LIVE] · `/landing`, `/terms`, `/privacy`, `/refund-policy`, `/contact` (all 3 viewports) — **WCAG 1.4.3 (AA)**
**Prerendered dark-mode primary CTAs render white text on mint teal — **2.35:1** contrast (requires `4.5:1`).**
Visually confirmed in `landing-desktop.png` and `landing-mobile.png`: `"Owner Sign In"` and `"Get your PG onboard"` are low-contrast white-on-mint buttons. By contrast, the live React SPA on `/` (`invite-mobile.png`) properly switches dark-mode button text to dark ink (`7.06:1`, PASS).
- **EVIDENCE:**
  ```text
  [landing]       "Owner Sign In"       ratio=2.35:1 (req 4.5:1) fg=rgb(255,255,255) bg=rgb(79,187,160) 12px w=500
  [landing]       "Get your PG onboard" ratio=2.35:1 (req 4.5:1) fg=rgb(255,255,255) bg=rgb(79,187,160) 14px w=400
  [terms/privacy/refund-policy/contact] "Owner Sign In" ratio=2.35:1 (req 4.5:1)
  ```
- **FIX:** Ensure prerendered HTML uses the exact same `.dark { --accent-contrast: var(--raw-paper-dark); }` token pairing as the React SPA (and verify dark-mode button contrast in `smoke-prerender.mjs`).

#### 01 · [Critical / P0] · [SOURCE] · `pg-go/internal/web/dist/`
**Embedded SPA directory was stale with 698 stacked assets across 5 old builds (Nov 5–22, 2026).**
Synced locally to `pg-react` HEAD `5d17310` (`160` assets, `index-De7cyufz.js`) for this audit; **still OPEN in the committed release baseline** until incorporated into the release artifact.
- **FIX:** Wipe `internal/web/dist/` before syncing fresh `pg-react/dist/` in the release build script.

---

### Major (P1)

#### L03 · [Major / P1] · [LIVE] · `/landing` (`390×844` mobile) — **WCAG 1.4.10**
**`/landing` overflows horizontally by `54px` (`en-IN`) / `64px` (`kn-IN`/`ta-IN`/`te-IN`) on mobile.**
The prerendered footer link container omits `flex-wrap`, pushing `"Contact"` past the `390px` viewport edge (`right: 444px`).
- **Root cause confirmed in `pg-react/scripts/prerender-landing.mjs:220`:** `<div class="flex items-center gap-6 t-caption font-medium text-ink-muted">` omits `flex-wrap` (whereas the policy-page footer at line `340` correctly uses `flex-wrap`). Line `48` also hardcodes `Aadhaar KYC` (out of sync with `src/routes/landing.tsx`).
- **EVIDENCE:**
  ```json
  { "scrollW": 444, "clientW": 390, "offender": "div.flex.items-center.gap-6", "w": 498, "right": 444, "lastLink": "Contact" }
  ```
- **FIX:** Add `flex-wrap justify-center` to the prerendered footer link container so links wrap cleanly at `390px` and `320px`.

#### L04 · [Major / P1] · [LIVE + SOURCE] · `/landing` (`landing.html` vs `src/routes/landing.tsx`)
**Prerendered `landing.html` drifts from `src/routes/landing.tsx` and stays English across `kn-IN`, `ta-IN`, and `te-IN`.**
The served prerendered page shows `"Aadhaar KYC"` (source says `"ID Verification"`), lacks `<ThemeToggle />`, omits footer `flex-wrap`, renders `2.35:1` dark-mode button text, and remains 100% English when `localStorage` locale is set to `kn-IN`/`ta-IN`/`te-IN` (`15,160`-byte identical screenshots).
- **FIX:** Investigate `scripts/prerender-landing.mjs` + client hydration on `/landing`; ensure prerender uses current `landing.tsx`, hydrates cleanly into React, adds `<LanguageToggle />`, and localizes all copy across all 4 locales.

#### 02 · [Major / P1] · [LIVE + SOURCE] · `/` (`invite.tsx`) & `/login` (`login.tsx`)
**Duplicate `ThemeToggle` overlaps `AuthLayout`'s control bar at exact coordinates `(1384, 16, 40×40)`.**
Live `Tab` focus hits `"Change theme"` **twice** on both `/` and `/login` (`login-live-verify.json`: Stop 1 = `(1384,16,40×40)`, Stop 2 = `"Change language"`, Stop 3 = `(1384,16,40×40)`). On `/`, the first stop reports `obscured={"tag":"svg"}`.
- **FIX:** Remove the duplicate `<div className="absolute top-4 right-4 z-20"><ThemeToggle /></div>` wrapper from `login.tsx:175-178` and `invite.tsx:44-47`.

#### 03 · [Major / P1] · [SOURCE] · `/login` (`login.tsx:45, 196-206`)
**Production build displays a hardcoded `localhost` warning directing users to Vite port `5173`.**
- **FIX:** Gate `onLocalhost` banner with `import.meta.env.DEV` and derive port from `window.location.port`.

#### 05 · [Major / P1] · [SOURCE] · `/` (`invite.tsx`), `/activation` (`activation.tsx`), `/join` (`join.tsx:240,243`)
**Core onboarding pages are hardcoded in English.**
- **FIX:** Extract all copy into `src/i18n/messages/*.ts` across all 4 locales.

#### 06 · [Major / P1] · [SOURCE] · `/` (`invite.tsx:27-28`)
**Submitting an empty invite code fails silently with no validation message.**
- **FIX:** Show an inline error linked via `aria-describedby` / `aria-invalid` and focus the input.

#### 07 · [Major / P1] · [SOURCE] · `/platform/finance` (`router.tsx:250-261`, `platform/finance.tsx`)
**Platform Operations portal renders without any navigation shell, logout button, theme toggle, language selector, `<main>`, skip link, or error boundary.**
- **FIX:** Wrap `/platform/*` in a lightweight `PlatformShell`.

#### 08 · [Major / P1] · [SOURCE] · `/landing` (`landing.tsx:101`) & `/contact` (`contact.tsx:65`)
**`/landing` brand logo links to `/` (Invite Code form) instead of `/landing`; `/contact` lists placeholder name `"Grievance Cell Officer"`.**
- **FIX:** Point brand link to `/landing` (or serve landing at `/`); verify/replace `"Grievance Cell Officer"` with the designated named officer.

---

### Accessibility (P1–P3)

#### L05 · [Note / P3] · [LIVE] · `/landing`, `/`, `/terms`, `/privacy`, `/refund-policy`, `/contact` — **WCAG 2.5.8 (AA PASS via spacing exception) · 2.5.5 (AAA)**
**All 39 sub-24px mobile (`390×844`) interactive targets pass WCAG 2.5.8 AA via the 24px-diameter spacing exception (`0` intersections across all 6 routes), but remain below the `44px` AAA / touch-comfort target.**
- **EVIDENCE** (`scratch/results/sc258-spacing.json`, live on `http://127.0.0.1:8080` at `390×844`):
  - `/landing`: `10/10` pass spacing exception (`failCount: 0`; tightest `minCenterToOtherEdge: 41.5px` on `"Terms"`, vs `12px` radius).
  - `/`: `1/1` passes spacing exception (`"Already have an account? Sign in"` `204×20`, `minCenterToOtherEdge: 59px`).
  - `/terms`, `/privacy`, `/refund-policy`, `/contact`: `7/7` each (`28/28`) pass spacing exception (`failCount: 0`; tightest `minCenterToOtherEdge: 28px` on `"Terms of Service"` / `"Contact Us"`).
- **FIX:** Optionally add `min-h-[24px] inline-flex items-center` (or `min-h-[44px]` for primary mobile touch links) to improve thumb comfort.

#### L06 · [Accessibility / P3] · [LIVE] · `/landing`, `/` — **WCAG 2.4.13 (AAA)**
**Real `Tab` `:focus-visible` outline measures `1.6px` (passes AA `2.4.7` & `1.4.11`, below AAA `2.4.13` `2px` perimeter).**
- **EVIDENCE:** `outline=1.6px solid rgb(79, 187, 160)` on `/` and `1.6px solid rgb(80–84, 186–189, 160–162)` on `/landing`.
- **FIX:** Bump global `:focus-visible` outline width from `1.6px` (approx `outline` default/token) to `2px solid var(--focus-ring)`.

#### 09 · [Accessibility / P1] · [SOURCE] · All authenticated shells (`TopBar.tsx:124-146`) — **WCAG 4.1.2**
**Mobile Push Notification button loses its accessible name when text hides below `sm`.**
- **FIX:** Add explicit `aria-label` on both idle and error push `<button>` elements.

#### 10 · [Accessibility / P1] · [SOURCE] · `/platform/finance` — **WCAG 1.3.1, 3.3.2, 4.1.2**
**Maker-checker form `<label>`s lack `htmlFor` / `id` associations.**

#### 11 · [Accessibility / P2] · [SOURCE] · `/platform/finance:1361-1378` — **WCAG 4.1.2**
**Tab bar lacks `tablist`/`tab`/`aria-selected` semantics and `overflow-x-auto`.**

#### 12 · [Accessibility / P2] · [SOURCE] · `LanguageSelector.tsx:28-103` — **WCAG 4.1.2**
**`LanguageToggle` lacks `aria-expanded`/`aria-haspopup`/Escape close; `LanguageSegmentedControl` lacks `radiogroup`/`radio`/`aria-checked`.**

#### 13 · [Accessibility / P2] · [SOURCE] · `/landing` (`landing.tsx:307,333`), `/platform/finance` — **WCAG 1.3.1**
**Skipped heading levels (`h2 → h4`, `h1 → h3/h4`).**

#### 14 · [Accessibility / P2] · [LIVE + SOURCE] · `/`, `/login`, `/audit-missing-route`, `/activation`, `/join`, `/platform/finance` — **WCAG 1.3.1 & 2.4.1**
**Missing `<main>` landmark (live-confirmed `main=0` on `/`, `/login`, and `/audit-missing-route`) and missing skip link (`skip=false` on all 8 public routes).**

#### 15 · [Accessibility / P2] · [SOURCE] · `invite.tsx:67`, `join.tsx:249`, `platform/finance.tsx:55-61`, `manager/*.tsx` — **WCAG 4.1.3**
**Error banners lack `role="alert"`.**

#### 16 · [Accessibility / P3] · [SOURCE] · `login.tsx:365` — **WCAG 3.3.2**
**OTP `<label>` has no `htmlFor` / `aria-labelledby` link to `OtpInput`.**

#### 17 · [Accessibility / P1] · [SOURCE token calc — pending live auth] · `/login`, `/join`, `/platform/finance` — **WCAG 1.4.11**
**Form control borders use `border-hairline` (**`1.29:1`**) instead of `border-border-control` (**`3.71:1`** light / **`3.44:1`** dark).**

#### 18 · [Accessibility / P2] · [SOURCE token calc — pending live auth] · Tenant portal (`index.css`) — **WCAG 1.4.11**
**Tenant light-mode `--accent` (`#E8A324`) is **`2.17:1`** on `#FFFFFF` (vs `--accent-text` `#8F5D06` = `5.62:1`).**

---

### Notes (P3)

- **20 · [Note / P3] · Repo-wide i18n debt:** `548` hardcoded literals across `61/98` files (`check-i18n.mjs`, ceiling `552`).
- **21 · [Note / P3] · Hardcoded English shell strings:** `AppShell.tsx:161`, `ManagerShell.tsx:125,133,145`, `PublicPolicyLayout.tsx`.
- **22 · [Note / P3] · Raw enums & locale-blind `.toLocaleDateString()` / `.toLocaleString()` calls** across `owner/finance/refunds.tsx`, `unapplied-receipts.tsx`, `facility.tsx`, `platform/finance.tsx`, and `tenant/community.tsx`.
- **23 · [Note / P3] · Disabled submit buttons hide 3-character minimum rule on `/platform/finance`.**

---

## 4. What Works (Measured Live & Static)

- **Zero broken internal links:** `probe-routes.js` swept `6/6` internal links from `/landing` — **0 broken, all HTTP `200`**.
- **Zero unnamed controls & zero console/network asset errors** across all 8 public routes × 3 viewports (excluding expected preview `/api/*` 503).
- **Strong text contrast in live React SPA & design tokens:** `/` dark-mode contrast is **`7.06:1–16.17:1`**; source tokens `--ink`/`--bg` measure **`16.63:1`** (light) / **`16.17:1`** (dark); Owner teal **`7.89:1`** / **`7.31:1`**; Tenant button contrast **`8.03:1`** / **`10.44:1`**; `--border-control` **`3.71:1`** / **`3.44:1`**.
- **100% i18n key & placeholder parity across 4 locales:** `en-IN`, `kn-IN`, `ta-IN`, `te-IN` all match **1,396 keys**.
- **Clean static gates:** `check-palette.mjs`, `check-typography.mjs`, `check-policy-parity.mjs` (`7 shared sections, v2026.11.3`), and `node --check` on all 6 probes pass.
- **Visual aesthetic (screenshot pass — `landing-desktop.png`, `invite-mobile.png`):** Clean dark-mode typography, balanced card spacing, clear tabular-numeral currency display (`₹4,20,000`), and crisp hero hierarchy.

---

## 5. Prioritized Remediation PR Plan (Draft — Awaiting Approval; NO UI code modified)

| PR | Priority | Findings | Files Affected | Proposed Fix | Acceptance Test |
| --- | --- | --- | --- | --- | --- |
| **PR-1: Unblock Login & Release Hygiene** | P0 | L01, 01, 03 | `pg-react` build env, `router.tsx`, `login.tsx`, release sync script | Supply `VITE_FIREBASE_APPCHECK_KEY` in build CI (fail fast if missing); add branded route `errorComponent`; gate `onLocalhost` behind `import.meta.env.DEV`; clean-wipe `internal/web/dist/` on sync | `/login` renders form at `1440`/`768`/`390` with zero error boundary; `localhost:8080/login` shows no `:5173` tip; `internal/web/dist/assets` has single clean build |
| **PR-2: Fix Prerendered Landing & Policy Pages** | P0–P1 | L02, L03, L04, L05, 08 | `scripts/prerender-landing.mjs`, `src/routes/landing.tsx`, `PublicPolicyLayout.tsx`, `contact.tsx` | Fix dark-mode button contrast (`2.35:1` → `>= 7:1` dark ink on `#4FBBA0`); add footer `flex-wrap`; sync prerender template with `landing.tsx` + `ThemeToggle` + `LanguageToggle`; enforce `min-h-[24px]` targets; fix brand link & Grievance Officer name | `probe-core.js` shows `contrastFail=0`, `overflow=0px` at `390×844`, `tap<24=0` on all 5 prerendered pages; Indic locales translate `/landing` |
| **PR-3: Auth & Onboarding A11y + Duplicate Control Fix** | P1–P2 | 02, 06, 14, 15, 16, 17, 19 | `invite.tsx`, `login.tsx`, `join.tsx`, `AuthLayout.tsx`, `not-found.tsx`, `activation.tsx` | Remove duplicate `ThemeToggle`; wrap standalone views in `<main>`; add empty-submit validation + `role="alert"` + `aria-invalid`; replace `border-hairline` with `border-border-control` on inputs; link OTP label | `Tab` on `/` hits `Change theme` once; `main=1`; `border` contrast `>= 3:1` |
| **PR-4: Authenticated Shells, `LanguageSelector` & Focus Ring** | P1–P3 | 09, 12, 18, L06, 21 | `TopBar.tsx`, `LanguageSelector.tsx`, `AppShell.tsx`, `index.css` | Add `aria-label` on mobile push button; add `aria-expanded` / `radiogroup` / `aria-checked`; bump `:focus-visible` outline to `2px`; use `--accent-text` for light-mode Tenant icons/borders | Live `probe-core.js` + `probe-focus.js` pass SC 4.1.2, 1.4.11, and 2.4.13 (`2px`) |
| **PR-5: Platform Ops Shell & Form A11y** | P1–P3 | 07, 10, 11, 13, 22, 23 | `router.tsx`, `platform/finance.tsx` | Add `PlatformShell` (logout, theme, lang, `<main>`, skip link, `ErrorBoundary`); bind `htmlFor`/`id`; add ARIA `tablist`/`tab` with `overflow-x-auto`; sequential headings; inline validation rules; locale-aware dates | Platform Ops passes full keyboard, mobile `390×844`, and `probe-core.js` pass |
| **PR-6: i18n Hardcoded String Cleanup** | P1–P3 | 04, 05, 20 | `landing.tsx`, `invite.tsx`, `activation.tsx`, `join.tsx`, `src/i18n/messages/*.ts` | Move public/onboarding strings to all 4 locales and run `lint:i18n:ratchet` | Zero English fallbacks on `/landing`, `/`, `/activation`, `/join` in `kn-IN`, `ta-IN`, `te-IN` |

---

## 6. Pending Authenticated Audit (To Complete Final Pass)

`pg-go` is live on `http://127.0.0.1:8080` (`index-CeoPxNAj.js`, Neon `pg_test`, `APP_ENV=development`, `AUTO_MIGRATE=0`, `/healthz` `200 {"status":"ok"}`), `/login` renders cleanly with `L01` resolved locally, and a visible isolated Chrome window is open at `http://127.0.0.1:8080/login` (CDP `127.0.0.1:9222`, task `task-385`).

**Remaining action:** User signs in directly in the visible Chrome window for each role (recommended order: Platform Operations → Owner → Manager / Warden → Tenant; never share passwords/OTPs).
   - **Platform Operations** (`/platform/finance`)
   - **Owner** (`/owner/dashboard`, `/owner/dues`, `/owner/payments`, `/owner/payouts`, `/owner/reconciliation`, `/owner/finance/*`, `/owner/more`)
   - **Manager / Warden** (`/manager/kitchen`, `/manager/inspections`, `/manager/meters`, `/manager/hazards`, `/manager/violations`, `/manager/profile`)
   - **Tenant** (`/tenant`, `/tenant/dues`, `/tenant/payments`, `/tenant/rewards`, `/tenant/community`, `/tenant/profile`)
3. Run the same 6 probes at `1440×900`, `768×1024`, `390×844`, real `Tab` focus checks, `kn-IN`/`ta-IN`/`te-IN` visual spot-checks, and read-only screenshot capture.
4. Keep all testing strictly read-only — **no real payments, refunds, payouts, or destructive actions**.
