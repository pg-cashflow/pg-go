package auth

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPurposeBulkMarkPaid_StepUpSMSAndBatchBinding(t *testing.T) {
	if PurposeBulkMarkPaid != "bulk_mark_paid" {
		t.Fatalf("PurposeBulkMarkPaid = %q, want %q", PurposeBulkMarkPaid, "bulk_mark_paid")
	}

	repo := &mockOTPRepo{}
	gw := &mockSMSGateway{}
	svc := NewService(repo, nil, nil, nil, gw, "test-secret-at-least-32-bytes-long", "jwt-secret")

	ctx := context.Background()
	phone := "+919876543210"
	batchA := uuid.New()
	batchB := uuid.New()

	ch, dest, err := svc.RequestStepUpOTPWithChannel(ctx, phone, PurposeBulkMarkPaid, &batchA)
	if err != nil {
		t.Fatalf("RequestStepUpOTPWithChannel(bulk_mark_paid): %v", err)
	}
	if ch != "sms" || dest != phone {
		t.Fatalf("got channel=%q dest=%q, want sms/%s", ch, dest, phone)
	}
	if len(gw.sentMessages) != 1 {
		t.Fatalf("expected 1 SMS message sent, got %d", len(gw.sentMessages))
	}
	lastMsg := gw.sentMessages[0]
	if !strings.Contains(strings.ToLower(lastMsg), "bulk mark-paid") {
		t.Fatalf("expected SMS message to mention bulk mark-paid, got %q", lastMsg)
	}

	// Extract 6-digit OTP from SMS message
	code := extractSixDigitOTP(t, lastMsg)

	// Wrong purpose must fail
	if err := svc.VerifyStepUpOTPSpecific(ctx, phone, code, "payout_approval", &batchA); err == nil {
		t.Fatalf("expected wrong purpose payout_approval to fail")
	}
	// Wrong batch UUID must fail
	if err := svc.VerifyStepUpOTPSpecific(ctx, phone, code, PurposeBulkMarkPaid, &batchB); err == nil {
		t.Fatalf("expected wrong batch UUID to fail")
	}
	// Exact purpose + exact batch UUID must succeed once
	if err := svc.VerifyStepUpOTPSpecific(ctx, phone, code, PurposeBulkMarkPaid, &batchA); err != nil {
		t.Fatalf("VerifyStepUpOTPSpecific(exact): %v", err)
	}
	// Replay must fail
	if err := svc.VerifyStepUpOTPSpecific(ctx, phone, code, PurposeBulkMarkPaid, &batchA); err == nil {
		t.Fatalf("expected replay of consumed bulk_mark_paid OTP to fail")
	}
}

func extractSixDigitOTP(t *testing.T, msg string) string {
	t.Helper()
	for _, tok := range strings.Fields(msg) {
		tok = strings.Trim(tok, ".,!?;:")
		if len(tok) == 6 {
			allDigits := true
			for _, r := range tok {
				if r < '0' || r > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return tok
			}
		}
	}
	t.Fatalf("could not extract 6-digit OTP from %q", msg)
	return ""
}
