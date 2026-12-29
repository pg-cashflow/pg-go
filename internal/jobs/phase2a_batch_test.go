package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type captureJobMailer struct {
	bodies []string
}

func (m *captureJobMailer) Send(_ context.Context, _, _, body string) error {
	m.bodies = append(m.bodies, body)
	return nil
}

type failSMSGateway struct{ err error }

func (f failSMSGateway) Send(_ context.Context, _, _ string) error { return f.err }

type capturePushSender struct {
	payloads [][]byte
}

func (c *capturePushSender) Send(_ context.Context, _ uuid.UUID, payload []byte) error {
	c.payloads = append(c.payloads, payload)
	return nil
}

func TestPhase2A_F_P2_34_ReminderEscapesHTMLAndMarshalsValidPushJSON(t *testing.T) {
	ctx := context.Background()
	cm := &captureJobMailer{}
	push := &capturePushSender{}
	phone := "+919999999999"

	job := &ReminderJob{
		SMS:    failSMSGateway{err: errors.New("<img src=x onerror=alert(1)>")},
		Mailer: cm,
		Push:   push,
	}

	due := domain.Due{
		ID:       uuid.New(),
		TenantID: uuid.New(),
		DueCode:  "<b>CODE</b>",
		Amount:   100_000,
	}
	tenant := domain.Tenant{
		ID:    due.TenantID,
		Name:  `<script>evil()</script>`,
		Phone: &phone,
	}
	prop := &domain.Property{OwnerEmail: "owner@example.com"}

	// HTML escaping in SMS failure email
	ok := job.sendSMS(ctx, due, &tenant, prop, ReminderD0, `Pay "now" & <soon>`)
	if ok {
		t.Fatal("expected sendSMS to return false on SMS failure")
	}
	if len(cm.bodies) != 1 {
		t.Fatalf("expected 1 failure email, got %d", len(cm.bodies))
	}
	if strings.Contains(cm.bodies[0], "<script>") || strings.Contains(cm.bodies[0], "<img ") {
		t.Fatalf("unescaped HTML found in reminder email: %s", cm.bodies[0])
	}

	// RFC 8259 valid JSON in sendPush even with quotes, backslashes, and newlines
	trickyMsg := "Line1\n\"quoted\" \\ slash"
	trickyURL := "https://example.com/pay?a=1&b=\"2\""
	if !job.sendPush(ctx, due, ReminderD0, trickyMsg, trickyURL) {
		t.Fatal("expected sendPush to succeed")
	}
	if len(push.payloads) != 1 {
		t.Fatalf("expected 1 push payload, got %d", len(push.payloads))
	}
	var parsed struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		URL   string `json:"url"`
	}
	if err := json.Unmarshal(push.payloads[0], &parsed); err != nil {
		t.Fatalf("push payload is not valid RFC 8259 JSON: %v (raw=%s)", err, string(push.payloads[0]))
	}
	if parsed.Body != trickyMsg || parsed.URL != trickyURL {
		t.Fatalf("push payload round-trip mismatch: got body=%q url=%q", parsed.Body, parsed.URL)
	}
}
