package postgres

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// M-3 follow-up #1: migration 182 must make ledger_unposted_payments() accept the
// 'unapplied_payment' journal for an is_unapplied=false payment ONLY when it is linked to
// a resolved applied_as_credit receipt with matching property/tenant/amount.
func TestM3Followup_LivePG_LedgerUnpostedCreditedReceipts(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect (%v)", err))
	}
	defer pool.Close()

	var dbName, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), version()`).Scan(&dbName, &pgVersion); err != nil {
		t.Fatalf("metadata: %v", err)
	}
	t.Logf("Target verified: db=%s version=%s", dbName, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q", dbName)
	}

	migDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migDir); err != nil {
		t.Fatalf("Migrate first run: %v", err)
	}
	if err := Migrate(ctx, pool, migDir); err != nil {
		t.Fatalf("Migrate repeat run: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version IN ('044_ledger_period_lock_and_reporting.sql','182_ledger_unposted_credited_receipts.sql')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("expected 044 and 182 recorded once each, got %d err=%v", n, err)
	}

	propID := uuid.New()
	otherProp := uuid.New()
	for _, pid := range []uuid.UUID{propID, otherProp} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, 'M3F Verify', '4 Test Rd', '+919999900004', 'm3f@upi', 'Owner', 'm3f@test.com', $2)`,
			pid, "F"+pid.String()[:8]); err != nil {
			t.Fatalf("insert property: %v", err)
		}
	}
	defer func() {
		// Delete receipts across both properties first (otherProp's xprop receipt references propID's payment).
		for _, pid := range []uuid.UUID{otherProp, propID} {
			_, _ = pool.Exec(ctx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, pid)
		}
		// Delete journal rows under maintenance GUC so trg_journal_append_only allows test teardown.
		if cleanTx, cErr := pool.Begin(ctx); cErr == nil {
			_, _ = cleanTx.Exec(ctx, `SET LOCAL app.ledger_maintenance = 'on'`)
			for _, pid := range []uuid.UUID{otherProp, propID} {
				_, _ = cleanTx.Exec(ctx, `DELETE FROM financial_journal_entries WHERE property_id = $1`, pid)
			}
			_ = cleanTx.Commit(ctx)
		}
		for _, pid := range []uuid.UUID{otherProp, propID} {
			_, _ = pool.Exec(ctx, `DELETE FROM payments WHERE property_id = $1`, pid)
			_, _ = pool.Exec(ctx, `DELETE FROM tenants WHERE property_id = $1`, pid)
			_, _ = pool.Exec(ctx, `DELETE FROM properties WHERE id = $1`, pid)
		}
	}()

	tenantID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'M3F Tenant', $3, 1000000, 1, 'active')`,
		tenantID, propID, fmt.Sprintf("+91%010d", time.Now().UnixNano()%10000000000)); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	old := time.Now().UTC().Add(-2 * time.Hour)
	// seedPayment inserts an aged is_unapplied=false payment plus an 'unapplied_payment' journal row.
	seedPayment := func(amount int64) uuid.UUID {
		id := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, tenant_id, amount, provider, provider_payment_id, cf_payment_id, matched_by, matched_at, is_unapplied, created_at)
			VALUES ($1, $2, $3, $4, 'cashfree', $5, $5, 'cashfree', $6, false, $6)`,
			id, propID, tenantID, amount, "cf_"+id.String()[:8], old); err != nil {
			t.Fatalf("insert payment: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO financial_journal_entries (property_id, source_type, source_id, account_code, debit_paise, credit_paise, line_kind, occurred_at)
			VALUES ($1, 'unapplied_payment', $2, 'gateway_clearing', $3, 0, 'gateway_clearing_dr', $4),
			       ($1, 'unapplied_payment', $2, 'unapplied_receipts', 0, $3, 'unapplied_receipt_cr', $4)`,
			propID, id, amount, old); err != nil {
			t.Fatalf("insert journal: %v", err)
		}
		return id
	}
	seedReceipt := func(payID uuid.UUID, prop uuid.UUID, ten uuid.UUID, amount int64, status string, action *string) {
		rid := uuid.New()
		resolvedAt := "NULL"
		if status == "resolved" {
			resolvedAt = "NOW()"
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			INSERT INTO unmatched_gateway_receipts (
				id, property_id, tenant_id, payment_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
				amount_paise, currency, failure_reason, raw_payload, status, resolved_at, resolution_action)
			VALUES ($1, $2, $3, $4, 'cashfree', $5, $6, $6, $7, 'INR', 'due_already_settled', '{}'::jsonb, $8, %s, $9)`, resolvedAt),
			rid, prop, ten, payID, "ord_"+rid.String()[:8], "cfr_"+rid.String()[:8], amount, status, action); err != nil {
			t.Fatalf("insert receipt: %v", err)
		}
	}
	unposted := func(id uuid.UUID) bool {
		var c int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_unposted_payments($1) WHERE payment_id = $2`, propID, id).Scan(&c); err != nil {
			t.Fatalf("ledger_unposted_payments: %v", err)
		}
		return c > 0
	}
	credit := "applied_as_credit"
	refunded := "written_off" // any resolved action other than applied_as_credit ('refunded' needs a refund FK)

	// 1. resolved + applied_as_credit + matching identity -> accepted (NOT flagged).
	okPay := seedPayment(150000)
	seedReceipt(okPay, propID, tenantID, 150000, "resolved", &credit)
	if unposted(okPay) {
		t.Fatal("credited receipt payment must NOT be flagged unposted")
	}
	// 2. no receipt at all -> flagged (is_unapplied=false expects 'payment' journal).
	plain := seedPayment(150000)
	if !unposted(plain) {
		t.Fatal("payment with 'unapplied_payment' journal but no credited receipt must be flagged")
	}
	// 3. unresolved (held) receipt -> flagged.
	held := seedPayment(150000)
	seedReceipt(held, propID, tenantID, 150000, "held", nil)
	if !unposted(held) {
		t.Fatal("held receipt must not satisfy the accepted-journal exception")
	}
	// 4. resolved but different action -> flagged.
	diff := seedPayment(150000)
	seedReceipt(diff, propID, tenantID, 150000, "resolved", &refunded)
	if !unposted(diff) {
		t.Fatal("resolved receipt with different resolution_action must be flagged")
	}
	// 5. cross-property receipt -> flagged.
	xprop := seedPayment(150000)
	seedReceipt(xprop, otherProp, tenantID, 150000, "resolved", &credit)
	if !unposted(xprop) {
		t.Fatal("cross-property receipt linkage must be flagged")
	}
	// 6. amount mismatch -> flagged.
	amt := seedPayment(150000)
	seedReceipt(amt, propID, tenantID, 149999, "resolved", &credit)
	if !unposted(amt) {
		t.Fatal("amount-mismatched receipt linkage must be flagged")
	}
	// 7. no duplicate rows from the exception join (one receipt per payment -> at most one row).
	var dup int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_unposted_payments($1) WHERE payment_id = $2`, propID, plain).Scan(&dup); err != nil || dup != 1 {
		t.Fatalf("expected exactly 1 row for flagged payment, got %d err=%v", dup, err)
	}
	t.Log("M-3 follow-up #1 verified live: migration 182 accepts only resolved applied_as_credit receipts with matching property/tenant/amount")
}
