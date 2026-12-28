package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestP2_LivePG_UnmatchedReceiptFailureReasonCheck(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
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
	if err := Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	// Verify repeatability (idempotent second Migrate call).
	if err := Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("repeat Migrate: %v", err)
	}

	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	suffix := uuid.New().String()[:8]
	orderID := "ord_p2_" + suffix

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'P2 PG', '1 P2 Rd', '+919999900066', 'p2@upi', 'P2 Owner', $2, $3)`,
		propID, fmt.Sprintf("p2-%s@test.com", suffix), fmt.Sprintf("P2%s", suffix[:6]),
	); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'P2 Tenant', $3, 100000, 1, 'active')`,
		tenantID, propID, fmt.Sprintf("+91986%07d", time.Now().UnixNano()%10000000),
	); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')`,
		dueID, fmt.Sprintf("P2%s", suffix[:5]), tenantID, propID,
	); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')`,
		intentID, propID, dueID, orderID,
	); err != nil {
		t.Fatalf("seed payment_intent: %v", err)
	}

	ctxProp := requestscope.WithPropertyID(ctx, propID)
	repo := NewPaymentRepo(NewScopedDB(pool)) // pgapp_app

	allAllowed := []struct {
		reason   string
		currency string
	}{
		// 6 existing values
		{"amount_mismatch", "INR"},
		{"unknown_order", "INR"},
		{"due_already_settled", "INR"},
		{"session_superseded", "INR"},
		{"duplicate_payment", "INR"},
		{"payment_not_found", "INR"},
		// 5 newly authorized values
		{"currency_mismatch", "USD"},
		{"currency_missing", "UNKNOWN"},
		{"missing_required_identity_fields", "INR"},
		{"refund_payment_mismatch", "INR"},
		{"refund_amount_mismatch", "INR"},
	}

	for i, tc := range allAllowed {
		t.Run("accept_"+tc.reason, func(t *testing.T) {
			cfID := fmt.Sprintf("cf_p2_%d_%s", i, suffix)
			if err := repo.RecordUnmatchedReceiptWithCurrency(ctxProp, orderID, cfID, &intentID, 100000, tc.currency, tc.reason, []byte(`{"test":"p2"}`)); err != nil {
				t.Fatalf("expected failure_reason=%q to be accepted, got err=%v", tc.reason, err)
			}
			var storedReason string
			if err := pool.QueryRow(ctx, `SELECT failure_reason FROM unmatched_gateway_receipts WHERE provider = 'cashfree' AND provider_payment_id = $1`, cfID).Scan(&storedReason); err != nil {
				t.Fatalf("verify stored failure_reason=%q: %v", tc.reason, err)
			}
			if storedReason != tc.reason {
				t.Fatalf("got stored failure_reason=%q, want %q", storedReason, tc.reason)
			}
		})
	}

	t.Run("reject_unknown_failure_reason_23514", func(t *testing.T) {
		cfID := "cf_p2_unknown_" + suffix
		err := repo.RecordUnmatchedReceiptWithCurrency(ctxProp, orderID, cfID, &intentID, 100000, "INR", "totally_unknown_reason", []byte(`{}`))
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("expected SQLSTATE 23514 for unknown failure_reason, got err=%v", err)
		}
	})
}
