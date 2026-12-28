package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type batch2PollIntentRepo struct {
	intents []domain.PaymentIntent
	touched int
}

func (r *batch2PollIntentRepo) ListStaleCreated(_ context.Context, _ time.Time) ([]domain.PaymentIntent, error) {
	return r.intents, nil
}
func (r *batch2PollIntentRepo) MarkPaid(_ context.Context, _ uuid.UUID, _ string) error { return nil }
func (r *batch2PollIntentRepo) Touch(_ context.Context, _ uuid.UUID) error {
	r.touched++
	return nil
}

type batch2PollFetcher struct {
	cfID   string
	amount int64
	ok     bool
	err    error
}

func (f *batch2PollFetcher) FetchSuccessfulPayment(_ context.Context, _ string) (string, string, int64, bool, error) {
	return f.cfID, "UTR123", f.amount, f.ok, f.err
}

type batch2PollSettler struct{}

func (s *batch2PollSettler) SettleGatewayOrder(_ context.Context, _, _, _ string, _ int64, _ string, _ *domain.PaymentIntent, _ []byte) (payment.SettlementOutcome, error) {
	return payment.OutcomeSettled, nil
}

type batch2UnmatchedCall struct {
	orderID     string
	cfPaymentID string
	amountPaise int64
	reason      string
}

type batch2UnmatchedRecorder struct {
	payment.GatewayPaymentRepository
	calls []batch2UnmatchedCall
}

func (r *batch2UnmatchedRecorder) RecordUnmatchedReceipt(_ context.Context, orderID, cfPaymentID string, _ *uuid.UUID, amountPaise int64, reason string, _ []byte) error {
	r.calls = append(r.calls, batch2UnmatchedCall{
		orderID:     orderID,
		cfPaymentID: cfPaymentID,
		amountPaise: amountPaise,
		reason:      reason,
	})
	return nil
}

func TestBatch2_C402_C403_PollerRecordsUnmatchedOnMismatchAndMultiCapture(t *testing.T) {
	intent := domain.PaymentIntent{
		ID:              uuid.New(),
		ProviderOrderID: "ord_mismatch_1",
		AmountPaise:     100000,
		Status:          domain.IntentCreated,
	}

	t.Run("C4-02 amount mismatch delegates to OrderSettler and persists unmatched receipt", func(t *testing.T) {
		rec := &batch2UnmatchedRecorder{}
		settler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
			GatewayPaymentRepo: rec,
		})
		job := &CashfreePollJob{
			Intents:           &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}},
			Client:            &batch2PollFetcher{cfID: "cf_1", amount: 50000, ok: true},
			OrderSettler:      settler,
			UnmatchedReceipts: rec,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if len(rec.calls) != 1 || rec.calls[0].reason != "amount_mismatch" || rec.calls[0].amountPaise != 50000 {
			t.Fatalf("C4-02: expected 1 unmatched receipt for amount mismatch, got %+v", rec.calls)
		}
	})

	t.Run("C4-03 multi-capture error delegates to QuarantineUnmatchedCapture and persists individual unmatched receipts", func(t *testing.T) {
		rec := &batch2UnmatchedRecorder{}
		settler := payment.NewOrderSettlementService(payment.OrderSettlementConfig{
			GatewayPaymentRepo: rec,
		})
		multiErr := &cashfree.AmbiguousMultiCaptureError{
			OrderID: intent.ProviderOrderID,
			Captures: []cashfree.PaymentAttempt{
				{CFPaymentID: "cf_cap_1", PaymentStatus: "SUCCESS", AmountPaise: 100000, Currency: "INR"},
				{CFPaymentID: "cf_cap_2", PaymentStatus: "SUCCESS", AmountPaise: 100000, Currency: "INR"},
			},
		}
		job := &CashfreePollJob{
			Intents:           &batch2PollIntentRepo{intents: []domain.PaymentIntent{intent}},
			Client:            &batch2PollFetcher{err: multiErr},
			OrderSettler:      settler,
			UnmatchedReceipts: rec,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if len(rec.calls) != 2 || rec.calls[0].cfPaymentID != "cf_cap_1" || rec.calls[1].cfPaymentID != "cf_cap_2" || rec.calls[0].reason != "duplicate_payment" {
			t.Fatalf("C4-03: expected 2 individual unmatched receipts for multi-capture, got %+v", rec.calls)
		}
	})
}
