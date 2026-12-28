package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestP4_GuardTerminalRefundIdempotencyReuse(t *testing.T) {
	for _, terminal := range []string{domain.RefundStatusFailed, domain.RefundStatusCancelled, domain.RefundStatusSucceeded} {
		if err := guardReceiptRefundReuseStatus(terminal); err == nil {
			t.Fatalf("expected error for terminal status %q, got nil", terminal)
		}
	}
	for _, active := range []string{domain.RefundStatusInitiated, domain.RefundStatusPending, domain.RefundStatusNeedsReview} {
		if err := guardReceiptRefundReuseStatus(active); err != nil {
			t.Fatalf("unexpected error for non-terminal status %q: %v", active, err)
		}
	}
}

func TestP4_LivePG_CleanupFailedRefundAndOwnerRetryIdempotency(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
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
	ownerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	payID := uuid.New()
	receiptID := uuid.New()
	rf1ID := uuid.New()
	suffix := uuid.New().String()[:8]
	now := time.Now().UTC().Truncate(time.Second)
	orderID := "ord_p4api_" + suffix
	cfPayID := "cf_p4api_" + suffix
	rf1Ref := "rf_p4api_1_" + suffix
	idem1 := "idem_p4api_1_" + suffix
	idem2 := "idem_p4api_2_" + suffix

	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role, token_version) VALUES ($1, $2, 'owner', 1)`,
		ownerID, fmt.Sprintf("+91989%07d", time.Now().UnixNano()%10000000)); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'P4 API PG', '1 P4 Rd', '+919999900088', 'p4a@upi', 'P4 Owner', $2, $3)`,
		propID, fmt.Sprintf("p4a-%s@test.com", suffix), fmt.Sprintf("P4A%s", suffix[:5])); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET property_id = $1 WHERE id = $2`, propID, ownerID); err != nil {
		t.Fatalf("link owner property_id: %v", err)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_commands WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM ledger_outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM refund_allocations WHERE refund_id IN (SELECT id FROM gateway_refunds WHERE property_id = $1)`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM gateway_refunds WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payments WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, ownerID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'P4 API Tenant', $3, 100000, 1, 'active')`,
		tenantID, propID, fmt.Sprintf("+91980%07d", time.Now().UnixNano()%10000000)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'paid')`,
		dueID, fmt.Sprintf("P4%s", suffix[:5]), tenantID, propID); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, cf_payment_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, $5, 50000, 'paid')`,
		intentID, propID, dueID, orderID, cfPayID); err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payments (id, property_id, tenant_id, amount, matched_by, provider, cf_payment_id, provider_payment_id, is_unapplied, matched_at, provider_payment_at)
		VALUES ($1, $2, $3, 50000, 'cashfree', 'cashfree', $4, $4, true, $5, $5)`,
		payID, propID, tenantID, cfPayID, now); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO gateway_refunds (id, property_id, payment_id, provider, refund_reference, idempotency_key, amount_paise, status, source, initiated_by, reason)
		VALUES ($1, $2, $3, 'cashfree', $4, $5, 50000, 'initiated', 'owner', $6, 'refund of unapplied held receipt')`,
		rf1ID, propID, payID, rf1Ref, idem1, ownerID); err != nil {
		t.Fatalf("seed rf1: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO unmatched_gateway_receipts (
			id, property_id, payment_intent_id, due_id, tenant_id, payment_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
			amount_paise, currency, failure_reason, raw_payload, status, resolution_refund_id, resolution_idempotency_key
		) VALUES ($1, $2, $3, $4, $5, $6, 'cashfree', $7, $8, $8, 50000, 'INR', 'due_already_settled', '{}'::jsonb, 'resolving', $9, $10)`,
		receiptID, propID, intentID, dueID, tenantID, payID, orderID, cfPayID, rf1ID, idem1); err != nil {
		t.Fatalf("seed receipt: %v", err)
	}

	ctxProp := requestscope.WithPropertyID(ctx, propID)
	ctxProp = requestscope.WithUserID(ctxProp, ownerID)
	ctxProp = requestscope.WithRole(ctxProp, string(domain.RoleOwner))
	runner := &postgresRefundTxRunner{pool: pool}

	// 1. CleanupFailedRefund resets receipt from resolving -> held (clearing refund link & idem key).
	rf1Failed := &domain.GatewayRefund{
		ID: rf1ID, PaymentID: payID, PropertyID: propID, Provider: "cashfree",
		RefundReference: &rf1Ref, IdempotencyKey: &idem1, AmountPaise: 50000,
		Status: domain.RefundStatusFailed, Source: "owner", InitiatedBy: &ownerID,
		Reason: "refund of unapplied held receipt",
	}
	if err := runner.CleanupFailedRefund(ctxProp, rf1Failed); err != nil {
		t.Fatalf("CleanupFailedRefund failed: %v", err)
	}
	var st string
	var resRF *uuid.UUID
	var resIdem *string
	if err := pool.QueryRow(ctx, `SELECT status, resolution_refund_id, resolution_idempotency_key FROM unmatched_gateway_receipts WHERE id = $1`, receiptID).Scan(&st, &resRF, &resIdem); err != nil {
		t.Fatalf("read receipt after CleanupFailedRefund: %v", err)
	}
	if st != domain.ReceiptStatusHeld || resRF != nil || resIdem != nil {
		t.Fatalf("after CleanupFailedRefund: status=%s resRF=%v resIdem=%v, want held/nil/nil", st, resRF, resIdem)
	}

	// Build handler wired to real scoped repos on Neon pg_test.
	scopedDB := postgres.NewScopedDB(pool)
	payRepo := postgres.NewPaymentRepo(scopedDB)
	intentRepo := postgres.NewPaymentIntentRepo(scopedDB)
	h := &Handlers{
		Deps: Deps{
			Pool:               pool,
			AppPool:            pool,
			UnmatchedReceipts:  payRepo,
			GatewayPaymentRepo: payRepo,
			IntentStore:        intentRepo,
			OnboardingSettings: postgres.NewOnboardingSettingsRepo(scopedDB),
			UserStore:          postgres.NewUserRepo(scopedDB),
			Auth:               &refundStepUpAuthService{validOTP: "123456"},
		},
	}

	callRefundEndpoint := func(idemKey string) *httptest.ResponseRecorder {
		gin.SetMode(gin.TestMode)
		body, _ := json.Marshal(map[string]any{
			"reason":          "refund of unapplied held receipt",
			"idempotency_key": idemKey,
			"step_up_auth":    map[string]any{"otp": "123456"},
		})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req := httptest.NewRequest(http.MethodPost, "/owner/unapplied-receipts/"+receiptID.String()+"/refund", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(ctxProp)
		c.Request = req
		c.Params = gin.Params{{Key: "id", Value: receiptID.String()}}
		c.Set(auth.ContextClaimsKey, &auth.Claims{
			UserID:     ownerID,
			Role:       domain.RoleOwner,
			PropertyID: &propID,
		})
		h.OwnerRefundUnappliedReceipt(c)
		return w
	}

	// 7. Reusing SAME idempotency key (idem1) of the failed refund MUST return HTTP 409 with IDEMPOTENCY_CONFLICT and NOT re-link rf1!
	wSame := callRefundEndpoint(idem1)
	if wSame.Code != http.StatusConflict {
		t.Fatalf("same-key retry of failed refund: got HTTP %d (body=%s), want 409", wSame.Code, wSame.Body.String())
	}
	var errResp map[string]any
	if err := json.Unmarshal(wSame.Body.Bytes(), &errResp); err != nil || errResp["code"] != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("same-key retry error code mismatch: body=%s", wSame.Body.String())
	}
	if err := pool.QueryRow(ctx, `SELECT status, resolution_refund_id FROM unmatched_gateway_receipts WHERE id = $1`, receiptID).Scan(&st, &resRF); err != nil {
		t.Fatalf("read receipt after same-key retry: %v", err)
	}
	if st != domain.ReceiptStatusHeld || resRF != nil {
		t.Fatalf("same-key retry wedged receipt: status=%s resRF=%v, want held/nil", st, resRF)
	}
	var rfCount, cmdCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM gateway_refunds WHERE property_id = $1`, propID).Scan(&rfCount); err != nil || rfCount != 1 {
		t.Fatalf("same-key 409 must not insert refund: count=%d err=%v", rfCount, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_commands WHERE property_id = $1`, propID).Scan(&cmdCount); err != nil || cmdCount != 0 {
		t.Fatalf("same-key 409 must not insert payment_command: count=%d err=%v", cmdCount, err)
	}

	// 8. Retrying with NEW idempotency key (idem2) MUST succeed (HTTP 202), create a NEW refund, and reuse payID + single payment_mirror!
	wNew := callRefundEndpoint(idem2)
	if wNew.Code != http.StatusAccepted {
		t.Fatalf("new-key retry after failed refund: got HTTP %d (body=%s), want 202", wNew.Code, wNew.Body.String())
	}
	var gotPayID *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT status, resolution_refund_id, payment_id FROM unmatched_gateway_receipts WHERE id = $1`, receiptID).Scan(&st, &resRF, &gotPayID); err != nil {
		t.Fatalf("read receipt after new-key retry: %v", err)
	}
	if st != domain.ReceiptStatusResolving || resRF == nil || *resRF == rf1ID || gotPayID == nil || *gotPayID != payID {
		t.Fatalf("new-key retry state mismatch: status=%s resRF=%v (old=%s) payID=%v (want=%s)", st, resRF, rf1ID, gotPayID, payID)
	}
	var payCount, mirrorCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE property_id = $1`, propID).Scan(&payCount); err != nil {
		t.Fatalf("count payments: %v", err)
	}
	if payCount != 1 {
		t.Fatalf("expected existing payment reused (count=1), got %d", payCount)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE idempotency_key = $1`, "payment_mirror:"+payID.String()).Scan(&mirrorCount); err != nil || mirrorCount != 1 {
		t.Fatalf("expected single payment_mirror outbox event, got count=%d err=%v", mirrorCount, err)
	}

	// 8b. SettleRefund with status=cancelled on the new refund MUST also reset receipt resolving -> held.
	rf2ID := *resRF
	rf2Ref := "rf2-settle-" + rf2ID.String()[:8]
	rf2Idem := idem2
	rf2Row := &domain.GatewayRefund{
		ID:              rf2ID,
		PropertyID:      propID,
		PaymentID:       payID,
		Provider:        "cashfree",
		RefundReference: &rf2Ref,
		IdempotencyKey:  &rf2Idem,
		AmountPaise:     50000,
		Status:          domain.RefundStatusCancelled,
		Source:          "owner",
		InitiatedBy:     &ownerID,
		Reason:          "refund of unapplied held receipt",
		CreatedAt:       now,
		UpdatedAt:       time.Now().UTC(),
	}
	if err := runner.SettleRefund(ctxProp, propID, &domain.Payment{ID: payID, PropertyID: &propID, IsUnapplied: true}, OwnerRefundRequest{AmountPaise: 50000}, rf2Row, nil); err != nil {
		t.Fatalf("SettleRefund(cancelled) failed: %v", err)
	}
	var resKey2 *string
	if err := pool.QueryRow(ctx, `SELECT status, resolution_refund_id, resolution_idempotency_key, payment_id FROM unmatched_gateway_receipts WHERE id = $1`, receiptID).Scan(&st, &resRF, &resKey2, &gotPayID); err != nil {
		t.Fatalf("read receipt after SettleRefund(cancelled): %v", err)
	}
	if st != domain.ReceiptStatusHeld || resRF != nil || resKey2 != nil || gotPayID == nil || *gotPayID != payID {
		t.Fatalf("after SettleRefund(cancelled): status=%s resRF=%v resKey=%v payID=%v, want held/nil/nil/%s", st, resRF, resKey2, gotPayID, payID)
	}

	// 8c. Concurrent ReconcileRefundTransition(succeeded) vs CleanupFailedRefund(failed) on a fresh retry rf3
	// must leave the receipt consistent with the authoritative DB refund status and never reopen a resolved receipt.
	idem3 := "idem-p4-3-" + suffix
	wNew3 := callRefundEndpoint(idem3)
	if wNew3.Code != http.StatusAccepted {
		t.Fatalf("third retry (idem3): got HTTP %d (body=%s), want 202", wNew3.Code, wNew3.Body.String())
	}
	if err := pool.QueryRow(ctx, `SELECT status, resolution_refund_id FROM unmatched_gateway_receipts WHERE id = $1`, receiptID).Scan(&st, &resRF); err != nil || resRF == nil {
		t.Fatalf("read receipt after idem3: status=%s resRF=%v err=%v", st, resRF, err)
	}
	rf3ID := *resRF
	rf3Ref := "rf3-race-" + rf3ID.String()[:8]
	rf3Base := domain.GatewayRefund{
		ID: rf3ID, PropertyID: propID, PaymentID: payID, Provider: "cashfree",
		RefundReference: &rf3Ref, IdempotencyKey: &idem3, AmountPaise: 50000,
		Status: domain.RefundStatusInitiated, Source: "owner", InitiatedBy: &ownerID,
		Reason: "refund of unapplied held receipt", CreatedAt: now, UpdatedAt: time.Now().UTC(),
	}
	startRace := make(chan struct{})
	var raceWG sync.WaitGroup
	raceWG.Add(2)
	go func() {
		defer raceWG.Done()
		<-startRace
		cp := rf3Base
		_ = payRepo.ReconcileRefundTransition(ctxProp, &cp, domain.RefundStatusSucceeded)
	}()
	go func() {
		defer raceWG.Done()
		<-startRace
		cp := rf3Base
		cp.Status = domain.RefundStatusFailed
		_ = runner.CleanupFailedRefund(ctxProp, &cp)
	}()
	close(startRace)
	raceWG.Wait()

	var rf3Final string
	if err := pool.QueryRow(ctx, `SELECT status FROM gateway_refunds WHERE id = $1`, rf3ID).Scan(&rf3Final); err != nil {
		t.Fatalf("read rf3 final status: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status, resolution_refund_id FROM unmatched_gateway_receipts WHERE id = $1`, receiptID).Scan(&st, &resRF); err != nil {
		t.Fatalf("read receipt after rf3 race: %v", err)
	}
	switch rf3Final {
	case domain.RefundStatusSucceeded:
		if st != domain.ReceiptStatusResolved || resRF == nil || *resRF != rf3ID {
			t.Fatalf("rf3 succeeded in race but receipt not resolved: status=%s resRF=%v", st, resRF)
		}
	case domain.RefundStatusFailed:
		if st != domain.ReceiptStatusHeld || resRF != nil {
			t.Fatalf("rf3 failed in race but receipt not held: status=%s resRF=%v", st, resRF)
		}
	default:
		t.Fatalf("rf3 race ended in unexpected status=%s", rf3Final)
	}
}
