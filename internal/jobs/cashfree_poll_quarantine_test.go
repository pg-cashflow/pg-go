package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type spyQuarantineSettler struct {
	settleCalls     int
	lastSettleCurr  string
	lastSettleCFID  string
	settleErr       error
	quarantineCalls []struct {
		cfID     string
		amount   int64
		currency string
	}
	quarantineErrAt int // 1-indexed; 0 means no error
}

func (s *spyQuarantineSettler) SettleGatewayOrder(
	_ context.Context,
	_, cfPaymentID, _ string,
	_ int64,
	paymentCurrency string,
	_ *domain.PaymentIntent,
	_ []byte,
) (payment.SettlementOutcome, error) {
	s.settleCalls++
	s.lastSettleCFID = cfPaymentID
	s.lastSettleCurr = paymentCurrency
	if s.settleErr != nil {
		return "", s.settleErr
	}
	return payment.OutcomeQuarantined, nil
}

func (s *spyQuarantineSettler) QuarantineUnmatchedCapture(
	_ context.Context,
	_, cfPaymentID string,
	amountPaise int64,
	paymentCurrency string,
	_ *domain.PaymentIntent,
	_ []byte,
) (payment.SettlementOutcome, error) {
	s.quarantineCalls = append(s.quarantineCalls, struct {
		cfID     string
		amount   int64
		currency string
	}{cfID: cfPaymentID, amount: amountPaise, currency: paymentCurrency})
	if s.quarantineErrAt > 0 && len(s.quarantineCalls) == s.quarantineErrAt {
		return "", errors.New("quarantine db failure")
	}
	return payment.OutcomeQuarantined, nil
}

func TestCashfreePoll_NonINRCurrencyError_DelegatesToOrderSettler(t *testing.T) {
	intent := domain.PaymentIntent{
		ID:              uuid.New(),
		PropertyID:      uuid.New(),
		ProviderOrderID: "ord_poll_noninr_1",
		AmountPaise:     100000,
		Status:          domain.IntentCreated,
	}

	for _, tc := range []struct {
		name string
		curr string
	}{
		{"usd", "USD"},
		{"empty", ""},
	} {
		t.Run(tc.name+"_delegates_without_direct_record", func(t *testing.T) {
			intents := &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}}
			rec := &batch2UnmatchedRecorder{}
			settler := &spyQuarantineSettler{}
			job := &CashfreePollJob{
				Intents: intents,
				Client: &batch2PollFetcher{err: &cashfree.NonINRCurrencyError{
					OrderID:     intent.ProviderOrderID,
					CFPaymentID: "cf_ni_" + tc.name,
					AmountPaise: 77700,
					Currency:    tc.curr,
				}},
				OrderSettler:      settler,
				UnmatchedReceipts: rec,
			}
			if err := job.Run(context.Background()); err != nil {
				t.Fatalf("Run error: %v", err)
			}
			if settler.settleCalls != 1 || settler.lastSettleCurr != tc.curr {
				t.Fatalf("expected 1 SettleGatewayOrder call with currency=%q, got calls=%d curr=%q", tc.curr, settler.settleCalls, settler.lastSettleCurr)
			}
			if len(rec.calls) != 0 {
				t.Fatalf("expected 0 direct RecordUnmatchedReceipt calls, got %+v", rec.calls)
			}
			if intents.touched != 1 {
				t.Fatalf("expected intent touched once after durable non-INR quarantine, got %d", intents.touched)
			}
		})

		t.Run(tc.name+"_error_skips_touch", func(t *testing.T) {
			intents := &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}}
			settler := &spyQuarantineSettler{settleErr: errors.New("lock timeout")}
			job := &CashfreePollJob{
				Intents: intents,
				Client: &batch2PollFetcher{err: &cashfree.NonINRCurrencyError{
					OrderID:     intent.ProviderOrderID,
					CFPaymentID: "cf_ni_err_" + tc.name,
					AmountPaise: 77700,
					Currency:    tc.curr,
				}},
				OrderSettler: settler,
			}
			if err := job.Run(context.Background()); err != nil {
				t.Fatalf("Run error: %v", err)
			}
			if intents.touched != 0 {
				t.Fatalf("expected intent NOT touched on error, got %d", intents.touched)
			}
		})
	}
}

func TestCashfreePoll_AmbiguousMultiCaptureError_UsesQuarantineHelper(t *testing.T) {
	intent := domain.PaymentIntent{
		ID:              uuid.New(),
		PropertyID:      uuid.New(),
		ProviderOrderID: "ord_poll_multi_1",
		AmountPaise:     100000,
		Status:          domain.IntentCreated,
	}
	multiErr := &cashfree.AmbiguousMultiCaptureError{
		OrderID: intent.ProviderOrderID,
		Captures: []cashfree.PaymentAttempt{
			{CFPaymentID: "cf_m_1", PaymentStatus: "SUCCESS", AmountPaise: 100000, Currency: "INR"},
			{CFPaymentID: "cf_m_2", PaymentStatus: "SUCCESS", AmountPaise: 95000, Currency: "INR"},
		},
	}

	t.Run("all_persisted_touches_intent_and_never_calls_SettleGatewayOrder", func(t *testing.T) {
		intents := &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}}
		rec := &batch2UnmatchedRecorder{}
		settler := &spyQuarantineSettler{}
		job := &CashfreePollJob{
			Intents:           intents,
			Client:            &batch2PollFetcher{err: multiErr},
			OrderSettler:      settler,
			UnmatchedReceipts: rec,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if settler.settleCalls != 0 {
			t.Fatalf("MUST NOT call SettleGatewayOrder on AmbiguousMultiCaptureError, got %d", settler.settleCalls)
		}
		if len(settler.quarantineCalls) != 2 {
			t.Fatalf("expected 2 QuarantineUnmatchedCapture calls, got %d", len(settler.quarantineCalls))
		}
		if len(rec.calls) != 0 {
			t.Fatalf("expected 0 direct RecordUnmatchedReceipt calls, got %+v", rec.calls)
		}
		if intents.touched != 1 {
			t.Fatalf("expected intent touched once after all captures persisted, got %d", intents.touched)
		}
	})

	t.Run("partial_failure_skips_touch_for_retry", func(t *testing.T) {
		intents := &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}}
		settler := &spyQuarantineSettler{quarantineErrAt: 2}
		job := &CashfreePollJob{
			Intents:      intents,
			Client:       &batch2PollFetcher{err: multiErr},
			OrderSettler: settler,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if settler.settleCalls != 0 {
			t.Fatalf("MUST NOT call SettleGatewayOrder, got %d", settler.settleCalls)
		}
		if len(settler.quarantineCalls) != 2 {
			t.Fatalf("expected both captures attempted, got %d", len(settler.quarantineCalls))
		}
		if intents.touched != 0 {
			t.Fatalf("expected intent NOT touched when a capture fails to persist, got %d", intents.touched)
		}
	})
}
