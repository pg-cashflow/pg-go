package kyc_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	kycsvc "github.com/pg-cashflow/pg-go/internal/kyc"
)

func TestC301_DigiLocker_NoRawIdentityPIIInOCRData(t *testing.T) {
	tenantID := uuid.New()
	verifID := uuid.New()
	vendorRef := "cf_dgl_c301_" + uuid.NewString()[:8]

	repo := &fakeRepo{
		tenantName: "Aarav Sharma",
		consent:    &domain.KYCConsent{ID: uuid.New(), TenantID: tenantID},
		verification: &domain.KYCVerification{
			ID:                verifID,
			TenantID:          tenantID,
			Method:            domain.KYCMethodDigiLocker,
			Status:            domain.KYCStatusPending,
			VendorReferenceID: vendorRef,
		},
	}
	cf := &fakeCashfree{
		digiLockerDoc: &cashfree.DigiLockerAadhaar{
			VerificationID: vendorRef,
			ReferenceID:    "55501",
			Status:         cashfree.DigiLockerDocSuccess,
			MaskedUID:      "xxxxxxxx5678",
			Name:           "Aarav Sharma",
			DOB:            "15-05-1995",
			Gender:         "M",
		},
	}
	svc := kycsvc.NewService(repo, cf, kycsvc.Config{
		IdentitySecret: "v1-secret",
		HashKeyVersion: 1,
	})

	v, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, "55501", domain.WebhookEventDigiLockerSuccess, "AUTHENTICATED", "cashfree:webhook")
	if err != nil {
		t.Fatalf("ProcessDigiLockerCallback: %v", err)
	}
	if v.OCRData == nil {
		t.Fatal("expected non-nil OCRData")
	}

	raw := *v.OCRData
	for _, forbidden := range []string{`"name"`, `"dob"`, `"gender"`, "Aarav Sharma", "15-05-1995"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("C3-01 privacy violation: DigiLocker OCRData persisted forbidden raw PII %q: %s", forbidden, raw)
		}
	}
}

func TestC301_Config_SupportsRetainedKeyRing(t *testing.T) {
	// C3-01 requires kycsvc.Config to accept a full retained keyring (IdentitySecrets map)
	// alongside active HashKeyVersion so candidate fingerprints are computed for every retained key.
	cfg := kycsvc.Config{
		IdentitySecret: "v2-secret",
		HashKeyVersion: 2,
	}
	if cfg.HashKeyVersion != 2 {
		t.Fatalf("expected HashKeyVersion=2, got %d", cfg.HashKeyVersion)
	}
	// Verify that IdentitySecrets map does not exist yet on Config (this test will be
	// extended to assert multi-version candidate hash generation once the field/interface is added).
	t.Fatal("C3-01 red baseline: kycsvc.Config does not yet accept IdentitySecrets keyring or emit multi-version candidate hashes")
}
