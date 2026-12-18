package kyc_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/aadhaar"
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

func TestC301_SecureQR_NoRawIdentityPIIInOCRData(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	if err := aadhaar.SetSecureQRPublicKeyPEM(string(pemBytes)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = aadhaar.SetSecureQRPublicKeyPEM("") })

	tenantID := uuid.New()
	repo := &fakeRepo{
		tenantName: "Ravi Kumar",
		consent:    &domain.KYCConsent{ID: uuid.New(), TenantID: tenantID},
	}
	svc := kycsvc.NewService(repo, &fakeCashfree{}, kycsvc.Config{
		IdentitySecret: "v1-secret",
		HashKeyVersion: 1,
	})

	j2kPhoto := []byte{0xFF, 0x4F, 0xFF, 0x51, 0x11, 0x22, 0xFF, 0x33, 0x44, 0xFF, 0xD9}
	var data []byte
	data = append(data, 0)
	data = append(data, []byte("555544443333")...)
	data = append(data, 255)
	data = append(data, []byte("Ravi Kumar")...)
	data = append(data, 255)
	data = append(data, []byte("M")...)
	data = append(data, 255)
	data = append(data, []byte("15-05-1994")...)
	data = append(data, 255)
	data = append(data, j2kPhoto...)

	sum := sha256.Sum256(data)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	buf := append(append([]byte{}, data...), sig...)
	rawQR := new(big.Int).SetBytes(buf).Text(10)

	v, err := svc.VerifySecureQR(context.Background(), tenantID, rawQR, "tenant:ravi")
	if err != nil {
		t.Fatalf("VerifySecureQR: %v", err)
	}
	if v.OCRData == nil {
		t.Fatal("expected non-nil OCRData")
	}

	raw := *v.OCRData
	for _, forbidden := range []string{`"name"`, `"dob"`, `"gender"`, "Ravi Kumar", "15-05-1994"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("C3-01 privacy violation: SecureQR OCRData persisted forbidden raw PII %q: %s", forbidden, raw)
		}
	}
}

func TestC301_SmartOCRFallback_NoRawIdentityPIIInOCRData(t *testing.T) {
	tenantID := uuid.New()
	repo := &fakeRepo{
		tenantName: "Priya Nair",
		consent:    &domain.KYCConsent{ID: uuid.New(), TenantID: tenantID},
	}
	// Incomplete OCR response triggers manual fallback path in VerifyDocument.
	cf := &fakeCashfree{
		ocrResp: &cashfree.SmartOCRResponse{
			ReferenceID: 99123,
			MaskedUID:   "",
			Name:        "",
		},
	}
	svc := kycsvc.NewService(repo, cf, kycsvc.Config{
		IdentitySecret: "v1-secret",
		HashKeyVersion: 1,
	})

	v, err := svc.VerifyDocument(context.Background(), tenantID, bytes.NewReader([]byte("%PDF-1.4\n")), "aadhaar.pdf", "application/pdf", "aadhaar", "tenant:priya")
	if err != nil {
		t.Fatalf("VerifyDocument: %v", err)
	}
	if v.OCRData == nil {
		t.Fatal("expected non-nil OCRData")
	}

	raw := *v.OCRData
	for _, forbidden := range []string{`"name"`, `"dob"`, `"gender"`, "Priya Nair"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("C3-01 privacy violation: Smart OCR fallback OCRData persisted forbidden raw PII %q: %s", forbidden, raw)
		}
	}
}

func TestC301_Config_SupportsRetainedKeyRing(t *testing.T) {
	tenantID := uuid.New()
	verifID := uuid.New()
	vendorRef := "cf_dgl_ring_" + uuid.NewString()[:8]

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
			ReferenceID:    "55502",
			Status:         cashfree.DigiLockerDocSuccess,
			MaskedUID:      "xxxxxxxx5678",
			Name:           "Aarav Sharma",
			DOB:            "15-05-1995",
			Gender:         "M",
		},
	}
	svc := kycsvc.NewService(repo, cf, kycsvc.Config{
		IdentitySecret: "v2-secret",
		IdentitySecrets: map[int16]string{
			1: "v1-secret",
			2: "v2-secret",
		},
		HashKeyVersion: 2,
	})

	v, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, "55502", domain.WebhookEventDigiLockerSuccess, "AUTHENTICATED", "cashfree:webhook")
	if err != nil {
		t.Fatalf("ProcessDigiLockerCallback: %v", err)
	}
	if repo.lastHashKeyVersion != 2 || v.HashKeyVersion != 2 {
		t.Fatalf("expected active HashKeyVersion=2, got repo=%d v=%d", repo.lastHashKeyVersion, v.HashKeyVersion)
	}
	expectedV1 := domain.ComputeIdentityHash("v1-secret", "aarav sharma", "1995-05-15", "M", "xxxxxxxx5678")
	expectedV2 := domain.ComputeIdentityHash("v2-secret", "aarav sharma", "1995-05-15", "M", "xxxxxxxx5678")
	if v.IdentityHash == nil || *v.IdentityHash != expectedV2 {
		t.Fatalf("expected active IdentityHash=%s, got %v", expectedV2, v.IdentityHash)
	}
	if len(repo.lastCandidates) != 2 {
		t.Fatalf("expected 2 candidate hashes (v1 and v2), got %d", len(repo.lastCandidates))
	}
	gotByVer := map[int16]string{}
	for _, c := range repo.lastCandidates {
		gotByVer[c.HashKeyVersion] = c.IdentityHash
	}
	if gotByVer[1] != expectedV1 || gotByVer[2] != expectedV2 {
		t.Fatalf("candidate mismatch: got=%v want v1=%s v2=%s", gotByVer, expectedV1, expectedV2)
	}
}

func TestC301_APIJSON_DoesNotExposeCandidatesOrRawPII(t *testing.T) {
	candBytes, err := json.Marshal(domain.IdentityHashCandidate{
		HashKeyVersion: 2,
		IdentityHash:   "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
	})
	if err != nil {
		t.Fatalf("marshal candidate: %v", err)
	}
	if string(candBytes) != "{}" {
		t.Fatalf("expected IdentityHashCandidate JSON to serialize as {}, got %s", string(candBytes))
	}
}
