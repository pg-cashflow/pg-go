package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type p2MockGatewayRepo struct {
	GatewayPaymentRepo
	paymentByCF    map[string]*domain.Payment
	refundByRef    map[string]*domain.GatewayRefund
	recordErr      error
	recordedReason []string
	webhookStatus  []string
}

func (m *p2MockGatewayRepo) GetByCFPaymentID(_ context.Context, cfID string) (*domain.Payment, error) {
	if p, ok := m.paymentByCF[cfID]; ok {
		return p, nil
	}
	return nil, pgx.ErrNoRows
}

func (m *p2MockGatewayRepo) GetRefundByReference(_ context.Context, ref string) (*domain.GatewayRefund, error) {
	if r, ok := m.refundByRef[ref]; ok {
		return r, nil
	}
	return nil, pgx.ErrNoRows
}

func (m *p2MockGatewayRepo) GetRefundByCFRefundID(_ context.Context, _ string) (*domain.GatewayRefund, error) {
	return nil, pgx.ErrNoRows
}

func (m *p2MockGatewayRepo) RecordUnmatchedReceipt(_ context.Context, _, _ string, _ *uuid.UUID, _ int64, failureReason string, _ []byte) error {
	m.recordedReason = append(m.recordedReason, failureReason)
	return m.recordErr
}

func (m *p2MockGatewayRepo) UpdateWebhookEventStatus(_ context.Context, _ uuid.UUID, status string, _ *string) error {
	m.webhookStatus = append(m.webhookStatus, status)
	return nil
}

func TestP2_RefundWebhook_QuarantinePersistenceFailureReturns500AndRecoversOnRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)

	payA := &domain.Payment{ID: uuid.New(), Amount: 100000}
	payB := &domain.Payment{ID: uuid.New(), Amount: 100000}

	cases := []struct {
		name       string
		wantReason string
		ref        cashfree.RefundWebhook
		setupRepo  func() *p2MockGatewayRepo
	}{
		{
			name:       "missing_required_identity_fields",
			wantReason: "missing_required_identity_fields",
			ref: cashfree.RefundWebhook{
				OrderID:      "",
				CFPaymentID:  "cf_pay_missing",
				RefundID:     "rf_missing_1",
				RefundAmount: 50000,
			},
			setupRepo: func() *p2MockGatewayRepo {
				return &p2MockGatewayRepo{}
			},
		},
		{
			name:       "refund_payment_mismatch",
			wantReason: "refund_payment_mismatch",
			ref: cashfree.RefundWebhook{
				OrderID:      "ord_mismatch_1",
				CFPaymentID:  "cf_pay_A",
				RefundID:     "rf_belongs_to_B",
				RefundAmount: 50000,
			},
			setupRepo: func() *p2MockGatewayRepo {
				return &p2MockGatewayRepo{
					paymentByCF: map[string]*domain.Payment{"cf_pay_A": payA},
					refundByRef: map[string]*domain.GatewayRefund{
						"rf_belongs_to_B": {ID: uuid.New(), PaymentID: payB.ID, AmountPaise: 50000},
					},
				}
			},
		},
		{
			name:       "refund_amount_mismatch",
			wantReason: "refund_amount_mismatch",
			ref: cashfree.RefundWebhook{
				OrderID:      "ord_amt_1",
				CFPaymentID:  "cf_pay_A",
				RefundID:     "rf_amt_1",
				RefundAmount: 75000,
			},
			setupRepo: func() *p2MockGatewayRepo {
				return &p2MockGatewayRepo{
					paymentByCF: map[string]*domain.Payment{"cf_pay_A": payA},
					refundByRef: map[string]*domain.GatewayRefund{
						"rf_amt_1": {ID: uuid.New(), PaymentID: payA.ID, AmountPaise: 50000},
					},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := tc.setupRepo()
			h := &Handlers{Deps: Deps{GatewayPaymentRepo: repo}}
			evt := &domain.WebhookEvent{ID: uuid.New(), RawPayload: []byte(`{"event":"REFUND"}`)}

			// 1. Transient DB write failure -> MUST return HTTP 500 and NOT mark webhook_events as "unmatched".
			repo.recordErr = errors.New("db transient error")
			w1 := httptest.NewRecorder()
			c1, _ := gin.CreateTestContext(w1)
			c1.Request = httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewReader(evt.RawPayload))
			h.handleRefundWebhook(c1, tc.ref, evt, "idem-1")

			if w1.Code != http.StatusInternalServerError {
				t.Fatalf("%s on DB error: got HTTP %d, want 500", tc.name, w1.Code)
			}
			if len(repo.webhookStatus) != 0 {
				t.Fatalf("%s on DB error: webhook_events must NOT be marked unmatched, got %v", tc.name, repo.webhookStatus)
			}

			// 2. Retry after transient failure succeeds -> MUST return HTTP 200 and mark "unmatched".
			repo.recordErr = nil
			w2 := httptest.NewRecorder()
			c2, _ := gin.CreateTestContext(w2)
			c2.Request = httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewReader(evt.RawPayload))
			h.handleRefundWebhook(c2, tc.ref, evt, "idem-1")

			if w2.Code != http.StatusOK {
				t.Fatalf("%s on retry success: got HTTP %d, want 200", tc.name, w2.Code)
			}
			if len(repo.recordedReason) < 2 || repo.recordedReason[1] != tc.wantReason {
				t.Fatalf("%s recorded reasons=%v, want %q", tc.name, repo.recordedReason, tc.wantReason)
			}
			if len(repo.webhookStatus) != 1 || repo.webhookStatus[0] != "unmatched" {
				t.Fatalf("%s webhook statuses=%v, want [unmatched]", tc.name, repo.webhookStatus)
			}

			// 3. Duplicate delivery after success remains idempotent -> HTTP 200.
			w3 := httptest.NewRecorder()
			c3, _ := gin.CreateTestContext(w3)
			c3.Request = httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewReader(evt.RawPayload))
			h.handleRefundWebhook(c3, tc.ref, evt, "idem-1")

			if w3.Code != http.StatusOK {
				t.Fatalf("%s on duplicate delivery: got HTTP %d, want 200", tc.name, w3.Code)
			}
		})
	}
}
