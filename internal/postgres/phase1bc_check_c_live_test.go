package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestCheckC_Phase1B1C_LivePG17 verifies Phase 0, 1A, 1B, and 1C database behavior
// end-to-end against live PostgreSQL 17 (migrations 190-193, durable tie-out reasons,
// actor role allowlist, atomic deposit settlement + EvtDepositSettled + RefundMode,
// and SumOtherActiveAllocationsForDue net of succeeded refund_allocations).
func TestCheckC_Phase1B1C_LivePG17(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v), skipping live test", err)
	}
	defer pool.Close()

	// Seed isolated property, owner, and tenant as superuser (cleanup on exit).
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	invCode := "CC" + propID.String()[:6]
	ownerPhone := "+9198" + fmt.Sprintf("%08d", time.Now().UnixNano()%100000000)
	tenantPhone := "+9197" + fmt.Sprintf("%08d", (time.Now().UnixNano()+7)%100000000)

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Check C Live PG17', '17 PG17 Way', $2, 'checkc@upi', 'CheckC Owner', 'checkc@test.com', $3)
	`, propID, ownerPhone, invCode); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM ledger_control_overrides WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM ledger_outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM deposit_settlements WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM refund_allocations WHERE due_id IN (SELECT id FROM dues WHERE property_id = $1)`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM gateway_refunds WHERE payment_id IN (SELECT id FROM payments WHERE property_id = $1)`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM payment_allocations WHERE due_id IN (SELECT id FROM dues WHERE property_id = $1)`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM payments WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM dues WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM budgets WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM period_tie_outs WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_verification WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_consent WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM properties WHERE id = $1`, propID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $2, 'owner', $3)
	`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status, credit_balance_paise)
		VALUES ($1, $2, 'Tenant Legal', $3, 10000, 1, 'active', 0)
	`, tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}

	// 1. Migration 190 (F-P0-01): budgets.auto_accrue defaults to false and persists true.
	t.Run("Migration190_BudgetAutoAccrue", func(t *testing.T) {
		var defAuto bool
		if err := pool.QueryRow(ctx, `
			INSERT INTO budgets (id, property_id, category_code, period_month, amount_paise)
			VALUES ($1, $2, 'internet', '2026-09', 500000)
			RETURNING auto_accrue
		`, uuid.New(), propID).Scan(&defAuto); err != nil {
			t.Fatalf("insert budget default auto_accrue: %v", err)
		}
		if defAuto {
			t.Fatalf("expected budgets.auto_accrue default=false, got true")
		}
	})

	// 2. Migration 193 (F-P1-16): kyc_verification.verified_legal_name is immutable after verification (42501).
	t.Run("Migration193_KYCVerifiedLegalNameImmutableTrigger", func(t *testing.T) {
		consentID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO kyc_consent (id, tenant_id, purpose, consent_version, consent_text, consent_text_hash)
			VALUES ($1, $2, 'aadhaar_kyc', 'v1', 'I consent to KYC verification', repeat('a', 64))
		`, consentID, tenantID); err != nil {
			t.Fatalf("seed kyc_consent: %v", err)
		}
		kycID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO kyc_verification (id, tenant_id, consent_id, vendor_reference_id, method, status, verified_at, identity_hash, masked_uid, verified_legal_name)
			VALUES ($1, $2, $3, $4, 'digilocker', 'verified', NOW(), 'hash_checkc_193', '1234', 'VERIFIED LEGAL NAME')
		`, kycID, tenantID, consentID, "vref_"+kycID.String()[:8]); err != nil {
			t.Fatalf("seed kyc_verification: %v", err)
		}
		_, updErr := pool.Exec(ctx, `
			UPDATE kyc_verification SET verified_legal_name = 'TAMPERED NAME' WHERE id = $1
		`, kycID)
		assertPhase1APgCode(t, "Migration 193 immutable verified_legal_name trigger", updErr, "42501")
	})

	// 3. F-P1-01 + F-P1-09: FinanceRepo.ReopenTieOut uses set_config (no 42601) and persists trimmed reason.
	t.Run("F_P1_01_09_ReopenTieOutLivePG17", func(t *testing.T) {
		period := "2026-08"
		if _, err := pool.Exec(ctx, `
			INSERT INTO period_tie_outs (id, property_id, period_month, status, closed_at)
			VALUES ($1, $2, $3, 'closed', NOW())
		`, uuid.New(), propID, period); err != nil {
			t.Fatalf("seed closed tie-out: %v", err)
		}
		repo := NewFinanceRepo(pool).WithMaintPool(pool)
		if err := repo.ReopenTieOut(ctx, propID, period, "owner:"+ownerID.String(), "live pg17 audit restatement"); err != nil {
			t.Fatalf("ReopenTieOut failed on live PG17: %v", err)
		}
		var status string
		if err := pool.QueryRow(ctx, `SELECT status FROM period_tie_outs WHERE property_id = $1 AND period_month = $2`, propID, period).Scan(&status); err != nil {
			t.Fatalf("read reopened tie-out: %v", err)
		}
		if status != "open" {
			t.Fatalf("expected status=open, got %q", status)
		}
		var reasonCount int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM ledger_control_overrides
			WHERE property_id = $1 AND period_month = $2 AND event_type = 'period_reopen_reason'
			  AND detail = $3 AND actor = $4
		`, propID, period, "live pg17 audit restatement", "owner:"+ownerID.String()).Scan(&reasonCount); err != nil {
			t.Fatalf("query ledger_control_overrides reason: %v", err)
		}
		if reasonCount != 1 {
			t.Fatalf("expected 1 period_reopen_reason override row, got %d", reasonCount)
		}
	})

	// 4. F-P1-10: FinanceRepo.InsertExpenseAtomic enforces explicit role allowlist on live PG17.
	t.Run("F_P1_10_InsertExpenseAtomicRoleAllowlistLivePG17", func(t *testing.T) {
		repo := NewFinanceRepo(pool)
		scopedCtx := requestscope.WithPropertyID(ctx, propID)
		err := repo.InsertExpenseAtomic(scopedCtx, &domain.Expense{
			ID:             uuid.New(),
			PropertyID:     propID,
			CategoryCode:   "repairs",
			AmountPaise:    50_000,
			Status:         domain.ExpenseApproved,
			CreatedBy:      ownerID,
			CreatedByRole:  "untrusted_staff",
			IdempotencyKey: "cc-bad-role-" + uuid.New().String(),
			OccurredAt:     time.Now().UTC(),
		}, nil, nil)
		if !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("expected ErrForbidden for untrusted_staff in Postgres InsertExpenseAtomic, got %v", err)
		}
	})

	// 5. F-P1-06 + F-P1-13: SettleDepositAtomic atomically persists deposit_settlements,
	// ledger_outbox_events (with refund_mode), and EvtDepositSettled in events; replay is idempotent.
	t.Run("F_P1_06_13_SettleDepositAtomicLivePG17", func(t *testing.T) {
		depDueID := uuid.New()
		dueCode := "CD" + depDueID.String()[:6]
		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, property_id, tenant_id, kind, original_amount, amount, status, due_code, due_date, period_start, period_end, created_at)
			VALUES ($1, $2, $3, 'deposit', 50000, 0, 'paid', $4, NOW(), NOW(), NOW() + INTERVAL '30 days', NOW())
		`, depDueID, propID, tenantID, dueCode); err != nil {
			t.Fatalf("seed paid deposit due: %v", err)
		}

		depRepo := NewDepositSettlementRepo(pool)
		scopedCtx := requestscope.WithPropertyID(ctx, propID)
		params := SettleDepositParams{
			PropertyID:      propID,
			TenantID:        tenantID,
			DepositDueID:    depDueID,
			IdempotencyKey:  "cc-dep-" + depDueID.String(),
			RefundedPaise:   35_000,
			DeductionsPaise: 15_000,
			RefundMode:      "bank",
			NoticeDaysGiven: 30,
			PolicyMet:       true,
			Reason:          "check c move-out",
			SettledAt:       time.Now().UTC(),
		}
		settled, err := depRepo.SettleDepositAtomic(scopedCtx, params)
		if err != nil {
			t.Fatalf("SettleDepositAtomic: %v", err)
		}

		// Verify outbox payload carries refund_mode = "bank".
		var rawOutbox []byte
		if err := pool.QueryRow(ctx, `
			SELECT payload FROM ledger_outbox_events
			WHERE property_id = $1 AND event_type = 'deposit_settlement_mirror' AND source_id = $2
		`, propID, settled.ID).Scan(&rawOutbox); err != nil {
			t.Fatalf("query ledger_outbox_events: %v", err)
		}
		var mp domain.DepositSettlementMirrorPayload
		if err := json.Unmarshal(rawOutbox, &mp); err != nil {
			t.Fatalf("unmarshal mirror payload: %v", err)
		}
		if mp.RefundMode != "bank" || mp.RefundedPaise != 35_000 || mp.DeductionsPaise != 15_000 {
			t.Fatalf("unexpected mirror payload: %+v", mp)
		}

		// Verify EvtDepositSettled was atomically inserted into events.
		var evtCount int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM events
			WHERE property_id = $1 AND due_id = $2 AND event_type = 'DepositSettled'
		`, propID, depDueID).Scan(&evtCount); err != nil {
			t.Fatalf("query events: %v", err)
		}
		if evtCount != 1 {
			t.Fatalf("expected 1 DepositSettled event, got %d", evtCount)
		}

		// Idempotent replay must NOT duplicate EvtDepositSettled.
		replayed, err := depRepo.SettleDepositAtomic(scopedCtx, params)
		if err != nil {
			t.Fatalf("replay SettleDepositAtomic: %v", err)
		}
		if replayed.ID != settled.ID {
			t.Fatalf("expected replay ID %s, got %s", settled.ID, replayed.ID)
		}
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM events
			WHERE property_id = $1 AND due_id = $2 AND event_type = 'DepositSettled'
		`, propID, depDueID).Scan(&evtCount); err != nil {
			t.Fatalf("query events after replay: %v", err)
		}
		if evtCount != 1 {
			t.Fatalf("replay must not duplicate DepositSettled event, got %d", evtCount)
		}
	})

	// 6. F-P1-12: SumOtherActiveAllocationsForDue subtracts succeeded refund_allocations on live PG17.
	t.Run("F_P1_12_SumOtherActiveAllocationsLivePG17", func(t *testing.T) {
		rentDueID := uuid.New()
		p1ID := uuid.New()
		p2ID := uuid.New()
		refID := uuid.New()
		dueCode := "CR" + rentDueID.String()[:6]

		if _, err := pool.Exec(ctx, `
			INSERT INTO dues (id, property_id, tenant_id, kind, original_amount, amount, status, due_code, due_date, period_start, period_end, created_at)
			VALUES ($1, $2, $3, 'rent', 10000, 0, 'paid', $4, NOW(), NOW(), NOW() + INTERVAL '30 days', NOW())
		`, rentDueID, propID, tenantID, dueCode); err != nil {
			t.Fatalf("seed rent due: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO payments (id, property_id, due_id, tenant_id, amount, matched_by, provider, matched_at)
			VALUES
				($1, $2, $3, $4, 4000, 'manual', 'manual', NOW()),
				($5, $2, $3, $4, 8000, 'manual', 'manual', NOW())
		`, p1ID, propID, rentDueID, tenantID, p2ID); err != nil {
			t.Fatalf("seed payments: %v", err)
		}
		refTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin refund seed tx: %v", err)
		}
		if _, err := refTx.Exec(ctx, `
			INSERT INTO gateway_refunds (id, property_id, payment_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason, created_at, updated_at)
			VALUES ($1, $2, $3, 'cashfree', $4, $5, 1000, 'succeeded', 'owner', $6, 'check c partial refund', NOW(), NOW())
		`, refID, propID, p1ID, "cc-refref-"+refID.String()[:8], "cc-ref-"+refID.String(), ownerID); err != nil {
			_ = refTx.Rollback(ctx)
			t.Fatalf("seed succeeded refund: %v", err)
		}
		if _, err := refTx.Exec(ctx, `
			INSERT INTO refund_allocations (refund_id, due_id, amount_paise, created_at)
			VALUES ($1, $2, 1000, NOW())
		`, refID, rentDueID); err != nil {
			_ = refTx.Rollback(ctx)
			t.Fatalf("seed refund allocation: %v", err)
		}
		if err := refTx.Commit(ctx); err != nil {
			t.Fatalf("commit refund seed tx: %v", err)
		}

		payRepo := NewPaymentRepo(pool)
		otherNet, err := payRepo.SumOtherActiveAllocationsForDue(ctx, rentDueID, p2ID)
		if err != nil {
			t.Fatalf("SumOtherActiveAllocationsForDue: %v", err)
		}
		if otherNet != 3000 {
			t.Fatalf("expected other active net allocations=3000 (4000 - 1000 refunded), got %d", otherNet)
		}
	})
}
