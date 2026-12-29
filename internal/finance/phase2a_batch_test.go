package finance

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type captureHTMLMailer struct {
	bodies []string
}

func (m *captureHTMLMailer) Send(_ context.Context, _, _, body string) error {
	m.bodies = append(m.bodies, body)
	return nil
}

func TestPhase2A_F_P2_11_AlertEmailsEscapeHTML(t *testing.T) {
	ctx := context.Background()
	cm := &captureHTMLMailer{}
	n := NewEmailDeadLetterNotifier(cm, "ops@example.com")
	xss := `<script>alert("xss")</script>`

	_ = n.NotifyDeadLetter(ctx, &domain.LedgerOutboxEvent{
		ID: 1, EventType: xss, PropertyID: uuid.New(), SourceID: uuid.New(), IdempotencyKey: xss, CreatedAt: time.Now().UTC(),
	}, xss)
	_ = n.NotifyPaymentCommandDeadLetter(ctx, &domain.PaymentCommand{
		ID: 2, CommandType: xss, PropertyID: uuid.New(), SourceID: uuid.New(), IdempotencyKey: xss, CreatedAt: time.Now().UTC(),
	}, xss)
	_ = n.NotifyPayoutProtectAlert(ctx, uuid.New(), uuid.New(), 100_000, xss)
	_ = n.NotifyRefundStuck(ctx, xss, xss, 100_000, xss, time.Hour)

	if len(cm.bodies) != 4 {
		t.Fatalf("expected 4 alert emails, got %d", len(cm.bodies))
	}
	for i, body := range cm.bodies {
		if strings.Contains(body, "<script>") {
			t.Fatalf("alert email #%d contains unescaped <script> tag: %s", i+1, body)
		}
		if !strings.Contains(body, "&lt;script&gt;") {
			t.Fatalf("alert email #%d missing escaped payload: %s", i+1, body)
		}
	}
}
