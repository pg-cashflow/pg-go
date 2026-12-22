package auth

import (
	"crypto/sha256"
	"testing"

	"github.com/pg-cashflow/pg-go/internal/crypto"
)

// AUTH-A1: Verify backward-compatible read-only decryption of legacy TOTP ciphertexts
// encrypted under REFRESH_GRACE_KEY while new secrets encrypt strictly under TOTP_ENCRYPTION_KEY.
func TestMFALegacyEncryptionKeyTransition_AUTHA1(t *testing.T) {
	legacySecret := "legacy-refresh-grace-key-over-32-chars!"
	newSecret := "dedicated-totp-encryption-key-32-chars!"

	legacySum := sha256.Sum256([]byte("pg-cashflow-totp-key:" + legacySecret))
	legacyCT, err := crypto.Encrypt(legacySum[:], []byte("JBSWY3DPEHPK3PXP"))
	if err != nil {
		t.Fatalf("encrypt legacy ciphertext: %v", err)
	}

	svc := &Service{}
	svc.SetMFARepo(nil, newSecret)

	// Without legacy key, decryption fails closed.
	if _, _, err := svc.decryptTOTPSecret(legacyCT); err == nil {
		t.Fatal("expected decryption failure without legacy fallback key")
	}

	// With legacy key configured, legacy ciphertext decrypts cleanly and reports usedLegacy=true.
	svc.SetMFALegacyEncryptionKey(legacySecret)
	plain, usedLegacy, err := svc.decryptTOTPSecret(legacyCT)
	if err != nil {
		t.Fatalf("expected legacy fallback decrypt to succeed, got: %v", err)
	}
	if !usedLegacy {
		t.Fatal("expected usedLegacy=true for legacy ciphertext")
	}
	if string(plain) != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("unexpected plaintext: %q", string(plain))
	}

	// New ciphertext encrypted under dedicated TOTP_ENCRYPTION_KEY decrypts via primary key (usedLegacy=false).
	newCT, err := crypto.Encrypt(svc.mfaKey, []byte("NEWSECRETBASE32"))
	if err != nil {
		t.Fatalf("encrypt new ciphertext: %v", err)
	}
	newPlain, usedLegacy, err := svc.decryptTOTPSecret(newCT)
	if err != nil {
		t.Fatalf("expected primary key decrypt to succeed, got: %v", err)
	}
	if usedLegacy {
		t.Fatal("expected usedLegacy=false for new ciphertext")
	}
	if string(newPlain) != "NEWSECRETBASE32" {
		t.Fatalf("unexpected plaintext: %q", string(newPlain))
	}
}
