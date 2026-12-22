package payment

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubUnmatchedErrRepo struct {
	GatewayPaymentRepository
	err error
}

func (s stubUnmatchedErrRepo) RecordUnmatchedReceipt(context.Context, string, string, *uuid.UUID, int64, string, []byte) error {
	return s.err
}

func TestSettleGatewayOrder_RejectsZeroIntentAmountAndPropagatesUnmatchedErr(t *testing.T) {
	t.Run("fails closed when intent amount is zero", func(t *testing.T) {
		svc := NewOrderSettlementService(OrderSettlementConfig{})
		intent := &domain.PaymentIntent{ID: uuid.New(), AmountPaise: 0}
		_, err := svc.SettleGatewayOrder(context.Background(), "ord_zero", "cf_1", "upi", 10000, "INR", intent, nil)
		if err == nil || !strings.Contains(err.Error(), "invalid payment intent amount") {
			t.Fatalf("expected invalid payment intent amount error, got: %v", err)
		}
	})

	t.Run("propagates RecordUnmatchedReceipt error on amount mismatch", func(t *testing.T) {
		boom := errors.New("db write failed")
		svc := NewOrderSettlementService(OrderSettlementConfig{
			GatewayPaymentRepo: stubUnmatchedErrRepo{err: boom},
		})
		intent := &domain.PaymentIntent{ID: uuid.New(), AmountPaise: 50000}
		_, err := svc.SettleGatewayOrder(context.Background(), "ord_mis", "cf_2", "upi", 40000, "INR", intent, nil)
		if !errors.Is(err, boom) {
			t.Fatalf("expected wrapped unmatched receipt error %v, got: %v", boom, err)
		}
	})
}
