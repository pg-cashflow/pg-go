package auth

import (
	"bytes"
	"testing"
)

func TestDeriveGraceRecoveryKey_IndependentAndRequired(t *testing.T) {
	svc := NewService(nil, nil, nil, nil, nil, "otp-sec", "jwt-secret-min-32-chars-long-abc")

	// When required in prod/staging without a dedicated key, must fail closed.
	svc.SetRequireRefreshGraceKey(true)
	if _, err := svc.deriveGraceRecoveryKey(); err == nil {
		t.Fatal("expected error when requireRefreshGrace is true and refreshGraceKey is empty")
	}

	// Reusing jwtSecret must fail.
	svc.SetRefreshGraceKey("jwt-secret-min-32-chars-long-abc")
	if _, err := svc.deriveGraceRecoveryKey(); err == nil {
		t.Fatal("expected error when refreshGraceKey reuses jwtSecret")
	}

	// Independent key succeeds and produces a different key than jwtSecret fallback.
	svc.SetRefreshGraceKey("independent-refresh-grace-key-32")
	k1, err := svc.deriveGraceRecoveryKey()
	if err != nil {
		t.Fatalf("unexpected error with independent key: %v", err)
	}
	if len(k1) == 0 {
		t.Fatal("expected non-empty derived key")
	}

	devSvc := NewService(nil, nil, nil, nil, nil, "otp-sec", "jwt-secret-min-32-chars-long-abc")
	kFallback, err := devSvc.deriveGraceRecoveryKey()
	if err != nil {
		t.Fatalf("unexpected dev fallback error: %v", err)
	}
	if bytes.Equal(k1, kFallback) {
		t.Fatal("expected independent refreshGraceKey to derive a different key from jwtSecret fallback")
	}
}
