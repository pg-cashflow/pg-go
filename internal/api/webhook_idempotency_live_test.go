package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestLiveWebhookIdempotency_CrashBoundaries verifies all four crash/recovery boundaries
// end-to-end against a real PostgreSQL 17+ test database using CashfreeWebhook and
// OrderSettlementService (payments, allocations, ledger outbox, and PAYMENT_SETTLED).
func TestLiveWebhookIdempotency_CrashBoundaries(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres test in -short mode")
	}
	dsn := testutil.RequireDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dsn)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v), skipping live test", err)
		return
	}
	t.Cleanup(pool.Close)
	if err := testutil.ValidateLiveTestPool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	var propID, tenantID, dueID, intentID uuid.UUID
	propID = uuid.New()
	tenantID = uuid.New()
	dueID = uuid.New()
	intentID = uuid.New()
	orderID := "order_crash_" + uuid.New().String()[:12]
	dueCode := "C" + uuid.New().String()[:7]
	inviteCode := "CR" + uuid.New().String()[:6]
	tenantPhone := fmt.Sprintf("+9198%08d", time.Now().UnixNano()%100000000)
	cfPaymentID := fmt.Sprintf("99%d", time.Now().UnixNano()%1000000000)

	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, "DELETE FROM webhook_idempotency_claims WHERE provider = 'cashfree' AND idempotency_key LIKE $1", "crash_%_"+orderID)
		_, _ = pool.Exec(bg, "DELETE FROM processed_webhook_events WHERE provider = 'cashfree' AND provider_reference_id = $1", cfPaymentID)
		_, _ = pool.Exec(bg, "DELETE FROM ledger_outbox_events WHERE property_id = $1", propID)
		_, _ = pool.Exec(bg, "DELETE FROM payment_allocations WHERE due_id = $1", dueID)
		_, _ = pool.Exec(bg, "DELETE FROM payments WHERE property_id = $1", propID)
		_, _ = pool.Exec(bg, "DELETE FROM payment_intent_dues WHERE payment_intent_id = $1", intentID)
		_, _ = pool.Exec(bg, "DELETE FROM payment_intents WHERE id = $1", intentID)
		_, _ = pool.Exec(bg, "DELETE FROM webhook_events WHERE provider = 'cashfree' AND provider_reference_id = $1", cfPaymentID)
		_, _ = pool.Exec(bg, "DELETE FROM dues WHERE id = $1", dueID)
		_, _ = pool.Exec(bg, "DELETE FROM tenants WHERE id = $1", tenantID)
		_, _ = pool.Exec(bg, "DELETE FROM properties WHERE id = $1", propID)
	})

	// Seed minimal property -> tenant -> due -> intent fixture.
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Crash Test PG', '123 Test St', '+919999000001', 'crash@upi', 'Crash Owner', 'crash@example.com', $2)
	`, propID, inviteCode); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'Crash Tenant', $3, 100000, 5, 'active')
	`, tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, property_id, tenant_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, date_trunc('month', NOW())::date, (date_trunc('month', NOW()) + INTERVAL '1 month - 1 day')::date, NOW()::date, 'pending')
	`, dueID, dueCode, propID, tenantID); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')
	`, intentID, propID, dueID, orderID); err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intent_dues (payment_intent_id, due_id, amount_paise) VALUES ($1, $2, 100000)
	`, intentID, dueID); err != nil {
		t.Fatalf("seed intent due: %v", err)
	}

	payRepo := postgres.NewPaymentRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	ledgerOutbox := postgres.NewLedgerOutboxRepo(pool)
	idempRepo := postgres.NewWebhookIdempotencyRepo(pool)
	settler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
		Pool:               pool,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
		LedgerOutboxRepo:   ledgerOutbox,
		FinanceEnabled:     true,
	})

	const secret = "whsec_live_crash"
	h := &Handlers{Deps: Deps{
		Pool:                pool,
		CashfreeSecret:      secret,
		GatewayPaymentRepo:  payRepo,
		WebhookIdempotency:  idempRepo,
		OrderSettler:        settler,
		IntentStore:         intentRepo,
		WebhookToleranceSec: 300,
	}}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/webhooks/cashfree", h.CashfreeWebhook)

	body := fmt.Sprintf(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":"%s","order_currency":"INR"},"payment":{"cf_payment_id":%s,"payment_status":"SUCCESS","payment_amount":1000.00,"payment_currency":"INR"}}}`, orderID, cfPaymentID)
	bodyHash := webhookPayloadSHA256([]byte(body))
	ts := fmt.Sprintf("%d", time.Now().Unix())
	sig := signTestHMAC(secret, ts+body)

	assertSingleFinancialOutcome := func(label string) {
		t.Helper()
		var paymentsCnt, allocCnt, outboxCnt, settledEvtCnt int
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM payments WHERE property_id = $1 AND cf_payment_id = $2", propID, cfPaymentID).Scan(&paymentsCnt); err != nil {
			t.Fatalf("%s: count payments: %v", label, err)
		}
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM payment_allocations WHERE due_id = $1", dueID).Scan(&allocCnt); err != nil {
			t.Fatalf("%s: count allocations: %v", label, err)
		}
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM ledger_outbox_events WHERE property_id = $1", propID).Scan(&outboxCnt); err != nil {
			t.Fatalf("%s: count ledger_outbox_events: %v", label, err)
		}
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM processed_webhook_events WHERE provider = 'cashfree' AND event_type = 'PAYMENT_SETTLED' AND provider_reference_id = $1", cfPaymentID).Scan(&settledEvtCnt); err != nil {
			t.Fatalf("%s: count PAYMENT_SETTLED: %v", label, err)
		}
		if paymentsCnt != 1 || allocCnt != 1 || outboxCnt != 1 || settledEvtCnt != 1 {
			t.Fatalf("%s: invariant violated: payments=%d allocations=%d ledger_outbox=%d PAYMENT_SETTLED=%d", label, paymentsCnt, allocCnt, outboxCnt, settledEvtCnt)
		}
	}

	// Scenario 1: Crash after claiming, before settlement -> lease expires -> retry settles once.
	key1 := "crash_1_" + orderID
	c1, err := idempRepo.Claim(ctx, "cashfree", key1, bodyHash, 1*time.Millisecond)
	if err != nil || c1.State != postgres.WebhookClaimAcquired {
		t.Fatalf("scenario 1 claim: %+v %v", c1, err)
	}
	time.Sleep(15 * time.Millisecond)
	req1 := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
	req1.Header.Set("x-webhook-timestamp", ts)
	req1.Header.Set("x-webhook-signature", sig)
	req1.Header.Set("x-idempotency-header", key1)
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("scenario 1 retry: status=%d body=%s", w1.Code, w1.Body.String())
	}
	assertSingleFinancialOutcome("scenario 1")

	// Scenario 2: Settlement already committed, crash before claim completion -> retry recovers via PAYMENT_SETTLED.
	key2 := "crash_2_" + orderID
	c2, err := idempRepo.Claim(ctx, "cashfree", key2, bodyHash, 1*time.Millisecond)
	if err != nil || c2.State != postgres.WebhookClaimAcquired {
		t.Fatalf("scenario 2 claim: %+v %v", c2, err)
	}
	time.Sleep(15 * time.Millisecond)
	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
	req2.Header.Set("x-webhook-timestamp", ts)
	req2.Header.Set("x-webhook-signature", sig)
	req2.Header.Set("x-idempotency-header", key2)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("scenario 2 retry: status=%d body=%s", w2.Code, w2.Body.String())
	}
	assertSingleFinancialOutcome("scenario 2")

	// Scenario 3: Lease expires while stale worker still executes settlement -> financial invariant + ErrStaleWebhookClaim hold.
	key3 := "crash_3_" + orderID
	staleClaim, err := idempRepo.Claim(ctx, "cashfree", key3, bodyHash, 1*time.Millisecond)
	if err != nil || staleClaim.State != postgres.WebhookClaimAcquired {
		t.Fatalf("scenario 3 stale claim: %+v %v", staleClaim, err)
	}
	time.Sleep(15 * time.Millisecond)
	newClaim, err := idempRepo.Claim(ctx, "cashfree", key3, bodyHash, time.Minute)
	if err != nil || newClaim.State != postgres.WebhookClaimAcquired {
		t.Fatalf("scenario 3 takeover claim: %+v %v", newClaim, err)
	}
	intent, err := intentRepo.GetByOrderID(ctx, orderID)
	if err != nil {
		t.Fatalf("scenario 3 intent load: %v", err)
	}
	if _, err := settler.SettleGatewayOrder(ctx, orderID, cfPaymentID, "bank_ref_stale", 100000, "INR", intent, []byte(body)); err != nil {
		t.Fatalf("scenario 3 stale settlement attempt returned unexpected error: %v", err)
	}
	if err := idempRepo.Complete(ctx, "cashfree", key3, staleClaim.FenceToken, http.StatusOK); !errors.Is(err, postgres.ErrStaleWebhookClaim) {
		t.Fatalf("scenario 3 expected ErrStaleWebhookClaim, got %v", err)
	}
	if err := idempRepo.Complete(ctx, "cashfree", key3, newClaim.FenceToken, http.StatusOK); err != nil {
		t.Fatalf("scenario 3 active worker Complete: %v", err)
	}
	assertSingleFinancialOutcome("scenario 3")

	// Scenario 4: Duplicate after recovery -> 200; conflicting payload with same key -> 409 preserving claim.
	req4Dup := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
	req4Dup.Header.Set("x-webhook-timestamp", ts)
	req4Dup.Header.Set("x-webhook-signature", sig)
	req4Dup.Header.Set("x-idempotency-header", key3)
	w4Dup := httptest.NewRecorder()
	r.ServeHTTP(w4Dup, req4Dup)
	if w4Dup.Code != http.StatusOK {
		t.Fatalf("scenario 4 dup: status=%d", w4Dup.Code)
	}
	conflictBody := fmt.Sprintf(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":"%s","order_currency":"INR"},"payment":{"cf_payment_id":%s,"payment_status":"SUCCESS","payment_amount":2000.00,"payment_currency":"INR"}}}`, orderID, cfPaymentID)
	req4Conf := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(conflictBody))
	req4Conf.Header.Set("x-webhook-timestamp", ts)
	req4Conf.Header.Set("x-webhook-signature", signTestHMAC(secret, ts+conflictBody))
	req4Conf.Header.Set("x-idempotency-header", key3)
	w4Conf := httptest.NewRecorder()
	r.ServeHTTP(w4Conf, req4Conf)
	if w4Conf.Code != http.StatusConflict {
		t.Fatalf("scenario 4 conflict: expected 409, got %d body=%s", w4Conf.Code, w4Conf.Body.String())
	}
	assertSingleFinancialOutcome("scenario 4")
}
