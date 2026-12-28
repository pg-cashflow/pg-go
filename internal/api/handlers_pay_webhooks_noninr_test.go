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
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestCashfreeWebhook_NonINRAndEmptyCurrency_DelegatesToOrderSettler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "whsec_noninr_delegate"

	intent := &domain.PaymentIntent{
		ID:              uuid.New(),
		PropertyID:      uuid.New(),
		ProviderOrderID: "ord_wh_noninr_1",
		AmountPaise:     50000,
		Status:          domain.IntentCreated,
	}

	cases := []struct {
		name     string
		currency string
	}{
		{"usd_currency", "USD"},
		{"empty_currency", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name+"_quarantined_returns_200", func(t *testing.T) {
			repo := newPhase3MockGatewayRepo()
			settler := &spyWebhookAmountMismatchSettler{returnOutcome: payment.OutcomeQuarantined}
			h := &Handlers{Deps: Deps{
				CashfreeSecret:      secret,
				GatewayPaymentRepo:  repo,
				OrderSettler:        settler,
				IntentStore:         &phase3MockIntentStore{intent: intent},
				WebhookToleranceSec: 300,
			}}
			r := gin.New()
			r.POST("/webhooks/cashfree", h.CashfreeWebhook)

			body := fmt.Sprintf(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":"ord_wh_noninr_1","order_currency":%q},"payment":{"cf_payment_id":77001,"payment_status":"SUCCESS","payment_amount":500.00,"payment_currency":%q}}}`, tc.currency, tc.currency)
			ts := fmt.Sprintf("%d", time.Now().Unix())
			sig := signTestHMAC(secret, ts+body)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
			req.Header.Set("x-webhook-timestamp", ts)
			req.Header.Set("x-webhook-signature", sig)
			req.Header.Set("x-idempotency-key", "idemp_noninr_"+tc.name)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("expected 200 OK, got %d body=%s", w.Code, w.Body.String())
			}
			if settler.calls != 1 {
				t.Fatalf("expected 1 SettleGatewayOrder call, got %d", settler.calls)
			}
			if settler.lastCurrency != tc.currency {
				t.Fatalf("expected currency %q forwarded, got %q", tc.currency, settler.lastCurrency)
			}
			if repo.unmatchedCount != 0 {
				t.Fatalf("expected 0 direct RecordUnmatchedReceipt calls, got %d", repo.unmatchedCount)
			}
			if len(repo.processedMap) != 0 {
				t.Fatalf("expected RecordProcessedEvent skipped on OutcomeQuarantined, got %+v", repo.processedMap)
			}
		})

		t.Run(tc.name+"_settler_error_returns_500", func(t *testing.T) {
			repo := newPhase3MockGatewayRepo()
			settler := &spyWebhookAmountMismatchSettler{returnErr: errors.New("quarantine db down")}
			h := &Handlers{Deps: Deps{
				CashfreeSecret:      secret,
				GatewayPaymentRepo:  repo,
				OrderSettler:        settler,
				IntentStore:         &phase3MockIntentStore{intent: intent},
				WebhookToleranceSec: 300,
			}}
			r := gin.New()
			r.POST("/webhooks/cashfree", h.CashfreeWebhook)

			body := fmt.Sprintf(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":"ord_wh_noninr_1","order_currency":%q},"payment":{"cf_payment_id":77002,"payment_status":"SUCCESS","payment_amount":500.00,"payment_currency":%q}}}`, tc.currency, tc.currency)
			ts := fmt.Sprintf("%d", time.Now().Unix())
			sig := signTestHMAC(secret, ts+body)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
			req.Header.Set("x-webhook-timestamp", ts)
			req.Header.Set("x-webhook-signature", sig)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusInternalServerError {
				t.Fatalf("expected 500 Internal Server Error, got %d body=%s", w.Code, w.Body.String())
			}
			if settler.calls != 1 {
				t.Fatalf("expected 1 SettleGatewayOrder call, got %d", settler.calls)
			}
		})
	}
}

