package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/pg-cashflow/pg-go/internal/config"
)

// Fail-closed, -help, and invalid-flag checks are canonical in
// internal/jobs TestGate12_BinariesMissingEnvFailFast and TestGate12_HelpFlagAndInvalidFlag.
func TestCLIContractDelegatedToGate12(t *testing.T) {
	if testing.Short() {
		t.Skip("Gate12 covers this binary")
	}
}

func generateTestRSAPublicKeyPEM(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pkix public key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestBuildCashfreeKYCConfig_WWO02(t *testing.T) {
	validPEM := generateTestRSAPublicKeyPEM(t)

	t.Run("signature mode with valid public key populates KYCPublicKey", func(t *testing.T) {
		cfCfg, err := buildCashfreeKYCConfig(&config.Config{
			CashfreeKYCAppID:        "cf-id",
			CashfreeKYCSecretKey:    "cf-secret",
			CashfreeEnv:             "production",
			CashfreeKYCAuthMode:     "signature",
			CashfreeKYCPublicKeyPEM: validPEM,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfCfg.KYCPublicKey == nil {
			t.Fatal("expected KYCPublicKey to be populated in signature mode")
		}
		if cfCfg.KYCAuthMode != "signature" {
			t.Fatalf("expected KYCAuthMode=signature, got %q", cfCfg.KYCAuthMode)
		}
	})

	t.Run("signature mode with missing public key fails closed", func(t *testing.T) {
		_, err := buildCashfreeKYCConfig(&config.Config{
			CashfreeKYCAppID:     "cf-id",
			CashfreeKYCSecretKey: "cf-secret",
			CashfreeEnv:          "production",
			CashfreeKYCAuthMode:  "signature",
		})
		if err == nil || !strings.Contains(err.Error(), "CASHFREE_KYC_PUBLIC_KEY") {
			t.Fatalf("expected missing public key error, got: %v", err)
		}
	})

	t.Run("signature mode with invalid PEM fails closed", func(t *testing.T) {
		_, err := buildCashfreeKYCConfig(&config.Config{
			CashfreeKYCAppID:        "cf-id",
			CashfreeKYCSecretKey:    "cf-secret",
			CashfreeEnv:             "production",
			CashfreeKYCAuthMode:     "signature",
			CashfreeKYCPublicKeyPEM: "not-a-valid-pem",
		})
		if err == nil || !strings.Contains(err.Error(), "failed to parse CASHFREE_KYC_PUBLIC_KEY") {
			t.Fatalf("expected parse error, got: %v", err)
		}
	})

	t.Run("non-signature mode succeeds without public key", func(t *testing.T) {
		cfCfg, err := buildCashfreeKYCConfig(&config.Config{
			CashfreeKYCAppID:     "cf-id",
			CashfreeKYCSecretKey: "cf-secret",
			CashfreeEnv:          "sandbox",
			CashfreeKYCAuthMode:  "ip_whitelist",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfCfg.KYCPublicKey != nil {
			t.Fatal("expected KYCPublicKey to be nil in non-signature mode")
		}
	})
}
