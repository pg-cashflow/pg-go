package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestC3BE05_GuardianConsentReviewBlockedWhenFeatureDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	tenantID := uuid.New()
	h := &Handlers{Deps: Deps{FeatureMinorOnboarding: false}}

	r := gin.New()
	authMW := func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: uuid.New(), Role: domain.RoleOwner, PropertyID: &propID})
		c.Next()
	}
	r.POST("/owner/tenants/:id/kyc/guardian-consent/approve", authMW, h.OwnerApproveGuardianConsent)
	r.POST("/owner/tenants/:id/kyc/guardian-consent/reject", authMW, h.OwnerRejectGuardianConsent)

	for _, path := range []string{
		"/owner/tenants/" + tenantID.String() + "/kyc/guardian-consent/approve",
		"/owner/tenants/" + tenantID.String() + "/kyc/guardian-consent/reject",
	} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{"reason":"test"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403 Forbidden when FEATURE_MINOR_ONBOARDING=false, got %d: %s", path, w.Code, w.Body.String())
		}
		if !bytes.Contains(w.Body.Bytes(), []byte("MINOR_NOT_SUPPORTED")) {
			t.Fatalf("%s: expected MINOR_NOT_SUPPORTED code, got %s", path, w.Body.String())
		}
	}
}
