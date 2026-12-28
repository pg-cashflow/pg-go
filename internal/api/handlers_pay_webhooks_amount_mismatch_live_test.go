package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestCashfreeWebhook_AmountMismatch_LivePG(t *testing.T) {
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	cfg := testutil.LoadTestConfig(t, dbURL, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v)", err)
	}
	defer pool.Close()

	var pgVersion string
	if err := pool.QueryRow(ctx, `SHOW server_version`).Scan(&pgVersion); err != nil {
		t.Fatalf("SHOW server_version: %v", err)
	}
	t.Logf("live test target PostgreSQL version: %s", pgVersion)

	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	orderID := "ord_whmm_" + uuid.NewString()[:8]
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'WHMM Prop', '12 WHMM Rd', $2, 'whmm@upi', 'WHMM Owner', 'whmm@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "WM"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'WHMM Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+1)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
	`, dueID, propID, tenantID, "WM"+dueID.String()[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'created')
	`, intentID, propID, dueID, orderID); err != nil {
		t.Fatalf("seed payment_intent: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intent_dues (payment_intent_id, due_id, amount_paise)
		VALUES ($1, $2, 100000)
	`, intentID, dueID); err != nil {
		t.Fatalf("seed payment_intent_dues: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM webhook_events WHERE raw_payload::text LIKE '%' || $1 || '%'`, orderID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM unmatched_gateway_receipts WHERE provider_order_id = $1`, orderID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intent_dues WHERE payment_intent_id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	gin.SetMode(gin.TestMode)
	const secret = "whsec_live_whmm"
	payRepo := postgres.NewPaymentRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	settler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
		Pool:               pool,
		TxRole:             postgres.DBRoleMaint,
		GatewayPaymentRepo: payRepo,
		IntentStore:        intentRepo,
	})
	h := &Handlers{Deps: Deps{
		Pool:                pool,
		CashfreeSecret:      secret,
		GatewayPaymentRepo:  payRepo,
		IntentStore:         intentRepo,
		OrderSettler:        settler,
		WebhookToleranceSec: 300,
	}}
	r := gin.New()
	r.POST("/webhooks/cashfree", h.CashfreeWebhook)

	post := func(cfID int64, amountRupees string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":%q,"order_currency":"INR"},"payment":{"cf_payment_id":%d,"payment_status":"SUCCESS","payment_amount":%s,"payment_currency":"INR"}}}`, orderID, cfID, amountRupees)
		ts := fmt.Sprintf("%d", time.Now().Unix())
		sig := signTestHMAC(secret, ts+body)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	t.Run("genuine_amount_mismatch_quarantines_and_updates_webhook_event_atomically", func(t *testing.T) {
		cfID := int64(9000000 + base%999999)
		w := post(cfID, "500.00")
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d body=%s", w.Code, w.Body.String())
		}
		var count int
		var reason string
		var amt int64
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(MAX(failure_reason), ''), COALESCE(MAX(amount_paise), 0)
			FROM unmatched_gateway_receipts
			WHERE provider_order_id = $1 AND provider_payment_id = $2
		`, orderID, fmt.Sprintf("%d", cfID)).Scan(&count, &reason, &amt); err != nil {
			t.Fatalf("query unmatched receipt: %v", err)
		}
		if count != 1 || reason != "amount_mismatch" || amt != 50000 {
			t.Fatalf("unexpected receipt state: count=%d reason=%q amt=%d", count, reason, amt)
		}
		var evtStatus, evtReason string
		if err := pool.QueryRow(ctx, `
			SELECT processing_status, COALESCE(error_message, '')
			FROM webhook_events
			WHERE raw_payload::text LIKE '%' || $1 || '%'
			ORDER BY received_at DESC LIMIT 1
		`, orderID).Scan(&evtStatus, &evtReason); err != nil {
			t.Fatalf("query webhook_events: %v", err)
		}
		if evtStatus != "unmatched" || evtReason != "amount_mismatch" {
			t.Fatalf("unexpected webhook_events state: status=%q reason=%q", evtStatus, evtReason)
		}
	})

	t.Run("escalates_prior_held_unknown_receipt_blocking_later_inr_autosettle", func(t *testing.T) {
		cfID := int64(8000000 + base%999999)
		cfStr := fmt.Sprintf("%d", cfID)
		if _, err := pool.Exec(ctx, `
			INSERT INTO unmatched_gateway_receipts (
				property_id, tenant_id, due_id, provider, provider_order_id, provider_payment_id, cf_payment_id, payment_intent_id,
				amount_paise, currency, failure_reason, status, raw_payload
			) VALUES ($1, $2, $3, 'cashfree', $4, $5, $5, $6, 100000, 'UNKNOWN', 'currency_missing', 'held', '{}'::jsonb)
		`, propID, tenantID, dueID, orderID, cfStr, intentID); err != nil {
			t.Fatalf("seed prior held UNKNOWN receipt: %v", err)
		}

		// Deliver mismatched INR webhook (500.00 != 1000.00) -> must escalate prior row under cf_unmatched lock.
		w := post(cfID, "500.00")
		if w.Code != http.StatusOK {
			t.Fatalf("mismatch webhook expected 200 OK, got %d body=%s", w.Code, w.Body.String())
		}
		var reason string
		if err := pool.QueryRow(ctx, `
			SELECT failure_reason FROM unmatched_gateway_receipts
			WHERE provider = 'cashfree' AND provider_payment_id = $1
		`, cfStr).Scan(&reason); err != nil {
			t.Fatalf("query prior receipt after mismatch: %v", err)
		}
		if reason == "currency_missing" {
			t.Fatalf("expected prior held UNKNOWN/currency_missing receipt to be escalated, still %q", reason)
		}

		// Subsequent matching INR webhook must NOT auto-settle over the escalated receipt.
		w2 := post(cfID, "1000.00")
		if w2.Code != http.StatusOK {
			t.Fatalf("follow-up INR webhook expected 200 OK, got %d body=%s", w2.Code, w2.Body.String())
		}
		var intentStatus string
		if err := pool.QueryRow(ctx, `SELECT status FROM payment_intents WHERE id = $1`, intentID).Scan(&intentStatus); err != nil {
			t.Fatalf("query payment_intent status: %v", err)
		}
		if intentStatus == string(domain.IntentPaid) {
			t.Fatalf("expected payment_intent NOT to auto-settle after escalated amount_mismatch conflict")
		}
	})
}
