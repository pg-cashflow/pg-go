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
)

type spyWebhookAmountMismatchSettler struct {
	calls         int
	lastOrderID   string
	lastCFID      string
	lastAmount    int64
	lastCurrency  string
	returnOutcome payment.SettlementOutcome
	returnErr     error
}

func (s *spyWebhookAmountMismatchSettler) SettleGatewayOrder(
	_ context.Context,
	orderID, cfPaymentID, _ string,
	amountPaise int64,
	paymentCurrency string,
	_ *domain.PaymentIntent,
	_ []byte,
) (payment.SettlementOutcome, error) {
	s.calls++
	s.lastOrderID = orderID
	s.lastCFID = cfPaymentID
	s.lastAmount = amountPaise
	s.lastCurrency = paymentCurrency
	return s.returnOutcome, s.returnErr
}

func TestCashfreeWebhook_AmountMismatch_DelegatesToOrderSettler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "whsec_mm_delegate"

	intent := &domain.PaymentIntent{
		ID:              uuid.New(),
		PropertyID:      uuid.New(),
		ProviderOrderID: "ord_wh_mm_1",
		AmountPaise:     50000,
		Status:          domain.IntentCreated,
	}
	body := `{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":"ord_wh_mm_1","order_currency":"INR"},"payment":{"cf_payment_id":99001,"payment_status":"SUCCESS","payment_amount":400.00,"payment_currency":"INR"}}}`

	t.Run("quarantined_returns_200_without_direct_record_or_idempotency", func(t *testing.T) {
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

		ts := fmt.Sprintf("%d", time.Now().Unix())
		sig := signTestHMAC(secret, ts+body)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		req.Header.Set("x-idempotency-key", "idemp_wh_mm_1")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d body=%s", w.Code, w.Body.String())
		}
		if settler.calls != 1 {
			t.Fatalf("expected 1 SettleGatewayOrder call, got %d", settler.calls)
		}
		if settler.lastOrderID != "ord_wh_mm_1" || settler.lastCFID != "99001" || settler.lastAmount != 40000 || settler.lastCurrency != "INR" {
			t.Fatalf("unexpected SettleGatewayOrder args: %+v", settler)
		}
		if repo.unmatchedCount != 0 {
			t.Fatalf("expected 0 direct RecordUnmatchedReceipt calls, got %d", repo.unmatchedCount)
		}
	})

	t.Run("settler_error_returns_500_for_retry", func(t *testing.T) {
		repo := newPhase3MockGatewayRepo()
		settler := &spyWebhookAmountMismatchSettler{returnErr: errors.New("lock timeout")}
		h := &Handlers{Deps: Deps{
			CashfreeSecret:      secret,
			GatewayPaymentRepo:  repo,
			OrderSettler:        settler,
			IntentStore:         &phase3MockIntentStore{intent: intent},
			WebhookToleranceSec: 300,
		}}
		r := gin.New()
		r.POST("/webhooks/cashfree", h.CashfreeWebhook)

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
		if repo.unmatchedCount != 0 {
			t.Fatalf("expected 0 direct RecordUnmatchedReceipt calls, got %d", repo.unmatchedCount)
		}
	})
}