func TestCashfreeWebhook_NonINRAndEmptyCurrency_LivePG(t *testing.T) {
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	cfg := testutil.LoadTestConfig(t, dbURL, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

	propID, tenantID, dueID, intentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	orderID := "ord_whni_" + uuid.NewString()[:8]
	base := time.Now().UnixNano() % 100000000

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

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'WHNI Prop', '12 WHNI Rd', $2, 'whni@upi', 'WHNI Owner', 'whni@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "WN"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'WHNI Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+1)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
	`, dueID, propID, tenantID, "WN"+dueID.String()[:6]); err != nil {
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

	gin.SetMode(gin.TestMode)
	const secret = "whsec_live_whni"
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

	post := func(cfID int64, currency string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":%q,"order_currency":%q},"payment":{"cf_payment_id":%d,"payment_status":"SUCCESS","payment_amount":1000.00,"payment_currency":%q}}}`, orderID, currency, cfID, currency)
		ts := fmt.Sprintf("%d", time.Now().Unix())
		sig := signTestHMAC(secret, ts+body)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	t.Run("usd_quarantines_atomically", func(t *testing.T) {
		cfID := int64(7000000 + base%999999)
		w := post(cfID, "USD")
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d body=%s", w.Code, w.Body.String())
		}
		var curr, reason, status string
		if err := pool.QueryRow(ctx, `
			SELECT currency, failure_reason, status
			FROM unmatched_gateway_receipts
			WHERE provider = 'cashfree' AND provider_payment_id = $1
		`, fmt.Sprintf("%d", cfID)).Scan(&curr, &reason, &status); err != nil {
			t.Fatalf("query USD receipt: %v", err)
		}
		if curr != "USD" || reason != "currency_mismatch" || status != "held" {
			t.Fatalf("got (%q, %q, %q), want (USD, currency_mismatch, held)", curr, reason, status)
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
		if evtStatus != "unmatched" || evtReason != "currency_mismatch" {
			t.Fatalf("webhook_events got (%q, %q), want (unmatched, currency_mismatch)", evtStatus, evtReason)
		}
	})

	t.Run("empty_currency_quarantines_as_unknown_currency_missing", func(t *testing.T) {
		cfID := int64(6000000 + base%999999)
		w := post(cfID, "")
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d body=%s", w.Code, w.Body.String())
		}
		var curr, reason, status string
		if err := pool.QueryRow(ctx, `
			SELECT currency, failure_reason, status
			FROM unmatched_gateway_receipts
			WHERE provider = 'cashfree' AND provider_payment_id = $1
		`, fmt.Sprintf("%d", cfID)).Scan(&curr, &reason, &status); err != nil {
			t.Fatalf("query UNKNOWN receipt: %v", err)
		}
		if curr != "UNKNOWN" || reason != "currency_missing" || status != "held" {
			t.Fatalf("got (%q, %q, %q), want (UNKNOWN, currency_missing, held)", curr, reason, status)
		}
	})

	t.Run("usd_escalates_prior_held_unknown_blocking_later_inr", func(t *testing.T) {
		cfID := int64(5000000 + base%999999)
		cfStr := fmt.Sprintf("%d", cfID)
		if w := post(cfID, ""); w.Code != http.StatusOK {
			t.Fatalf("initial empty-currency webhook got %d", w.Code)
		}
		if w := post(cfID, "USD"); w.Code != http.StatusOK {
			t.Fatalf("USD webhook got %d", w.Code)
		}
		var curr, reason string
		if err := pool.QueryRow(ctx, `
			SELECT currency, failure_reason
			FROM unmatched_gateway_receipts
			WHERE provider = 'cashfree' AND provider_payment_id = $1
		`, cfStr).Scan(&curr, &reason); err != nil {
			t.Fatalf("query escalated receipt: %v", err)
		}
		if curr != "USD" || reason != "currency_mismatch" {
			t.Fatalf("expected escalated (USD, currency_mismatch), got (%q, %q)", curr, reason)
		}
		if w := post(cfID, "INR"); w.Code != http.StatusOK {
			t.Fatalf("follow-up INR webhook got %d", w.Code)
		}
		var intentStatus string
		if err := pool.QueryRow(ctx, `SELECT status FROM payment_intents WHERE id = $1`, intentID).Scan(&intentStatus); err != nil {
			t.Fatalf("query payment_intent status: %v", err)
		}
		if intentStatus == string(domain.IntentPaid) {
			t.Fatalf("payment_intent MUST NOT auto-settle after USD escalation")
		}
	})
}
