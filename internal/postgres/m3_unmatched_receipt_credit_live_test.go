package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestM3_LivePG_ResolveUnmatchedReceiptAsCredit(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres (%v)", err))
	}
	defer pool.Close()

	var dbName, dbUser, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), current_user, version()`).Scan(&dbName, &dbUser, &pgVersion); err != nil {
		t.Fatalf("query target metadata: %v", err)
	}
	t.Logf("Target verified: db=%s user=%s version=%s", dbName, dbUser, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}

	propID := uuid.New()
	inviteCode := fmt.Sprintf("M3%s", uuid.New().String()[:8])
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'M3 Verify PG', '3 Test Rd', '+919999900003', 'm3@upi', 'M3 Owner', 'm3@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM ledger_outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM payments WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM dues WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(ctx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	ownerID := uuid.New()
	ownerPhone := fmt.Sprintf("+91%010d", time.Now().UnixNano()%10000000000)
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`,
		ownerID, ownerPhone, propID,
	); err != nil {
		t.Fatalf("insert owner: %v", err)
	}

	tenantID := uuid.New()
	tPhone := fmt.Sprintf("+91%010d", (time.Now().UnixNano()+97)%10000000000)
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status, credit_balance_paise)
		VALUES ($1, $2, 'M3 Tenant', $3, 1000000, 1, 'active', 0)`,
		tenantID, propID, tPhone,
	); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	dueID := uuid.New()
	pStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pEnd := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 0, 1000000, $5, $6, $5, 'paid')`,
		dueID, dueID.String()[:8], tenantID, propID, pStart, pEnd,
	); err != nil {
		t.Fatalf("insert due: %v", err)
	}

	payRepo := NewPaymentRepo(pool)

	// 1. PaymentID == nil with non-null due_id (due_already_settled scenario):
	//    Must insert due_id = NULL, is_unapplied = true, ZERO payment_allocations row,
	//    EXACTLY 1 ledger_outbox_events row (payment_mirror), and credit_balance_paise = 150000.
	receiptID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO unmatched_gateway_receipts (
			id, property_id, due_id, tenant_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
			amount_paise, currency, failure_reason, raw_payload, status
		) VALUES ($1, $2, $3, $4, 'cashfree', $5, $6, $6, 150000, 'INR', 'due_already_settled', '{}'::jsonb, 'held')`,
		receiptID, propID, dueID, tenantID,
		"ord_m3_"+receiptID.String()[:8], "cf_m3_"+receiptID.String()[:8],
	); err != nil {
		t.Fatalf("insert receipt: %v", err)
	}

	idemKey := "idem-m3-live-" + receiptID.String()[:8]
	pay, err := payRepo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, ownerID, idemKey, "M3 live credit")
	if err != nil {
		t.Fatalf("ResolveUnmatchedReceiptAsCredit: %v", err)
	}
	if pay.DueID != uuid.Nil || !pay.IsUnapplied || pay.MatchedBy != domain.MatchedByCashfree {
		t.Fatalf("unexpected payment: due_id=%s is_unapplied=%v matched_by=%s", pay.DueID, pay.IsUnapplied, pay.MatchedBy)
	}

	var allocCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_allocations WHERE payment_id = $1`, pay.ID).Scan(&allocCount); err != nil {
		t.Fatalf("count payment_allocations: %v", err)
	}
	if allocCount != 0 {
		t.Fatalf("double-credit! expected 0 payment_allocations rows for PaymentID==nil advance credit, got %d", allocCount)
	}

	var creditBal int64
	if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM tenants WHERE id = $1`, tenantID).Scan(&creditBal); err != nil {
		t.Fatalf("read tenant credit: %v", err)
	}
	if creditBal != 150000 {
		t.Fatalf("got credit_balance_paise=%d, want 150000", creditBal)
	}

	var outboxCount int
	var outboxPayload []byte
	outboxKey := fmt.Sprintf("payment_mirror:%s", pay.ID)
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM ledger_outbox_events WHERE idempotency_key = $1`, outboxKey).Scan(&outboxCount); err != nil {
		t.Fatalf("count ledger_outbox_events: %v", err)
	}
	if outboxCount != 1 {
		t.Fatalf("expected 1 payment_mirror outbox event, got %d", outboxCount)
	}
	if err := pool.QueryRow(ctx, `
		SELECT payload FROM ledger_outbox_events WHERE idempotency_key = $1`, outboxKey).Scan(&outboxPayload); err != nil {
		t.Fatalf("fetch ledger_outbox_events payload: %v", err)
	}
	var mp domain.PaymentMirrorPayload
	if err := json.Unmarshal(outboxPayload, &mp); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if mp.UnappliedPaise != 150000 || !mp.IsUnapplied || mp.MatchedBy != domain.MatchedByCashfree {
		t.Fatalf("unexpected ledger payload: %+v", mp)
	}

	// 2. Idempotent replay: must return same payment without incrementing credit or outbox again.
	replay, err := payRepo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, ownerID, idemKey, "M3 live credit")
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if replay.ID != pay.ID {
		t.Fatalf("replay payment ID mismatch: got %s, want %s", replay.ID, pay.ID)
	}
	if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM tenants WHERE id = $1`, tenantID).Scan(&creditBal); err != nil {
		t.Fatalf("re-read tenant credit: %v", err)
	}
	if creditBal != 150000 {
		t.Fatalf("idempotent replay changed credit balance! got %d, want 150000", creditBal)
	}

	// 3. Non-INR currency receipt rejected with zero credit change.
	usdReceiptID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO unmatched_gateway_receipts (
			id, property_id, tenant_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
			amount_paise, currency, failure_reason, raw_payload, status
		) VALUES ($1, $2, $3, 'cashfree', $4, $5, $5, 50000, 'USD', 'amount_mismatch', '{}'::jsonb, 'held')`,
		usdReceiptID, propID, tenantID,
		"ord_usd_"+usdReceiptID.String()[:8], "cf_usd_"+usdReceiptID.String()[:8],
	); err != nil {
		t.Fatalf("insert USD receipt: %v", err)
	}
	if _, err := payRepo.ResolveUnmatchedReceiptAsCredit(ctx, usdReceiptID, ownerID, "idem-usd-"+usdReceiptID.String()[:8], ""); err == nil {
		t.Fatal("expected non-INR receipt to be rejected")
	}
	if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM tenants WHERE id = $1`, tenantID).Scan(&creditBal); err != nil {
		t.Fatalf("re-read tenant credit after USD reject: %v", err)
	}
	if creditBal != 150000 {
		t.Fatalf("USD rejection mutated credit balance! got %d, want 150000", creditBal)
	}
	t.Log("M-3 live PG18.7 verified: due_id NULL, 0 alloc rows, 1 payment_mirror outbox, 1 credit increment, idempotent replay, USD rejected")
}
