package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestP6_RespondRefundValidationErr(t *testing.T) {
	gin.SetMode(gin.TestMode)

	run := func(err error, defaultStatus int) (bool, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		handled := respondRefundValidationErr(c, err, defaultStatus)
		return handled, w
	}

	t.Run("wrapped_error_explicit_status_and_code", func(t *testing.T) {
		wrapped := fmt.Errorf("prepare refund: %w", &refundValidationErr{
			msg:    "refund amount exceeds remaining balance",
			status: http.StatusBadRequest,
			code:   apierr.CodePaymentRefundExceedsBalance,
		})
		handled, w := run(wrapped, http.StatusUnprocessableEntity)
		if !handled || w.Code != http.StatusBadRequest {
			t.Fatalf("got handled=%v status=%d, want true/400", handled, w.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body["code"] != string(apierr.CodePaymentRefundExceedsBalance) {
			t.Fatalf("got code=%v, want %s", body["code"], apierr.CodePaymentRefundExceedsBalance)
		}
	})

	t.Run("zero_status_uses_400_default", func(t *testing.T) {
		handled, w := run(&refundValidationErr{msg: "settled departure"}, http.StatusBadRequest)
		if !handled || w.Code != http.StatusBadRequest {
			t.Fatalf("got handled=%v status=%d body=%s, want true/400", handled, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"error":"settled departure"`) {
			t.Fatalf("unexpected body: %s", w.Body.String())
		}
	})

	t.Run("zero_status_preserves_422_default_for_approvals", func(t *testing.T) {
		handled, w := run(&refundValidationErr{msg: "approval validation"}, http.StatusUnprocessableEntity)
		if !handled || w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("got handled=%v status=%d, want true/422", handled, w.Code)
		}
	})

	t.Run("empty_code_omits_code_field", func(t *testing.T) {
		handled, w := run(&refundValidationErr{msg: "idempotency key conflict", status: http.StatusConflict}, http.StatusBadRequest)
		if !handled || w.Code != http.StatusConflict {
			t.Fatalf("got handled=%v status=%d, want true/409", handled, w.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, hasCode := body["code"]; hasCode || body["error"] != "idempotency key conflict" {
			t.Fatalf("unexpected body: %+v", body)
		}
	})

	t.Run("ordinary_error_returns_false", func(t *testing.T) {
		handled, _ := run(fmt.Errorf("db connection lost"), http.StatusBadRequest)
		if handled {
			t.Fatal("expected ordinary error not to be handled as refundValidationErr")
		}
	})
}

func TestP6_LivePG_UnappliedReceiptValidationAndRetry(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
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
		t.Fatalf("unexpected database %q; expected pg_test", dbName)
	}

	ownerID := uuid.New()
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	payID := uuid.New()
	rf1ID := uuid.New()
	receiptID := uuid.New()
	suffix := uuid.New().String()[:8]
	orderID := "ord_p6_" + suffix
	cfPayID := "cf_p6_" + suffix
	rf1Ref := "rf_p6_1_" + suffix
	idem1 := "idem-p6-1-" + suffix
	idem2 := "idem-p6-2-" + suffix
	now := time.Now().UTC()

	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role, token_version) VALUES ($1, $2, 'owner', 1)`,
		ownerID, fmt.Sprintf("+91986%07d", time.Now().UnixNano()%10000000)); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'P6 API PG', '6 P6 Rd', '+919999900066', 'p6@upi', 'P6 Owner', $2, $3)`,
		propID, fmt.Sprintf("p6-%s@test.com", suffix), fmt.Sprintf("P6%s", suffix[:5])); err != nil {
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
		VALUES ($1, $2, 'P6 Tenant', $3, 100000, 1, 'active')`,
		tenantID, propID, fmt.Sprintf("+91985%07d", time.Now().UnixNano()%10000000)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, tenant_id, property_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'paid')`,
		dueID, fmt.Sprintf("P6%s", suffix[:5]), tenantID, propID); err != nil {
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
		VALUES ($1, $2, $3, 'cashfree', $4, $5, 50000, 'failed', 'owner', $6, 'original failure reason')`,
		rf1ID, propID, payID, rf1Ref, idem1, ownerID); err != nil {
		t.Fatalf("seed failed rf1: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO unmatched_gateway_receipts (
			id, property_id, payment_intent_id, due_id, tenant_id, payment_id, provider, provider_order_id, provider_payment_id, cf_payment_id,
			amount_paise, currency, failure_reason, raw_payload, status
		) VALUES ($1, $2, $3, $4, $5, $6, 'cashfree', $7, $8, $8, 50000, 'INR', 'due_already_settled', '{}'::jsonb, 'held')`,
		receiptID, propID, intentID, dueID, tenantID, payID, orderID, cfPayID); err != nil {
		t.Fatalf("seed held receipt: %v", err)
	}

	ctxProp := requestscope.WithRole(requestscope.WithUserID(requestscope.WithPropertyID(ctx, propID), ownerID), string(domain.RoleOwner))
	scopedDB := postgres.NewScopedDB(pool)
	payRepo := postgres.NewPaymentRepo(scopedDB)
	h := &Handlers{
		Deps: Deps{
			Pool:               pool,
			AppPool:            pool,
			UnmatchedReceipts:  payRepo,
			GatewayPaymentRepo: payRepo,
			IntentStore:        postgres.NewPaymentIntentRepo(scopedDB),
			OnboardingSettings: postgres.NewOnboardingSettingsRepo(scopedDB),
			UserStore:          postgres.NewUserRepo(scopedDB),
			Auth:               &refundStepUpAuthService{validOTP: "123456"},
		},
	}

	callRefund := func(idemKey, reason string) *httptest.ResponseRecorder {
		gin.SetMode(gin.TestMode)
		body, _ := json.Marshal(map[string]any{
			"reason":          reason,
			"idempotency_key": idemKey,
			"step_up_auth":    map[string]any{"otp": "123456"},
		})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req := httptest.NewRequest(http.MethodPost, "/owner/payments/unapplied-receipts/"+receiptID.String()+"/refund", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		c.Request = req.WithContext(ctxProp)
		c.Params = gin.Params{{Key: "id", Value: receiptID.String()}}
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: ownerID, Role: domain.RoleOwner, PropertyID: &propID})
		h.OwnerRefundUnappliedReceipt(c)
		return w
	}

	// 1. Same key + DIFFERENT reason -> HTTP 409 with prepareRefundTx conflict message (no IDEMPOTENCY_CONFLICT code) & zero mutations.
	wDiff := callRefund(idem1, "different retry reason")
	if wDiff.Code != http.StatusConflict {
		t.Fatalf("same-key different-reason: got HTTP %d (body=%s), want 409", wDiff.Code, wDiff.Body.String())
	}
	var diffBody map[string]any
	if err := json.Unmarshal(wDiff.Body.Bytes(), &diffBody); err != nil {
		t.Fatalf("unmarshal diff body: %v", err)
	}
	if _, hasCode := diffBody["code"]; hasCode {
		t.Fatalf("expected no code field on prepareRefundTx conflict, got %+v", diffBody)
	}
	if !strings.Contains(fmt.Sprint(diffBody["error"]), "idempotency key conflict") {
		t.Fatalf("unexpected conflict error message: %+v", diffBody)
	}
	var st string
	var resRF *uuid.UUID
	var rfCnt, cmdCnt, outboxCnt int
	if err := pool.QueryRow(ctx, `SELECT status, resolution_refund_id FROM unmatched_gateway_receipts WHERE id = $1`, receiptID).Scan(&st, &resRF); err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM gateway_refunds WHERE property_id = $1`, propID).Scan(&rfCnt); err != nil {
		t.Fatalf("count refunds: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payment_commands WHERE property_id = $1`, propID).Scan(&cmdCnt); err != nil {
		t.Fatalf("count commands: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE property_id = $1`, propID).Scan(&outboxCnt); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if st != domain.ReceiptStatusHeld || resRF != nil || rfCnt != 1 || cmdCnt != 0 || outboxCnt != 0 {
		t.Fatalf("different-reason 409 mutated state: status=%q resRF=%v rf=%d cmd=%d outbox=%d", st, resRF, rfCnt, cmdCnt, outboxCnt)
	}

	// 2. Same key + SAME reason on failed refund -> HTTP 409 with code=IDEMPOTENCY_CONFLICT (P-4 contract preserved).
	wSame := callRefund(idem1, "original failure reason")
	if wSame.Code != http.StatusConflict {
		t.Fatalf("same-key same-reason: got HTTP %d (body=%s), want 409", wSame.Code, wSame.Body.String())
	}
	var sameBody map[string]any
	if err := json.Unmarshal(wSame.Body.Bytes(), &sameBody); err != nil || sameBody["code"] != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("expected code=IDEMPOTENCY_CONFLICT, got body=%s", wSame.Body.String())
	}

	// 3. New key after failed refund -> HTTP 202 reusing existing payment_id & single payment_mirror.
	wNew := callRefund(idem2, "new retry reason")
	if wNew.Code != http.StatusAccepted {
		t.Fatalf("new-key retry: got HTTP %d (body=%s), want 202", wNew.Code, wNew.Body.String())
	}
	var payCnt, mirrorCnt int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE property_id = $1`, propID).Scan(&payCnt); err != nil || payCnt != 1 {
		t.Fatalf("expected 1 reused payment, got %d (err=%v)", payCnt, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_outbox_events WHERE idempotency_key = $1`, "payment_mirror:"+payID.String()).Scan(&mirrorCnt); err != nil || mirrorCnt != 1 {
		t.Fatalf("expected 1 payment_mirror outbox event, got %d (err=%v)", mirrorCnt, err)
	}
}
