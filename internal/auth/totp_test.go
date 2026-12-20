package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func TestGenerateRecoveryCodes_LengthAndEntropy(t *testing.T) {
	plain, hashes, err := GenerateRecoveryCodes(8)
	if err != nil {
		t.Fatalf("GenerateRecoveryCodes: %v", err)
	}
	if len(plain) != 8 || len(hashes) != 8 {
		t.Fatalf("expected 8 codes and 8 hashes, got %d and %d", len(plain), len(hashes))
	}

	seenPlain := make(map[string]struct{}, len(plain))
	seenHash := make(map[string]struct{}, len(hashes))
	for i, code := range plain {
		parts := strings.Split(code, "-")
		if len(parts) != 4 {
			t.Fatalf("code %q must have 4 dash-separated groups", code)
		}
		norm := strings.ReplaceAll(code, "-", "")
		if len(norm) != 16 {
			t.Fatalf("code %q normalized length must be 16 chars (80 bits), got %d", code, len(norm))
		}
		for _, ch := range norm {
			if !strings.ContainsRune(recoveryAlphabet, ch) {
				t.Fatalf("code %q contains invalid character %q", code, ch)
			}
		}
		if _, dup := seenPlain[code]; dup {
			t.Fatalf("duplicate plain recovery code generated: %q", code)
		}
		seenPlain[code] = struct{}{}
		if _, dup := seenHash[hashes[i]]; dup {
			t.Fatalf("duplicate recovery code hash generated")
		}
		seenHash[hashes[i]] = struct{}{}
		if got := HashRecoveryCode(strings.ToLower(norm)); got != hashes[i] {
			t.Fatalf("HashRecoveryCode normalization mismatch for %q", code)
		}
	}

	// Verify existing 8-char recovery codes remain verifiable (backwards compatibility).
	legacy := "ABCD-EFGH"
	if got, want := HashRecoveryCode("abcd efgh"), HashRecoveryCode(legacy); got != want {
		t.Fatalf("legacy 8-char code hash mismatch: %s vs %s", got, want)
	}
}

// Compile-time check: embed MFARepository without AtomicMFARecoveryRepository.
type onlyBaseMFARepo struct {
	MFARepository
}

func TestVerifyRecoveryCodeAndElevate_FailsClosedWithoutAtomicRecoveryRepo(t *testing.T) {
	user := &domain.User{
		ID:   uuid.New(),
		Role: domain.RoleOwner,
	}
	familyID := uuid.New()
	svc := NewService(nil, nil, nil, nil, nil, "test-jwt-secret-32-bytes-minimum!!", "")
	svc.SetMFARepo(&onlyBaseMFARepo{
		MFARepository: &stubMFARepo{
			totpState: &postgres.TOTPState{Enabled: true},
		},
	}, "test-mfa-encryption-key-32-bytes!!")
	svc.SetAtomicAudit(&stubAtomicAudit{})

	_, err := svc.VerifyRecoveryCodeAndElevate(context.Background(), user, &familyID, "ABCD-EFGH-JKLM-NPQR")
	if !errors.Is(err, ErrAtomicAuditUnavailable) {
		t.Fatalf("A05-03: expected fail-closed ErrAtomicAuditUnavailable without AtomicMFARecoveryRepository, got %v", err)
	}
}
