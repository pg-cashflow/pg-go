package jobs

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type p1cPollIntentStore struct {
	stale   []domain.PaymentIntent
	touched []uuid.UUID
}

func (s *p1cPollIntentStore) ListStaleCreated(_ context.Context, _ time.Time) ([]domain.PaymentIntent, error) {
	return s.stale, nil
}
func (s *p1cPollIntentStore) MarkPaid(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}
func (s *p1cPollIntentStore) Touch(_ context.Context, id uuid.UUID) error {
	s.touched = append(s.touched, id)
	return nil
}

type p1cPollClient struct {
	cfID   string
	amount int64
}

func (c *p1cPollClient) FetchSuccessfulPayment(_ context.Context, _ string) (string, string, int64, bool, error) {
	return c.cfID, "bank_ref_1", c.amount, true, nil
}

type p1cRefundClient struct {
	refund *cashfree.RefundDetails
}

func (c *p1cRefundClient) FetchRefundStatus(_ context.Context, _, _ string) (*cashfree.RefundDetails, error) {
	return c.refund, nil
}

type failingOrderSettler struct {
	err error
}

func (f *failingOrderSettler) SettleGatewayOrder(_ context.Context, _, _, _ string, _ int64, _ string, _ *domain.PaymentIntent, _ []byte) (payment.SettlementOutcome, error) {
	return "", f.err
}

func TestPhase1C_F_P1_19_SettleErrorDoesNotTouchIntentAndReturnsError(t *testing.T) {
	ctx := context.Background()
	intentID := uuid.New()
	store := &p1cPollIntentStore{
		stale: []domain.PaymentIntent{
			{
				ID:              intentID,
				PropertyID:      uuid.New(),
				ProviderOrderID: "ord_transient_1",
				AmountPaise:     50_000,
				Status:          domain.IntentCreated,
			},
		},
	}
	job := &CashfreePollJob{
		Intents:      store,
		Client:       &p1cPollClient{cfID: "cf_1", amount: 50_000},
		OrderSettler: &failingOrderSettler{err: errors.New("db connection reset")},
	}

	if err := job.Run(ctx); err != nil {
		t.Fatalf("unexpected Run error: %v", err)
	}
	if len(store.touched) != 0 {
		t.Fatalf("expected Intents.Touch NOT to be called after transient SettleGatewayOrder failure, got %v", store.touched)
	}
}

type failingRefundReconcilerStore struct {
	reconcileErr error
}

func (s *failingRefundReconcilerStore) ListStaleNonTerminalRefunds(_ context.Context, _ time.Time) ([]domain.GatewayRefund, error) {
	return nil, nil
}
func (s *failingRefundReconcilerStore) CreateOrUpdateRefund(_ context.Context, _ *domain.GatewayRefund) error {
	return nil
}
func (s *failingRefundReconcilerStore) ReconcileRefundTransition(_ context.Context, _ *domain.GatewayRefund, _ string) error {
	return s.reconcileErr
}

type p1cRefundLocker struct{}

func (p1cRefundLocker) TryLockRefundOperation(_ context.Context, _ uuid.UUID) (bool, func(), error) {
	return true, func() {}, nil
}

func TestPhase1C_F_P1_19_PollSingleRefundPropagatesReconcileError(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	refID := uuid.New()
	reconcileBoom := errors.New("tx deadlock")
	job := &CashfreePollJob{
		RefundClient: &p1cRefundClient{
			refund: &cashfree.RefundDetails{
				OrderID:      "ord_ref_1",
				RefundID:     refID.String(),
				CFRefundID:   "cf_ref_1",
				AmountPaise:  50_000,
				RefundStatus: "SUCCESS",
			},
		},
		Refunds:      &failingRefundReconcilerStore{reconcileErr: reconcileBoom},
		RefundLocker: p1cRefundLocker{},
	}

	refRef := refID.String()
	err := job.pollSingleRefund(ctx, now, domain.GatewayRefund{
		ID:              refID,
		RefundReference: &refRef,
		AmountPaise:     50_000,
		Status:          "initiated",
		RawPayload:      []byte(`{"order_id":"ord_ref_1"}`),
		CreatedAt:       now.Add(-5 * time.Minute),
	}, slog.Default())
	if !errors.Is(err, reconcileBoom) {
		t.Fatalf("expected pollSingleRefund to propagate reconcileErr (%v), got %v", reconcileBoom, err)
	}
}
