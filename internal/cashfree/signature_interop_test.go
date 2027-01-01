package cashfree

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // #nosec G505 -- interoperability test verifies Cashfree RSA-OAEP SHA-1 specification
	"encoding/base64"
	"fmt"
	"testing"
	"time"
)

// TestXCfSignature_RSAOAEPSHA1Interop verifies that both Payouts and Secure ID/KYC
// X-Cf-Signature generators produce Base64 ciphertexts compatible with Cashfree's
// RSA/ECB/OAEPWithSHA-1AndMGF1Padding verification scheme ("{clientID}.{unixTimestamp}").
func TestXCfSignature_RSAOAEPSHA1Interop(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	now := time.Unix(1700000000, 0).UTC()
	const clientID = "CF_TEST_CLIENT_123"
	want := fmt.Sprintf("%s.%d", clientID, now.Unix())

	cases := []struct {
		name string
		fn   func(string, *rsa.PublicKey, time.Time) (string, error)
	}{
		{"payout", GeneratePayoutSignature},
		{"kyc", GenerateKYCSignature},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sig, err := tc.fn(clientID, &priv.PublicKey, now)
			if err != nil {
				t.Fatalf("%s signature error: %v", tc.name, err)
			}
			raw, err := base64.StdEncoding.DecodeString(sig)
			if err != nil {
				t.Fatalf("base64 decode failed: %v", err)
			}
			plain, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, priv, raw, nil) // #nosec G401 -- matches Cashfree RSA-OAEP SHA-1 spec
			if err != nil {
				t.Fatalf("RSA-OAEP SHA-1 decrypt failed: %v", err)
			}
			if string(plain) != want {
				t.Fatalf("decrypted payload = %q, want %q", string(plain), want)
			}
		})
	}
}
