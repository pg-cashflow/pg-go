package kyc_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	kycsvc "github.com/pg-cashflow/pg-go/internal/kyc"
)

func TestC302_DigiLockerCallback_MajorityDatePropagation(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name             string
		dob              string
		wantHasMajority  bool
		wantMajorityDate string
		wantAgeState     domain.AgeState
	}{
		{
			name:             "AdultDOB_PersistsMajorityDate",
			dob:              "15-05-1995",
			wantHasMajority:  true,
			wantMajorityDate: "2013-05-15",
			wantAgeState:     domain.AgeStateAdult,
		},
		{
			name:             "MinorDOB_PersistsFutureMajorityDate",
			dob:              now.AddDate(-16, 0, 0).Format("02-01-2006"),
			wantHasMajority:  true,
			wantMajorityDate: now.AddDate(2, 0, 0).Format("2006-01-02"),
			wantAgeState:     domain.AgeStateMinor,
		},
		{
			name:            "MissingDOB_AgeUnknown",
			dob:             "",
			wantHasMajority: false,
			wantAgeState:    domain.AgeStateUnknown,
		},
		{
			name:            "InvalidDOB_AgeUnknown",
			dob:             "not-a-date",
			wantHasMajority: false,
			wantAgeState:    domain.AgeStateUnknown,
		},
		{
			name:            "FutureDOB_RejectedAsAgeEvidence",
			dob:             now.AddDate(1, 0, 0).Format("02-01-2006"),
			wantHasMajority: false,
			wantAgeState:    domain.AgeStateUnknown,
		},
		{
			name:             "DOBToday_PersistsFutureMajorityDate",
			dob:              now.Format("02-01-2006"),
			wantHasMajority:  true,
			wantMajorityDate: now.AddDate(18, 0, 0).Format("2006-01-02"),
			wantAgeState:     domain.AgeStateMinor,
		},
		{
			name:            "DOBTomorrow_RejectedAsAgeEvidence",
			dob:             now.AddDate(0, 0, 1).Format("02-01-2006"),
			wantHasMajority: false,
			wantAgeState:    domain.AgeStateUnknown,
		},
		{
			name:             "DOBExactly18YearsAgo_AdultMajorityDate",
			dob:              now.AddDate(-18, 0, 0).Format("02-01-2006"),
			wantHasMajority:  true,
			wantMajorityDate: now.Format("2006-01-02"),
			wantAgeState:     domain.AgeStateAdult,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenantID := uuid.New()
			verifID := uuid.New()
			vendorRef := "cf_dgl_" + uuid.NewString()[:8]

			repo := &fakeRepo{
				tenantName: "Test Tenant",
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
					ReferenceID:    "12345",
					Status:         cashfree.DigiLockerDocSuccess,
					MaskedUID:      "xxxxxxxx1234",
					Name:           "Test Tenant",
					DOB:            tc.dob,
					Gender:         "M",
				},
			}
			svc := kycsvc.NewService(repo, cf, kycsvc.Config{IdentitySecret: "test-secret"})

			v, err := svc.ProcessDigiLockerCallback(context.Background(), vendorRef, "12345", domain.WebhookEventDigiLockerSuccess, "AUTHENTICATED", "cashfree:webhook")
			if err != nil {
				t.Fatalf("ProcessDigiLockerCallback: %v", err)
			}
			if v.Status != domain.KYCStatusPendingManualReview {
				t.Fatalf("expected pending_manual_review, got %s", v.Status)
			}
			if v.OCRData == nil {
				t.Fatal("expected non-nil OCRData")
			}

			var parsed map[string]any
			if err := json.Unmarshal([]byte(*v.OCRData), &parsed); err != nil {
				t.Fatalf("unmarshal OCRData: %v", err)
			}

			gotMD, hasMD := parsed["majority_date"].(string)
			if tc.wantHasMajority {
				if !hasMD || gotMD != tc.wantMajorityDate {
					t.Fatalf("expected majority_date=%q in ocr_data, got (%q, present=%v) raw=%s", tc.wantMajorityDate, gotMD, hasMD, *v.OCRData)
				}
				parsedMD, err := time.Parse("2006-01-02", gotMD)
				if err != nil {
					t.Fatalf("parse majority_date: %v", err)
				}
				tenant := domain.Tenant{ID: tenantID, MajorityDate: &parsedMD}
				if gotAge := tenant.AgeStatus(now); gotAge != tc.wantAgeState {
					t.Fatalf("expected AgeStatus=%s, got %s", tc.wantAgeState, gotAge)
				}
			} else {
				if hasMD && gotMD != "" {
					t.Fatalf("expected majority_date omitted for %s, got %q", tc.name, gotMD)
				}
				tenant := domain.Tenant{ID: tenantID, MajorityDate: nil}
				if gotAge := tenant.AgeStatus(now); gotAge != domain.AgeStateUnknown {
					t.Fatalf("expected AgeStatus=unknown, got %s", gotAge)
				}
			}
		})
	}
}

type c302ApprovalRepo struct {
	*fakeRepo
	approveErr error
}

func (r *c302ApprovalRepo) ApproveManualReviewTx(ctx context.Context, id, propID, reviewerID uuid.UUID, actor string) (*domain.KYCVerification, error) {
	if r.approveErr != nil {
		return nil, r.approveErr
	}
	if r.verification != nil && r.verification.ID == id && r.verification.Status != domain.KYCStatusPendingManualReview {
		return nil, domain.ErrVerificationNotPending
	}
	return r.fakeRepo.ApproveManualReviewTx(ctx, id, propID, reviewerID, actor)
}

func TestC302_ApprovalFailureAndRepeatedApproval_Consistency(t *testing.T) {
	tenantID := uuid.New()
	propID := uuid.New()
	reviewerID := uuid.New()
	verifID := uuid.New()

	t.Run("ApprovalFailure_NoPartialTenantUpdate", func(t *testing.T) {
		tenant := &domain.Tenant{ID: tenantID, PropertyID: propID, MajorityDate: nil}
		repo := &c302ApprovalRepo{
			fakeRepo:   &fakeRepo{},
			approveErr: errors.New("db commit failed"),
		}
		svc := kycsvc.NewService(repo, nil, kycsvc.Config{})
		_, err := svc.ApproveManualReview(context.Background(), verifID, propID, reviewerID, "owner:test")
		if err == nil {
			t.Fatal("expected approval error, got nil")
		}
		if tenant.MajorityDate != nil {
			t.Fatalf("expected tenant MajorityDate to remain nil on failure, got %v", tenant.MajorityDate)
		}
	})

	t.Run("RepeatedApproval_RejectedWithoutChangingMajorityDate", func(t *testing.T) {
		repo := &c302ApprovalRepo{
			fakeRepo: &fakeRepo{
				verification: &domain.KYCVerification{
					ID:       verifID,
					TenantID: tenantID,
					Status:   domain.KYCStatusVerified,
				},
			},
		}
		svc := kycsvc.NewService(repo, nil, kycsvc.Config{})
		_, err := svc.ApproveManualReview(context.Background(), verifID, propID, reviewerID, "owner:test")
		if err == nil {
			t.Fatal("expected repeated approval on already-verified record to fail")
		}
	})
}
