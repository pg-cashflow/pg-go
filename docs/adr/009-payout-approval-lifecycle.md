# ADR 009: Payout Approval Lifecycle & Batch Release

## Status
Accepted
**Date:** 2026-09-24
**Decider:** Divakar (Solo Developer)

## Context
Operating a PG involves regular operational disbursements: staff salaries, utility payments (electricity, water, internet), vendor maintenance, and deposit refunds. These payouts must have clear separation of preparation, approval, and release.

## Decisions

### 1. Multi-Stage Payout Lifecycle
- `payout_records` transitions through explicit states:
  `draft` $\rightarrow$ `pending_approval` $\rightarrow$ `approved` $\rightarrow$ `processing` $\rightarrow$ `completed` / `failed`.
- Drafts may be generated automatically by scheduled cron jobs (e.g. monthly payroll or deposit refund settlement sheets).
- Approval requires authenticated owner verification.

### 2. Line-Item Traceability (`payout_record_items`)
- Payout batches link to individual payments or payable dues via `payout_record_items`.
- Enforces `UNIQUE(payment_id)` and `UNIQUE(due_id)` where applicable to prevent double-settlement or dual reimbursement.

### 3. Execution Rails
- **Phase 1**: Owner downloads generated payout CSV / payment sheet, executes manual NEFT/IMPS transfers via bank portal, and enters the bank UTR to mark the batch `completed`.
- **Phase 2**: Automated direct bank transfer / gateway payouts adapter plugged in behind the same state lifecycle.

## Consequences
- Error prevention against duplicate payments to vendors and departing tenants.
- Clean operational audit trail for tax, expense tracking, and financial statements.

## Amendment (2026-12-20): Platform Operations Two-Person Control

- **Superseded clause:** "Approval requires authenticated owner verification."
- **Updated authority model (applies from Year 1, including solo-owner properties — no owner-only release bypass):**
  1. **Property Owner:** creates and attests the payout batch, its purpose, payees, and amount (with step-up authentication).
  2. **Platform Operations Maker:** reviews payees, supporting evidence, balance, and batch integrity and submits an approval proposal.
  3. **Independent Platform Operations Checker:** distinct operator who approves or rejects release. The maker cannot approve their own proposal.
  4. **Release gate:** dispatch may begin only after independent checker approval. Any modification to batch contents invalidates the approval snapshot.
- **Note (updated 2026-12-22):** All seven Platform Operations batch approval routes are implemented in `internal/api/router_api.go` (lines 102–108), and atomic HMAC-signed approval snapshots binding payee bank/UPI identity and provider-verification status are implemented in `internal/postgres/payout_platform_batch_approval.go` (`C5-PAY-01`, `migrations/178_platform_ops_payout_approval_snapshots.sql`). Live PostgreSQL 17 integration verification and deployed end-to-end approval-to-dispatch testing remain required before removing fail-closed guards.
