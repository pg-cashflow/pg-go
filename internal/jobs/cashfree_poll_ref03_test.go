package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type ref03Locker struct{}

func (ref03Locker) TryLockRefundOperation(context.Context, uuid.UUID) (bool, func(), error) {
	return true, func() {}, nil
}

type ref03RefundClient struct {
	gotOrderID  string
	gotRefundID string
}

func (c *ref03RefundClient) FetchRefundStatus(_ context.Context, orderID, refundID string) (*cashfree.RefundDetails, error) {
	c.gotOrderID = orderID
	c.gotRefundID = refundID
	return &cashfree.RefundDetails{
		CFRefundID:   "cf_ref_auto_1",
		RefundID:     refundID,
		OrderID:      orderID,
		RefundStatus: "PENDING",
	}, nil
}

type ref03ResolverRepo struct {
	err error
}

func (r ref03ResolverRepo) ListStaleNonTerminalRefunds(context.Context, time.Time) ([]domain.GatewayRefund, error) {
	return nil, nil
}
func (r ref03ResolverRepo) CreateOrUpdateRefund(context.Context, *domain.GatewayRefund) error {
	return nil
}
func (r ref03ResolverRepo) GetPaymentOrderID(context.Context, uuid.UUID) (string, error) {
	return "", r.err
}

func TestREF03_PollSingleRefund_AutoRefundOrderIDAndResolverErrorLogging(t *testing.T) {
	t.Run("extracts order_id from data.auto_refund.order_id", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))
		refundRef := "ref_auto_001"
		client := &ref03RefundClient{}
		job := &CashfreePollJob{
			Refunds:      ref03ResolverRepo{},
			RefundClient: client,
			RefundLocker: ref03Locker{},
		}

		err := job.pollSingleRefund(context.Background(), time.Now().UTC(), domain.GatewayRefund{
			ID:              uuid.New(),
			PaymentID:       uuid.New(),
			RefundReference: &refundRef,
			Status:          domain.RefundStatusInitiated,
			Source:          "cashfree_auto",
			RawPayload:      []byte(`{"type":"AUTO_REFUND_STATUS_WEBHOOK","data":{"auto_refund":{"order_id":"order_auto_123","refund_id":"ref_auto_001","refund_status":"PENDING"}}}`),
			CreatedAt:       time.Now().UTC().Add(-10 * time.Minute),
		}, logger)
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if client.gotOrderID != "order_auto_123" {
			t.Fatalf("expected FetchRefundStatus orderID=order_auto_123, got %q (logs: %s)", client.gotOrderID, buf.String())
		}
		if client.gotRefundID != refundRef {
			t.Fatalf("expected FetchRefundStatus refundID=%q, got %q", refundRef, client.gotRefundID)
		}
	})

	t.Run("logs and returns wrapped GetPaymentOrderID error with actual status", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))
		refundRef := "ref_missing_oid_002"
		client := &ref03RefundClient{}
		resolverErr := errors.New("permission denied for table payment_intents")
		job := &CashfreePollJob{
			Refunds:      ref03ResolverRepo{err: resolverErr},
			RefundClient: client,
			RefundLocker: ref03Locker{},
		}

		err := job.pollSingleRefund(context.Background(), time.Now().UTC(), domain.GatewayRefund{
			ID:              uuid.New(),
			PaymentID:       uuid.New(),
			RefundReference: &refundRef,
			Status:          domain.RefundStatusPending,
			Source:          "system",
			RawPayload:      []byte(`{"type":"REFUND_STATUS_WEBHOOK","data":{"refund":{}}}`),
			CreatedAt:       time.Now().UTC().Add(-10 * time.Minute),
		}, logger)
		if !errors.Is(err, resolverErr) {
			t.Fatalf("expected wrapped resolver error, got %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "permission denied for table payment_intents") {
			t.Fatalf("expected resolver error details in structured log, got: %s", out)
		}
		if !strings.Contains(out, "status=pending") {
			t.Fatalf("expected actual status=pending in log, got: %s", out)
		}
		if strings.Contains(out, "leaving initiated") {
			t.Fatalf("log must not hardcode 'leaving initiated' for pending refund, got: %s", out)
		}
		if client.gotOrderID != "" {
			t.Fatalf("expected FetchRefundStatus not to be called, got orderID=%q", client.gotOrderID)
		}
	})

	t.Run("whitespace and empty data.refund fall through to trimmed data.auto_refund.order_id", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))
		refundRef := "ref_auto_fallback_003"
		client := &ref03RefundClient{}
		job := &CashfreePollJob{
			Refunds:      ref03ResolverRepo{},
			RefundClient: client,
			RefundLocker: ref03Locker{},
		}

		err := job.pollSingleRefund(context.Background(), time.Now().UTC(), domain.GatewayRefund{
			ID:              uuid.New(),
			PaymentID:       uuid.New(),
			RefundReference: &refundRef,
			Status:          domain.RefundStatusInitiated,
			Source:          "cashfree_auto",
			RawPayload:      []byte(`{"order_id":"   ","data":{"refund":{"order_id":""},"auto_refund":{"order_id":"  order_auto_trimmed  "}}}`),
			CreatedAt:       time.Now().UTC().Add(-10 * time.Minute),
		}, logger)
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if client.gotOrderID != "order_auto_trimmed" {
			t.Fatalf("expected order_auto_trimmed, got %q", client.gotOrderID)
		}
	})

	t.Run("malformed JSON and non-string order_id fail closed without panic", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
		}{
			{name: "malformed json", payload: `{not-json`},
			{name: "non-string order_id", payload: `{"order_id":12345,"data":{"auto_refund":{"order_id":true}}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&buf, nil))
				refundRef := "ref_bad_payload_004"
				client := &ref03RefundClient{}
				job := &CashfreePollJob{
					Refunds:      ref03ResolverRepo{},
					RefundClient: client,
					RefundLocker: ref03Locker{},
				}
				err := job.pollSingleRefund(context.Background(), time.Now().UTC(), domain.GatewayRefund{
					ID:              uuid.New(),
					PaymentID:       uuid.New(),
					RefundReference: &refundRef,
					Status:          domain.RefundStatusNeedsReview,
					Source:          "cashfree_auto",
					RawPayload:      []byte(tc.payload),
					CreatedAt:       time.Now().UTC().Add(-10 * time.Minute),
				}, logger)
				if err != nil {
					t.Fatalf("expected nil error for permanent missing order_id, got %v", err)
				}
				out := buf.String()
				if !strings.Contains(out, "status=needs_review") {
					t.Fatalf("expected status=needs_review in log, got: %s", out)
				}
				if client.gotOrderID != "" {
					t.Fatalf("expected FetchRefundStatus not to be called, got %q", client.gotOrderID)
				}
			})
		}
	})
}
