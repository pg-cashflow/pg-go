package kyc_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	kycsvc "github.com/pg-cashflow/pg-go/internal/kyc"
)

func TestCompareNames_SymmetricMatching(t *testing.T) {
	if res := domain.CompareNames("Rajesh Kumar", "Rajesh Sharma"); res.Matched {
		t.Fatalf("expected mismatch for 1-of-2 token overlap, got matched=%v score=%v", res.Matched, res.Score)
	}
	if res := domain.CompareNames("Rajesh Kumar", "Rajesh Kumar"); !res.Matched || res.Score != 1.0 {
		t.Fatalf("expected exact match, got %+v", res)
	}
	if res := domain.CompareNames("R Kumar", "Rajesh Kumar"); !res.Matched {
		t.Fatalf("expected initial+surname match, got %+v", res)
	}
}

func TestProcessDigiLockerCallback_VendorReferenceMismatchRejected(t *testing.T) {
	cfRef := "cf_ref_123"
	repo := &fakeRepo{
		verification: &domain.KYCVerification{
			ID:                uuid.New(),
			TenantID:          uuid.New(),
			Method:            domain.KYCMethodDigiLocker,
			Status:            domain.KYCStatusPending,
			VendorReferenceID: "cf_dgl_expected",
			CFReferenceID:     &cfRef,
		},
	}
	svc := kycsvc.NewService(repo, &fakeCashfree{}, kycsvc.Config{})
	_, err := svc.ProcessDigiLockerCallback(context.Background(), "cf_dgl_foreign", cfRef, "DIGILOCKER_VERIFICATION_SUCCESS", "AUTHENTICATED", "webhook")
	if err == nil || !strings.Contains(err.Error(), "verification_id mismatch") {
		t.Fatalf("expected verification_id mismatch error, got %v", err)
	}
}

type failingTenantNameRepo struct {
	*fakeRepo
	nameErr error
}

func (r *failingTenantNameRepo) GetTenantName(_ context.Context, _ uuid.UUID) (string, error) {
	return "", r.nameErr
}

func TestProcessDigiLockerCallback_GetTenantNameErrorFailsClosed(t *testing.T) {
	cfRef := "cf_ref_456"
	vendorRef := "cf_dgl_456"
	repo := &failingTenantNameRepo{
		fakeRepo: &fakeRepo{
			verification: &domain.KYCVerification{
				ID:                uuid.New(),
				TenantID:          uuid.New(),
				Method:            domain.KYCMethodDigiLocker,
				Status:            domain.KYCStatusPending,
				VendorReferenceID: vendorRef,
				CFReferenceID:     &cfRef,
			},
		},
		nameErr: errors.New("db connection reset"),
	}
	cf := &fakeCashfree{
		digiLockerDoc: &cashfree.DigiLockerAadhaar{
			VerificationID: vendorRef,
			ReferenceID:    cfRef,
			Status:         cashfree.DigiLockerDocSuccess,
			Name:           "Aadhaar Holder",
			DOB:            "12-05-1995",
			Gender:         "M",
			MaskedUID:      "1234",
		},
	}
	svc := kycsvc.NewService(repo, cf, kycsvc.Config{IdentitySecret: "test-kyc-identity-secret-32-chars!!"})
	_, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, cfRef, "DIGILOCKER_VERIFICATION_SUCCESS", "AUTHENTICATED", "webhook")
	if err == nil || !strings.Contains(err.Error(), "load tenant name") {
		t.Fatalf("expected fail-closed load tenant name error, got %v", err)
	}
	if repo.verification.Status != domain.KYCStatusPending {
		t.Fatalf("expected verification to remain pending on transient GetTenantName error, got %s", repo.verification.Status)
	}
}
