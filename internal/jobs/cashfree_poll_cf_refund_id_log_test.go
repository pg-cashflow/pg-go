package jobs

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestCashfreePoll_MissingRefundReferenceLogsCFRefundIDValueNotPointer(t *testing.T) {
	t.Run("non-nil CFRefundID logs actual string value", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))
		cfID := "cf_refund_real_123"
		job := &CashfreePollJob{}

		err := job.pollSingleRefund(context.Background(), time.Now().UTC(), domain.GatewayRefund{
			ID:        uuid.New(),
			PaymentID: uuid.New(),
			CFRefundID: &cfID,
		}, logger)
		if err != nil {
			t.Fatalf("expected nil error (manual review preserved), got %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "level=ERROR") {
			t.Fatalf("expected level=ERROR, got %s", out)
		}
		if !strings.Contains(out, "cf_refund_id=cf_refund_real_123") {
			t.Fatalf("expected actual cf_refund_id value in log, got %s", out)
		}
		if strings.Contains(out, "cf_refund_id=0x") {
			t.Fatalf("log leaked pointer address: %s", out)
		}
	})

	t.Run("nil CFRefundID does not panic and preserves manual review error log", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))
		job := &CashfreePollJob{}

		err := job.pollSingleRefund(context.Background(), time.Now().UTC(), domain.GatewayRefund{
			ID:         uuid.New(),
			PaymentID:  uuid.New(),
			CFRefundID: nil,
		}, logger)
		if err != nil {
			t.Fatalf("expected nil error (manual review preserved), got %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "level=ERROR") {
			t.Fatalf("expected level=ERROR, got %s", out)
		}
		if strings.Contains(out, "cf_refund_id=0x") {
			t.Fatalf("log leaked pointer address: %s", out)
		}
	})
}
