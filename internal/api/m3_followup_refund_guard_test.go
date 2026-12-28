package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// M-3 follow-up #3: prepareRefundTx must reject (409) a payment already resolved as
// tenant advance credit, regardless of provider_payment_at (NULL or backfilled),
// before any refund/command/outbox rows are written.
func TestM3Followup_PrepareRefundTx_BlocksCreditedReceiptPayment(t *testing.T) {
	propID := uuid.New()
	tenantID := uuid.New()
	recentPT := time.Now().UTC().Add(-2 * time.Hour)

	for _, tc := range []struct {
		name string
		pt   *time.Time
	}{
		{"provider_payment_at NULL", nil},
		{"provider_payment_at backfilled", &recentPT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &domain.Payment{
				ID: uuid.New(), PropertyID: &propID, TenantID: tenantID,
				Amount: 150000, Provider: "cashfree", IsUnapplied: true, ProviderPaymentAt: tc.pt,
			}
			tx := &corrGuardFakeTx{payment: p, creditedReceipt: true}
			idem := "idem-credited-" + uuid.NewString()
			rf := &domain.GatewayRefund{ID: uuid.New(), PaymentID: p.ID, PropertyID: propID, AmountPaise: 50000, Reason: "Customer refund", Source: "owner", IdempotencyKey: &idem}
			err := prepareRefundTx(context.Background(), tx, propID, p, OwnerRefundRequest{AmountPaise: 50000, Reason: "Customer refund"}, rf)
			var vErr *refundValidationErr
			if !errors.As(err, &vErr) {
				t.Fatalf("expected *refundValidationErr, got %T: %v", err, err)
			}
			if vErr.status != http.StatusConflict || !strings.Contains(vErr.msg, "already credited") {
				t.Fatalf("got status=%d msg=%q, want 409 'already credited'", vErr.status, vErr.msg)
			}
			if tx.gatewayRefundInserts != 0 || tx.refundAllocationInserts != 0 || tx.paymentCommandInserts != 0 || tx.outboxEventInserts != 0 {
				t.Fatalf("expected zero inserts on rejection")
			}
		})
	}

	t.Run("ordinary payment without credited receipt is not blocked by this guard", func(t *testing.T) {
		dueID := uuid.New()
		p := &domain.Payment{
			ID: uuid.New(), PropertyID: &propID, DueID: dueID, TenantID: tenantID,
			Amount: 500000, Provider: "cashfree", ProviderPaymentAt: &recentPT,
		}
		tx := &corrGuardFakeTx{payment: p}
		idem := "idem-ok-" + uuid.NewString()
		rf := &domain.GatewayRefund{ID: uuid.New(), PaymentID: p.ID, PropertyID: propID, AmountPaise: 50000, Reason: "Customer refund", Source: "owner", IdempotencyKey: &idem}
		err := prepareRefundTx(context.Background(), tx, propID, p, OwnerRefundRequest{AmountPaise: 50000, Reason: "Customer refund"}, rf)
		var vErr *refundValidationErr
		if errors.As(err, &vErr) && strings.Contains(vErr.msg, "already credited") {
			t.Fatalf("ordinary payment wrongly blocked by credited-receipt guard: %v", err)
		}
	})
}
