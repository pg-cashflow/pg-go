package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// KYCOnboardingGateState reads the latest KYC state and distinguishes a genuine
// onboarding denial from an unavailable KYC repository. Manual review passes the
// onboarding gate but never satisfies the separate payment eligibility check.
func (h *Handlers) KYCOnboardingGateState(ctx context.Context, tenantID uuid.UUID) (verified, gatePassed bool, err error) {
	if h.KYCSvc == nil {
		return false, false, errors.New("kyc service not configured")
	}
	ver, _, err := h.KYCSvc.GetStatus(ctx, tenantID)
	if err != nil {
		return false, false, err
	}
	if ver == nil {
		return false, false, nil
	}
	verified = ver.Status == domain.KYCStatusVerified
	gatePassed = verified || ver.Status == domain.KYCStatusPendingManualReview
	return verified, gatePassed, nil
}

// RequireKYCVerified returns a middleware that requires the authenticated tenant
// to have completed KYC verification (or have owner override enabled during manual review).
func (h *Handlers) RequireKYCVerified() gin.HandlerFunc {
	return func(c *gin.Context) {
		t := tenantFromContext(c)
		if t == nil {
			return
		}
		if h.KYCSvc == nil {
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "KYC service is temporarily unavailable", apierr.Code("service.unavailable"))
			return
		}
		canPay, err := h.KYCSvc.CanTenantPay(c.Request.Context(), t.ID)
		if err != nil {
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "KYC eligibility is temporarily unavailable", apierr.Code("service.unavailable"))
			return
		}
		if !canPay {
			apierr.Abort(c, http.StatusForbidden, "kyc verification required", apierr.CodeAuthForbidden)
			return
		}
		c.Next()
	}
}

// RequireKYCIfPolicyEnforced enforces KYC verification unconditionally because KYC before payment
// is mandatory platform-wide. It delegates to RequireKYCVerified (fail-closed).
func (h *Handlers) RequireKYCIfPolicyEnforced() gin.HandlerFunc {
	return h.RequireKYCVerified()
}

// RequireKYCOnboardingPassed blocks tenant data routes until the tenant has completed their
// part of identity verification (verified, or pending owner review). It uses the same rule
// that yields the kyc_required onboarding stage, so the server and the dashboard gate agree.
// Missing tenant context is forbidden; missing KYC configuration and status lookup
// failures are retryable service errors rather than ordinary KYC denials.
func (h *Handlers) RequireKYCOnboardingPassed() gin.HandlerFunc {
	return func(c *gin.Context) {
		v, ok := c.Get(auth.ContextTenantKey)
		t, isTenant := v.(*domain.Tenant)
		if !ok || !isTenant || t == nil {
			apierr.Abort(c, http.StatusForbidden, "access revoked", apierr.CodeAuthAccessRevoked)
			return
		}
		_, gatePassed, err := h.KYCOnboardingGateState(c.Request.Context(), t.ID)
		if err != nil {
			c.Header("Retry-After", "3")
			apierr.Abort(c, http.StatusServiceUnavailable, "KYC status is temporarily unavailable", apierr.Code("service.unavailable"))
			return
		}
		if !gatePassed {
			apierr.Abort(c, http.StatusForbidden, "kyc verification required", apierr.CodeAuthForbidden)
			return
		}
		c.Next()
	}
}
