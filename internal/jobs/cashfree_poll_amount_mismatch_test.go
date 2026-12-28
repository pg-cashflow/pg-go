package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type spyAmountMismatchSettler struct {
	calls          int
	lastOrderID    string
	lastCFID       string
	lastAmount     int64
	lastCurrency   string
	returnOutcome  payment.SettlementOutcome
	returnErr      error
}

func (s *spyAmountMismatchSettler) SettleGatewayOrder(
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

func TestCashfreePoll_AmountMismatch_DelegatesToOrderSettler(t *testing.T) {
	intent := domain.PaymentIntent{
		ID:              uuid.New(),
		PropertyID:      uuid.New(),
		ProviderOrderID: "ord_mm_delegate_1",
		AmountPaise:     100000,
		Status:          domain.IntentCreated,
	}

	t.Run("success_delegates_without_direct_record_and_touches_intent", func(t *testing.T) {
		intents := &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}}
		rec := &batch2UnmatchedRecorder{}
		settler := &spyAmountMismatchSettler{returnOutcome: payment.OutcomeQuarantined}
		job := &CashfreePollJob{
			Intents:           intents,
			Client:            &batch2PollFetcher{cfID: "cf_mm_1", amount: 50000, ok: true},
			OrderSettler:      settler,
			UnmatchedReceipts: rec,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if settler.calls != 1 {
			t.Fatalf("expected 1 SettleGatewayOrder call, got %d", settler.calls)
		}
		if settler.lastOrderID != intent.ProviderOrderID || settler.lastCFID != "cf_mm_1" || settler.lastAmount != 50000 || settler.lastCurrency != "INR" {
			t.Fatalf("unexpected SettleGatewayOrder args: %+v", settler)
		}
		if len(rec.calls) != 0 {
			t.Fatalf("expected 0 direct RecordUnmatchedReceipt calls, got %+v", rec.calls)
		}
		if intents.touched != 1 {
			t.Fatalf("expected intent touched once after persisted quarantine, got %d", intents.touched)
		}
	})

	t.Run("error_fails_closed_without_touching_intent", func(t *testing.T) {
		intents := &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}}
		rec := &batch2UnmatchedRecorder{}
		settler := &spyAmountMismatchSettler{returnErr: errors.New("db unavailable")}
		job := &CashfreePollJob{
			Intents:           intents,
			Client:            &batch2PollFetcher{cfID: "cf_mm_2", amount: 50000, ok: true},
			OrderSettler:      settler,
			UnmatchedReceipts: rec,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if settler.calls != 1 {
			t.Fatalf("expected 1 SettleGatewayOrder call, got %d", settler.calls)
		}
		if len(rec.calls) != 0 {
			t.Fatalf("expected 0 direct RecordUnmatchedReceipt calls, got %+v", rec.calls)
		}
		if intents.touched != 0 {
			t.Fatalf("expected intent NOT touched when SettleGatewayOrder fails, got %d", intents.touched)
		}
	})
}

var _ = time.Second
