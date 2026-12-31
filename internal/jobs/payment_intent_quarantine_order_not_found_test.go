package jobs

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

func newOrderNotFoundErr() error {
	return &cashfree.APIError{
		StatusCode: http.StatusNotFound,
		Status:     "404 Not Found",
		Body:       `{"message":"order not found","code":"order_not_found"}`,
	}
}

func baseQuarantineItem(attemptCount int) domain.PaymentIntentQuarantine {
	dueID := uuid.New()
	return domain.PaymentIntentQuarantine{
		ID:              42,
		PaymentIntentID: uuid.New(),
		DueID:           dueID,
		DueIDs:          []uuid.UUID{dueID},
		PropertyID:      uuid.New(),
		ProviderOrderID: "order_test_404",
		AmountPaise:     10000,
		Status:          "pending",
		AttemptCount:    attemptCount,
	}
}

func TestQuarantineOrderNotFoundBoundedRetryAndTerminalPark(t *testing.T) {
	now := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)

	t.Run("retries within bounded window", func(t *testing.T) {
		store := &quarantineStoreStub{items: []domain.PaymentIntentQuarantine{baseQuarantineItem(0)}}
		gw := &quarantineGatewayStub{payments: []paymentLookup{{err: newOrderNotFoundErr()}}}
		job := &PaymentIntentQuarantineJob{Store: store, Gateway: gw, Settler: &quarantineSettlerStub{}, Now: func() time.Time { return now }}

		if err := job.Run(context.Background(), 10); err != nil {
			t.Fatalf("expected bounded order_not_found retry to return nil, got %v", err)
		}
		if len(store.attempts) != 1 {
			t.Fatalf("want 1 attempt, got %d", len(store.attempts))
		}
		got := store.attempts[0]
		if got.status != "pending" || got.providerStatus != "ORDER_NOT_FOUND" {
			t.Fatalf("got status=%q provider=%q, want pending / ORDER_NOT_FOUND", got.status, got.providerStatus)
		}
		if !got.next.After(now) {
			t.Fatalf("expected backoff next_check after now, got %v", got.next)
		}
	})

	t.Run("parks as order_not_found after retry budget exhausted", func(t *testing.T) {
		store := &quarantineStoreStub{items: []domain.PaymentIntentQuarantine{baseQuarantineItem(MaxOrderNotFoundAttempts - 1)}}
		gw := &quarantineGatewayStub{payments: []paymentLookup{{err: newOrderNotFoundErr()}}}
		job := &PaymentIntentQuarantineJob{Store: store, Gateway: gw, Settler: &quarantineSettlerStub{}, Now: func() time.Time { return now }}

		if err := job.Run(context.Background(), 10); err != nil {
			t.Fatalf("expected terminal park to return nil, got %v", err)
		}
		got := store.attempts[0]
		if got.status != QuarantineStatusOrderNotFound || got.providerStatus != "ORDER_NOT_FOUND" {
			t.Fatalf("got status=%q provider=%q, want %s / ORDER_NOT_FOUND", got.status, got.providerStatus, QuarantineStatusOrderNotFound)
		}
		if len(store.resolved) != 0 {
			t.Fatalf("must never auto-resolve order_not_found; resolved=%v", store.resolved)
		}
	})

	t.Run("generic 404 without order_not_found stays in needs_review retry path", func(t *testing.T) {
		store := &quarantineStoreStub{items: []domain.PaymentIntentQuarantine{baseQuarantineItem(MaxOrderNotFoundAttempts)}}
		gw := &quarantineGatewayStub{payments: []paymentLookup{{err: &cashfree.APIError{StatusCode: http.StatusNotFound, Body: `{"message":"not found"}`}}}}
		job := &PaymentIntentQuarantineJob{Store: store, Gateway: gw, Settler: &quarantineSettlerStub{}, Now: func() time.Time { return now }}

		if err := job.Run(context.Background(), 10); err == nil {
			t.Fatal("expected generic 404 to return error and remain in normal retry policy")
		}
		if store.attempts[0].status == QuarantineStatusOrderNotFound {
			t.Fatal("generic 404 must not transition to order_not_found")
		}
	})

	t.Run("transient 500 stays in retry path even after max attempts", func(t *testing.T) {
		store := &quarantineStoreStub{items: []domain.PaymentIntentQuarantine{baseQuarantineItem(MaxOrderNotFoundAttempts)}}
		gw := &quarantineGatewayStub{payments: []paymentLookup{{err: &cashfree.APIError{StatusCode: http.StatusInternalServerError, Body: `{"code":"internal_error"}`}}}}
		job := &PaymentIntentQuarantineJob{Store: store, Gateway: gw, Settler: &quarantineSettlerStub{}, Now: func() time.Time { return now }}

		if err := job.Run(context.Background(), 10); err == nil {
			t.Fatal("expected 500 to return error and remain retryable")
		}
		if store.attempts[0].status != "needs_review" {
			t.Fatalf("got status=%q, want needs_review", store.attempts[0].status)
		}
	})

	t.Run("recently created order recovers after earlier order_not_found", func(t *testing.T) {
		item := baseQuarantineItem(1)
		store := &quarantineStoreStub{items: []domain.PaymentIntentQuarantine{item}}
		gw := &quarantineGatewayStub{
			payments: []paymentLookup{{cfID: "cf_1", bank: "utr_1", amount: 10000, ok: true}},
			orders:   []*cashfree.OrderDetails{{OrderID: item.ProviderOrderID, OrderAmountPaise: 10000, OrderStatus: "PAID"}},
		}
		settler := &quarantineSettlerStub{}
		job := &PaymentIntentQuarantineJob{Store: store, Gateway: gw, Settler: settler, Now: func() time.Time { return now }}

		if err := job.Run(context.Background(), 10); err != nil {
			t.Fatalf("expected recovery run to succeed, got %v", err)
		}
		if settler.calls != 1 {
			t.Fatalf("expected 1 settlement call, got %d", settler.calls)
		}
		if store.attempts[0].status == QuarantineStatusOrderNotFound {
			t.Fatal("recovered order must not be parked as order_not_found")
		}
	})
}

// Keep unused import check honest.
var _ = payment.OutcomeSettled
