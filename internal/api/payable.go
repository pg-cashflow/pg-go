package api

import (
	"context"
	"fmt"
	"time"

	"github.com/pg-cashflow/pg-go/internal/domain"
)

// tenantPayability evaluates whether a tenant can pay and returns a typed,
// user-actionable availability_status reason when blocked (never leaking PII).
func (h *Handlers) tenantPayability(ctx context.Context, t *domain.Tenant) (bool, string, error) {
	if t == nil {
		return false, "TEMPORARILY_UNAVAILABLE", nil
	}
	age := t.AgeStatus(time.Now().UTC())
	switch age {
	case domain.AgeStateMinor:
		// C3-MINOR-01: Adult-only launch gate. Unless FEATURE_MINOR_ONBOARDING is
		// explicitly enabled after DPDP Rule 10 guardian verification is verified,
		// minor payment access is strictly blocked server-side while preserving records.
		if !h.FeatureMinorOnboarding {
			return false, "MINOR_NOT_SUPPORTED", nil
		}
		// Minor requires explicit reviewer-approved guardian consent (guardian_consent_verified_at != nil).
		// Submission method/reference is audit metadata; approval timestamp is the single source of truth.
		if t.GuardianConsentVerifiedAt == nil {
			return false, "GUARDIAN_CONSENT_REQUIRED", nil
		}
	case domain.AgeStateUnknown:
		// KYC-05: Unknown age must not be treated as adult.
		// If DOB / MajorityDate is missing, payment is blocked pending age verification.
		return false, "AGE_VERIFICATION_REQUIRED", nil
	case domain.AgeStateAdult:
		// Adult is eligible to proceed to property KYC check
	}
	// KYC is mandatory platform-wide before payment.
	// Fail-closed: if the KYC service is unconfigured or unavailable, payment is blocked.
	if h.KYCSvc == nil {
		return false, "TEMPORARILY_UNAVAILABLE", fmt.Errorf("KYC service not configured")
	}
	kycVerified, err := h.KYCSvc.CanTenantPay(ctx, t.ID)
	if err != nil {
		return false, "TEMPORARILY_UNAVAILABLE", fmt.Errorf("check tenant payment eligibility: %w", err)
	}
	if !t.Payable(true, kycVerified) {
		return false, "KYC_REQUIRED", nil
	}
	return true, "", nil
}
