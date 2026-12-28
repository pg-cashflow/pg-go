package postgres

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestM1_LivePG17_CorrectedPaymentsExcluded(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres (%v)", err))
	}
	defer pool.Close()

	// 1. Log target metadata (no secrets) for audit evidence.
	var dbName, dbUser, pgVersion string
	if err := pool.QueryRow(ctx, `SELECT current_database(), current_user, version()`).Scan(&dbName, &dbUser, &pgVersion); err != nil {
		t.Fatalf("query target metadata: %v", err)
	}
	t.Logf("Target verified: db=%s user=%s version=%s", dbName, dbUser, pgVersion)
	if dbName != "pg_test" {
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}

	// 2. Apply migrations including 181, then verify idempotent re-run.
	migDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migDir); err != nil {
		t.Fatalf("Migrate (first run): %v", err)
	}
	if err := Migrate(ctx, pool, migDir); err != nil {
		t.Fatalf("Migrate (idempotent re-run): %v", err)
	}

	// Verify both 096 and 181 recorded and function definition updated.
	var mig096, mig181 int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = '096_refund_allocation_due_cap_trigger.sql'`).Scan(&mig096); err != nil {
		t.Fatalf("check schema_migrations 096: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = '181_exclude_corrected_payments_from_due_cap.sql'`).Scan(&mig181); err != nil {
		t.Fatalf("check schema_migrations 181: %v", err)
	}
	if mig096 != 1 || mig181 != 1 {
		t.Fatalf("expected migrations 096=%d and 181=%d to be applied once each", mig096, mig181)
	}

	var funcDef string
	if err := pool.QueryRow(ctx, `SELECT pg_get_functiondef('fn_refund_allocation_due_cap_guard()'::regprocedure)`).Scan(&funcDef); err != nil {
		t.Fatalf("inspect fn_refund_allocation_due_cap_guard: %v", err)
	}
	normDef := normalizeSQL(funcDef)
	if !strings.Contains(normDef, "and not exists") || !strings.Contains(normDef, "original_payment_id = payment_allocations.payment_id") {
		t.Fatalf("fn_refund_allocation_due_cap_guard missing M-1 exclusion:\n%s", funcDef)
	}
	t.Log("Migration 181 & trigger function definition verified on live PG17+")

	// 3. Seed isolated test property + owner + tenant inside cleanup defer.
	propID := uuid.New()
	inviteCode := fmt.Sprintf("M1%s", uuid.New().String()[:8])
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'M1 Verify PG', '1 Test Rd', '+919999900001', 'm1@upi', 'M1 Owner', 'm1@test.com', $2)`,
		propID, inviteCode,
	); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	ownerID := uuid.New()
	ownerPhone := fmt.Sprintf("+91%010d", time.Now().UnixNano()%10000000000)
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $2, 'owner', $3)`,
		ownerID, ownerPhone, propID,
	); err != nil {
		t.Fatalf("insert owner: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, ownerID)
	}()

	makeTenant := func(label string) uuid.UUID {
		tid := uuid.New()
		phone := fmt.Sprintf("+91%010d", (time.Now().UnixNano()+int64(tid[0])*13)%10000000000)
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
			VALUES ($1, $2, $3, $4, 1000000, 1, 'active')`,
			tid, propID, label, phone,
		); err != nil {
			t.Fatalf("insert tenant %s: %v", label, err)
		}
		return tid
	}

	seedCorrectedDue := func(t *testing.T, tid uuid.UUID, origAmt, corrAmt int64, period string, dueAmt int64, dueStatus string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		dueID := uuid.New()
		dueCode := dueID.String()[:8]
		pStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		pEnd := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
			VALUES ($1, $2, $3, $4, 'rent', $5, 1000000, $6, $7, $6, $8)`,
			dueID, dueCode, tid, propID, dueAmt, pStart, pEnd, dueStatus,
		); err != nil {
			t.Fatalf("insert due: %v", err)
		}

		origPayID := uuid.New()
		revPayID := uuid.New()
		corrPayID := uuid.New()
		now := time.Now().UTC()

		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, due_id, tenant_id, amount, matched_by, provider, matched_at)
			VALUES ($1, $2, $3, $4, $5, 'manual', 'manual', $6)`,
			origPayID, propID, dueID, tid, origAmt, now,
		); err != nil {
			t.Fatalf("insert orig payment: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, due_id, tenant_id, amount, matched_by, provider, matched_at)
			VALUES ($1, $2, $3, $4, $5, 'manual', 'correction', $6)`,
			revPayID, propID, dueID, tid, -origAmt, now,
		); err != nil {
			t.Fatalf("insert reversal payment: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, due_id, tenant_id, amount, matched_by, provider, matched_at)
			VALUES ($1, $2, $3, $4, $5, 'manual', 'manual', $6)`,
			corrPayID, propID, dueID, tid, corrAmt, now,
		); err != nil {
			t.Fatalf("insert corrected payment: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO financial_corrections (id, property_id, original_payment_id, reversal_payment_id, corrected_payment_id, reason, corrected_by, occurred_at)
			VALUES ($1, $2, $3, $4, $5, 'M1 test correction', $6, $7)`,
			uuid.New(), propID, origPayID, revPayID, corrPayID, ownerID, now,
		); err != nil {
			t.Fatalf("insert financial_corrections: %v", err)
		}
		return dueID, corrPayID
	}

	payRepo := NewPaymentRepo(pool)

	// 4. Downward correction: 500000 -> 300000 (must return 300000, NOT 800000).
	tidDown := makeTenant("M1Down")
	dueDown, corrDown := seedCorrectedDue(t, tidDown, 500000, 300000, "2026-12", 700000, "partial")

	netDown, err := payRepo.GetDueNetPaidPaise(ctx, dueDown)
	if err != nil || netDown != 300000 {
		t.Fatalf("GetDueNetPaidPaise downward: got %d err=%v, want 300000", netDown, err)
	}
	unresDown, err := payRepo.GetDueUnreservedPaidPaise(ctx, dueDown)
	if err != nil || unresDown != 300000 {
		t.Fatalf("GetDueUnreservedPaidPaise downward: got %d err=%v, want 300000", unresDown, err)
	}

	// 5. Upward correction: 200000 -> 500000 (must return 500000, NOT 700000).
	tidUp := makeTenant("M1Up")
	dueUp, _ := seedCorrectedDue(t, tidUp, 200000, 500000, "2026-12", 500000, "partial")

	netUp, err := payRepo.GetDueNetPaidPaise(ctx, dueUp)
	if err != nil || netUp != 500000 {
		t.Fatalf("GetDueNetPaidPaise upward: got %d err=%v, want 500000", netUp, err)
	}

	// 6. Trigger enforcement: refund allocation of 300001 must fail with SQLSTATE 23514; 300000 must succeed.
	// Insert gateway_refunds + refund_allocations inside a transaction so deferred refund_allocation_sum_guard evaluates at commit.
	overTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin over-cap tx: %v", err)
	}
	refOver := uuid.New()
	if _, err := overTx.Exec(ctx, `
		INSERT INTO gateway_refunds (id, payment_id, property_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
		VALUES ($1, $2, $3, 'cashfree', $4, $5, 300001, 'initiated', 'owner', $6, 'M1 over-cap test')`,
		refOver, corrDown, propID, fmt.Sprintf("m1-over-%s", refOver.String()[:8]), uuid.New().String(), ownerID,
	); err != nil {
		_ = overTx.Rollback(ctx)
		t.Fatalf("insert over-cap refund: %v", err)
	}
	_, err = overTx.Exec(ctx, `
		INSERT INTO refund_allocations (refund_id, due_id, amount_paise)
		VALUES ($1, $2, 300001)`, refOver, dueDown)
	_ = overTx.Rollback(ctx)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || !strings.Contains(pgErr.Message, "refund_allocation_due_cap_guard") {
		t.Fatalf("expected SQLSTATE 23514 from fn_refund_allocation_due_cap_guard on 300001 > 300000, got: %v", err)
	}
	t.Logf("Trigger cap enforced: SQLSTATE=%s msg=%s", pgErr.Code, pgErr.Message)

	exactTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin exact-cap tx: %v", err)
	}
	refExact := uuid.New()
	if _, err := exactTx.Exec(ctx, `
		INSERT INTO gateway_refunds (id, payment_id, property_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
		VALUES ($1, $2, $3, 'cashfree', $4, $5, 300000, 'initiated', 'owner', $6, 'M1 exact-cap test')`,
		refExact, corrDown, propID, fmt.Sprintf("m1-exact-%s", refExact.String()[:8]), uuid.New().String(), ownerID,
	); err != nil {
		_ = exactTx.Rollback(ctx)
		t.Fatalf("insert exact-cap refund: %v", err)
	}
	if _, err := exactTx.Exec(ctx, `
		INSERT INTO refund_allocations (refund_id, due_id, amount_paise)
		VALUES ($1, $2, 300000)`, refExact, dueDown); err != nil {
		_ = exactTx.Rollback(ctx)
		t.Fatalf("expected exact-cap refund allocation 300000 to succeed, got: %v", err)
	}
	if err := exactTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback exact-cap tx: %v", err)
	}
	t.Log("Exact-cap refund allocation (300000 <= 300000) accepted by trigger")

	// 7. RLS check under pgapp_app (matching property returns 300000; unset/mismatched returns 0).
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin RLS tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SET LOCAL ROLE pgapp_app`); err != nil {
		t.Fatalf("SET LOCAL ROLE pgapp_app: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.current_property_id', $1, true)`, propID.String()); err != nil {
		t.Fatalf("set current_property_id: %v", err)
	}
	var rlsNet int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE((SELECT SUM(amount_paise) FROM payment_allocations WHERE due_id = $1 AND NOT EXISTS (SELECT 1 FROM financial_corrections fc WHERE fc.original_payment_id = payment_allocations.payment_id)), 0)`,
		dueDown,
	).Scan(&rlsNet); err != nil {
		t.Fatalf("pgapp_app scoped netPaid query: %v", err)
	}
	if rlsNet != 300000 {
		t.Fatalf("pgapp_app scoped netPaid: got %d, want 300000", rlsNet)
	}

	if _, err := tx.Exec(ctx, `SELECT set_config('app.current_property_id', $1, true)`, uuid.New().String()); err != nil {
		t.Fatalf("set mismatched current_property_id: %v", err)
	}
	var rlsMismatch int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE((SELECT SUM(amount_paise) FROM payment_allocations WHERE due_id = $1 AND NOT EXISTS (SELECT 1 FROM financial_corrections fc WHERE fc.original_payment_id = payment_allocations.payment_id)), 0)`,
		dueDown,
	).Scan(&rlsMismatch); err != nil {
		t.Fatalf("pgapp_app mismatched netPaid query: %v", err)
	}
	if rlsMismatch != 0 {
		t.Fatalf("pgapp_app mismatched netPaid: got %d, want 0 (fail-closed)", rlsMismatch)
	}
	t.Log("RLS verified under pgapp_app: scoped=300000, mismatched=0")

	// 8. Departure settlement overpayment (unusedRentRefundPaise) & shortfall cases.
	mirror := &testMirrorer{}
	payoutRepo := NewPayoutRepo(pool, mirror)

	// 8a. Overpayment case: netPaid=300000 (orig 500000 -> corr 300000), prorated=200000 -> unusedRentRefundPaise=100000 (NOT 600000).
	tidDepOver := makeTenant("M1DepOver")
	_, _ = seedCorrectedDue(t, tidDepOver, 500000, 300000, "2026-12", 700000, "partial")
	depOverID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenant_departures (id, tenant_id, property_id, notice_given_at, planned_vacate_date, deposit_amount_paise, net_refund_paise, status)
		VALUES ($1, $2, $3, NOW(), '2026-12-15', 500000, 0, 'pending')`,
		depOverID, tidDepOver, propID,
	); err != nil {
		t.Fatalf("insert depOver: %v", err)
	}
	depOver, err := payoutRepo.SettleDepartureUnderLock(ctx, SettleDepartureParams{
		DepartureID:       depOverID,
		ActualVacateDate:  time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
		ProratedRentPaise: 200000,
		SettlementMode:    "offline_cash",
	})
	if err != nil {
		t.Fatalf("SettleDepartureUnderLock overpayment: %v", err)
	}
	if depOver.UnusedRentRefundPaise != 100000 || depOver.ProratedRentOwedPaise != 0 {
		t.Fatalf("depOver: got unused=%d owed=%d, want unused=100000 owed=0", depOver.UnusedRentRefundPaise, depOver.ProratedRentOwedPaise)
	}
	t.Logf("Departure overpayment verified: unusedRentRefundPaise=%d", depOver.UnusedRentRefundPaise)

	// 8b. Shortfall case: netPaid=300000 (orig 500000 -> corr 300000), prorated=400000 -> unused=0, owed=100000 (NOT unused=400000).
	tidDepShort := makeTenant("M1DepShort")
	_, _ = seedCorrectedDue(t, tidDepShort, 500000, 300000, "2026-12", 700000, "partial")
	depShortID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenant_departures (id, tenant_id, property_id, notice_given_at, planned_vacate_date, deposit_amount_paise, net_refund_paise, status)
		VALUES ($1, $2, $3, NOW(), '2026-12-15', 500000, 0, 'pending')`,
		depShortID, tidDepShort, propID,
	); err != nil {
		t.Fatalf("insert depShort: %v", err)
	}
	depShort, err := payoutRepo.SettleDepartureUnderLock(ctx, SettleDepartureParams{
		DepartureID:       depShortID,
		ActualVacateDate:  time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
		ProratedRentPaise: 400000,
		SettlementMode:    "offline_cash",
	})
	if err != nil {
		t.Fatalf("SettleDepartureUnderLock shortfall: %v", err)
	}
	if depShort.UnusedRentRefundPaise != 0 || depShort.ProratedRentOwedPaise != 100000 {
		t.Fatalf("depShort: got unused=%d owed=%d, want unused=0 owed=100000", depShort.UnusedRentRefundPaise, depShort.ProratedRentOwedPaise)
	}
	t.Logf("Departure shortfall verified: unused=%d owed=%d", depShort.UnusedRentRefundPaise, depShort.ProratedRentOwedPaise)

	// 9. EXPLAIN plan check (verify clean execution and log plan).
	rows, err := pool.Query(ctx, `
		EXPLAIN SELECT COALESCE((SELECT SUM(amount_paise) FROM payment_allocations WHERE due_id = $1 AND NOT EXISTS (SELECT 1 FROM financial_corrections fc WHERE fc.original_payment_id = payment_allocations.payment_id)), 0)`,
		dueDown,
	)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	defer rows.Close()
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan EXPLAIN line: %v", err)
		}
		planLines = append(planLines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("EXPLAIN rows err: %v", err)
	}
	t.Logf("EXPLAIN plan:\n%s", strings.Join(planLines, "\n"))
	_ = domain.DueStatusPartial
}
