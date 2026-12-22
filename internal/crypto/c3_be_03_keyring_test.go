package crypto

import (
	"bytes"
	"testing"
)

func TestKeyRing_RotatePrimaryToV2AndDecryptV1(t *testing.T) {
	keyV1 := bytes.Repeat([]byte{0x11}, 32)
	keyV2 := bytes.Repeat([]byte{0x22}, 32)
	plaintext := []byte("aadhaar-doc-secret-bytes")

	krV1, err := NewKeyRing(1, keyV1)
	if err != nil {
		t.Fatalf("NewKeyRing(v1) failed: %v", err)
	}
	ctV1, err := EncryptWithKeyRing(krV1, plaintext)
	if err != nil {
		t.Fatalf("EncryptWithKeyRing(v1) failed: %v", err)
	}
	if ctV1[0] != 1 {
		t.Fatalf("expected v1 version byte 1, got %d", ctV1[0])
	}

	// Rotate primary to v2 while retaining v1 for historical decryption (C3-BE-03).
	krV2, err := NewKeyRing(2, keyV2)
	if err != nil {
		t.Fatalf("NewKeyRing(v2) failed: %v", err)
	}
	if err := krV2.AddKey(1, keyV1); err != nil {
		t.Fatalf("AddKey(v1) failed: %v", err)
	}

	ctV2, err := EncryptWithKeyRing(krV2, plaintext)
	if err != nil {
		t.Fatalf("EncryptWithKeyRing(v2) failed: %v", err)
	}
	if ctV2[0] != 2 {
		t.Fatalf("expected rotated v2 version byte 2, got %d", ctV2[0])
	}

	// Must decrypt BOTH historical v1 and new v2 ciphertexts.
	gotV1, v1, err := DecryptWithKeyRing(krV2, ctV1)
	if err != nil || v1 != 1 || !bytes.Equal(gotV1, plaintext) {
		t.Fatalf("DecryptWithKeyRing(ctV1) failed: ver=%d err=%v", v1, err)
	}
	gotV2, v2, err := DecryptWithKeyRing(krV2, ctV2)
	if err != nil || v2 != 2 || !bytes.Equal(gotV2, plaintext) {
		t.Fatalf("DecryptWithKeyRing(ctV2) failed: ver=%d err=%v", v2, err)
	}
}
