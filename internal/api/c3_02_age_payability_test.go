package api

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestC302_TenantPayability_AgeAndGuardianInvariants(t *testing.T) {
	now := time.Now().UTC()
	h := &Handlers{
		Deps: Deps{
			KYCSvc: &fakeKYCSvc{
				canTenantPayFn: func(_ context.Context, _ uuid.UUID) (bool, error) {
					return true, nil
				},
			},
		},
	}

	t.Run("UnknownAge_BlockedWithAgeVerificationRequired", func(t *testing.T) {
		tenant := &domain.Tenant{
			ID:           uuid.New(),
			Status:       domain.TenantStatusActive,
			MajorityDate: nil,
		}
		ok, reason, err := h.tenantPayability(context.Background(), tenant)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok || reason != "AGE_VERIFICATION_REQUIRED" {
			t.Fatalf("expected (false, AGE_VERIFICATION_REQUIRED), got (%v, %q)", ok, reason)
		}
	})

	t.Run("MinorBlockedWhenFeatureDisabled", func(t *testing.T) {
		futureMD := now.AddDate(2, 0, 0)
		verifiedAt := now.Add(-time.Hour)
		minor := &domain.Tenant{
			ID:                        uuid.New(),
			Status:                    domain.TenantStatusActive,
			MajorityDate:              &futureMD,
			GuardianConsentVerifiedAt: &verifiedAt,
		}
		ok, reason, err := h.tenantPayability(context.Background(), minor)
		if err != nil || ok || reason != "MINOR_NOT_SUPPORTED" {
			t.Fatalf("expected minor to be blocked with MINOR_NOT_SUPPORTED when FeatureMinorOnboarding=false, got (%v, %q, %v)", ok, reason, err)
		}
	})

	t.Run("GuardianApproval_DoesNotBypassMinorStatus", func(t *testing.T) {
		hEnabled := &Handlers{
			Deps: Deps{
				FeatureMinorOnboarding: true,
				KYCSvc:                 h.KYCSvc,
			},
		}
		futureMD := now.AddDate(2, 0, 0)
		verifiedAt := now.Add(-time.Hour)
		minor := &domain.Tenant{
			ID:                        uuid.New(),
			Status:                    domain.TenantStatusActive,
			MajorityDate:              &futureMD,
			GuardianConsentVerifiedAt: &verifiedAt,
		}
		if minor.AgeStatus(now) != domain.AgeStateMinor {
			t.Fatalf("expected minor to remain AgeStateMinor even with guardian consent, got %s", minor.AgeStatus(now))
		}
		if minor.GamificationActive(now) {
			t.Fatal("expected minor with guardian consent NOT to bypass minor gamification restriction")
		}
		ok, reason, err := hEnabled.tenantPayability(context.Background(), minor)
		if err != nil || !ok || reason != "" {
			t.Fatalf("expected minor with verified guardian consent to be payable when FeatureMinorOnboarding=true, got (%v, %q, %v)", ok, reason, err)
		}
	})
}
