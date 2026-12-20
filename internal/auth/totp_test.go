package auth

import (
	"strings"
	"testing"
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
