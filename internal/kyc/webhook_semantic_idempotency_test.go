package kyc_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// TestProcessDigiLockerCallback_TerminalStatesIgnoreDuplicateEvents verifies
// C3-STATE-01 semantic idempotency on the real kyc.Service: repeated logical
// events (e.g. re-delivered with a different webhook timestamp/hash) never
// re-apply state transitions or re-fetch from Cashfree once a verification is
// in pending_manual_review or any terminal state.
func TestProcessDigiLockerCallback_TerminalStatesIgnoreDuplicateEvents(t *testing.T) {
	states := []domain.KYCStatus{
		domain.KYCStatusPendingManualReview,
		domain.KYCStatusVerified,
		domain.KYCStatusRejected,
		domain.KYCStatusRevoked,
		domain.KYCStatusExpired,
		domain.KYCStatusFailed,
	}
	events := []string{
		domain.WebhookEventDigiLockerSuccess,
		domain.WebhookEventDigiLockerLinkExpired,
		domain.WebhookEventDigiLockerConsentDenied,
	}

	for _, st := range states {
		for _, ev := range events {
			t.Run(string(st)+"/"+ev, func(t *testing.T) {
				cfRef := "cf_ref_sem_" + string(st)
				vendorRef := "cf_dgl_sem_" + string(st)
				repo := &fakeRepo{
					verification: &domain.KYCVerification{
						ID:                uuid.New(),
						TenantID:          uuid.New(),
						VendorReferenceID: vendorRef,
						CFReferenceID:     &cfRef,
						Status:            st,
						Method:            domain.KYCMethodDigiLocker,
					},
				}
				cf := &fakeCashfree{
					digiLockerErr: errors.New("must not call Cashfree on terminal/review duplicate"),
				}
				svc := newTestService(repo, cf)

				got, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, ev, "AUTHENTICATED", "cashfree:inbox_worker")
				if err != nil {
					t.Fatalf("expected idempotent no-op, got error: %v", err)
				}
				if got.Status != st {
					t.Fatalf("state mutated: got %s, want %s", got.Status, st)
				}
				if repo.submitManualReviewCalls != 0 {
					t.Fatalf("expected 0 manual review submissions, got %d", repo.submitManualReviewCalls)
				}
			})
		}
	}
}
