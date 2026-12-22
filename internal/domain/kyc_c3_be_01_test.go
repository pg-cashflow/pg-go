package domain

import "testing"

func TestKYCStatusFailed_IsTerminal(t *testing.T) {
	if !KYCStatusFailed.IsTerminal() {
		t.Fatal("expected KYCStatusFailed.IsTerminal() to be true (C3-BE-01)")
	}
	for _, s := range []KYCStatus{KYCStatusVerified, KYCStatusFailed, KYCStatusRejected, KYCStatusExpired, KYCStatusRevoked} {
		if !s.IsTerminal() {
			t.Fatalf("expected %q to be terminal", s)
		}
	}
	for _, s := range []KYCStatus{KYCStatusPending, KYCStatusRequestUnknown, KYCStatusPendingManualReview} {
		if s.IsTerminal() {
			t.Fatalf("expected %q to be non-terminal", s)
		}
	}
}
