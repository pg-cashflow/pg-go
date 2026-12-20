package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubManagerMFAUserLookup struct {
	user          *domain.User
	elevated      bool
	elevatedFresh bool
	err           error
	supportsFresh bool
}

func (s *stubManagerMFAUserLookup) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	return s.user, nil
}

func (s *stubManagerMFAUserLookup) IsFamilyMFAElevated(_ context.Context, _, _ uuid.UUID) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.elevated, nil
}

type stubFreshManagerMFAUserLookup struct {
	stubManagerMFAUserLookup
}

func (s *stubFreshManagerMFAUserLookup) IsFamilyMFAElevatedWithin(_ context.Context, _, _ uuid.UUID, maxAge time.Duration) (bool, error) {
	if maxAge != ManagerSensitiveMFAElevationTTL {
		return false, errors.New("unexpected maxAge")
	}
	if s.err != nil {
		return false, s.err
	}
	return s.elevatedFresh, nil
}

type stubDynamicCapabilityChecker struct {
	grants map[string]bool
}

func (c *stubDynamicCapabilityChecker) HasActive(_ context.Context, _, _ uuid.UUID, capability string) (bool, error) {
	return c.grants[capability], nil
}

func TestManagerSensitiveMFAPolicy_RoleHelpers(t *testing.T) {
	if !RequiresGlobalMFA(domain.RoleOwner) || !RequiresGlobalMFA(domain.RolePlatformOps) {
		t.Fatal("owner and platform_ops must require global MFA")
	}
	if RequiresGlobalMFA(domain.RoleManager) || RequiresGlobalMFA(domain.RoleTenant) {
		t.Fatal("manager and tenant must not require global MFA")
	}
	if IsPrivilegedRole(domain.RoleManager) {
		t.Fatal("IsPrivilegedRole must exclude manager under A2-04")
	}
	for _, r := range []domain.Role{domain.RoleOwner, domain.RoleManager, domain.RolePlatformOps} {
		if !CanEnrollMFA(r) {
			t.Fatalf("expected CanEnrollMFA(%s) == true", r)
		}
	}
	if CanEnrollMFA(domain.RoleTenant) {
		t.Fatal("tenant must not be able to enroll privileged MFA")
	}
	if mfaElevationTTLForRole(domain.RoleManager) != 15*time.Minute {
		t.Fatalf("expected 15m elevation TTL for manager, got %v", mfaElevationTTLForRole(domain.RoleManager))
	}
	if mfaElevationTTLForRole(domain.RoleOwner) != RefreshTokenTTL {
		t.Fatalf("expected RefreshTokenTTL for owner, got %v", mfaElevationTTLForRole(domain.RoleOwner))
	}
}

func TestManagerSensitiveMFA_TenCaseRegressionSuite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	mgrID := uuid.New()
	famID := uuid.New()

	mgrUser := &domain.User{ID: mgrID, Role: domain.RoleManager, PropertyID: &propID}
	makeRouter := func(users UserLookup, caps CapabilityChecker) *gin.Engine {
		r := gin.New()
		injectClaims := func(role domain.Role, uid uuid.UUID, fid *uuid.UUID, mfaVerified bool) gin.HandlerFunc {
			return func(c *gin.Context) {
				c.Set(ContextClaimsKey, &Claims{
					UserID:      uid,
					Role:        role,
					PropertyID:  &propID,
					FamilyID:    fid,
					MFAVerified: mfaVerified,
				})
				c.Next()
			}
		}
		// Non-sensitive operational routes (attendance, inspections)
		r.POST("/attendance", injectClaims(domain.RoleManager, mgrID, &famID, false), RequireCapability("attendance.mark", caps), func(c *gin.Context) {
			c.Status(http.StatusOK)
		})
		r.POST("/inspections", injectClaims(domain.RoleManager, mgrID, &famID, false), RequireCapability("inspections.write", caps), func(c *gin.Context) {
			c.Status(http.StatusOK)
		})
		// Sensitive financial route (expenses.post)
		r.POST("/expenses", injectClaims(domain.RoleManager, mgrID, &famID, false), RequireCapability("expenses.post", caps), RequireManagerSensitiveMFA(users), func(c *gin.Context) {
			c.Status(http.StatusOK)
		})
		return r
	}

	req := func(r *gin.Engine, method, path string) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code
	}

	// 1 & 2. Attendance-only & inspection-only manager without TOTP -> 200
	opsCaps := &stubDynamicCapabilityChecker{grants: map[string]bool{
		"attendance.mark":   true,
		"inspections.write": true,
	}}
	rOps := makeRouter(&stubFreshManagerMFAUserLookup{stubManagerMFAUserLookup: stubManagerMFAUserLookup{user: mgrUser, elevatedFresh: false}}, opsCaps)
	if code := req(rOps, http.MethodPost, "/attendance"); code != http.StatusOK {
		t.Fatalf("case 1 (attendance without TOTP): expected 200, got %d", code)
	}
	if code := req(rOps, http.MethodPost, "/inspections"); code != http.StatusOK {
		t.Fatalf("case 2 (inspections without TOTP): expected 200, got %d", code)
	}

	// 3. Sensitive manager without elevation -> 403
	finCaps := &stubDynamicCapabilityChecker{grants: map[string]bool{"expenses.post": true}}
	rNoElev := makeRouter(&stubFreshManagerMFAUserLookup{stubManagerMFAUserLookup: stubManagerMFAUserLookup{user: mgrUser, elevated: false, elevatedFresh: false}}, finCaps)
	if code := req(rNoElev, http.MethodPost, "/expenses"); code != http.StatusForbidden {
		t.Fatalf("case 3 (sensitive without elevation): expected 403, got %d", code)
	}

	// 4. Sensitive manager with valid fresh TOTP elevation (<=15m) -> 200
	rFresh := makeRouter(&stubFreshManagerMFAUserLookup{stubManagerMFAUserLookup: stubManagerMFAUserLookup{user: mgrUser, elevated: true, elevatedFresh: true}}, finCaps)
	if code := req(rFresh, http.MethodPost, "/expenses"); code != http.StatusOK {
		t.Fatalf("case 4 (sensitive with valid elevation): expected 200, got %d", code)
	}

	// 5. Elevation older than 15 minutes (legacy 30-day row) -> 403
	rStale := makeRouter(&stubFreshManagerMFAUserLookup{stubManagerMFAUserLookup: stubManagerMFAUserLookup{user: mgrUser, elevated: true, elevatedFresh: false}}, finCaps)
	if code := req(rStale, http.MethodPost, "/expenses"); code != http.StatusForbidden {
		t.Fatalf("case 5 (elevation older than 15m): expected 403, got %d", code)
	}

	// 6. MFA database unavailable -> 503
	rDBErr := makeRouter(&stubFreshManagerMFAUserLookup{stubManagerMFAUserLookup: stubManagerMFAUserLookup{user: mgrUser, err: errors.New("db down")}}, finCaps)
	if code := req(rDBErr, http.MethodPost, "/expenses"); code != http.StatusServiceUnavailable {
		t.Fatalf("case 6 (MFA DB error): expected 503, got %d", code)
	}

	// 7. MFA repository missing -> 503
	rNil := makeRouter(nil, finCaps)
	if code := req(rNil, http.MethodPost, "/expenses"); code != http.StatusServiceUnavailable {
		t.Fatalf("case 7 (nil MFA repo): expected 503, got %d", code)
	}

	// 7b. Legacy-only repo implementing MFAElevationLookup without MFAFreshElevationLookup -> 503
	rLegacyOnly := makeRouter(&stubManagerMFAUserLookup{user: mgrUser, elevated: true}, finCaps)
	if code := req(rLegacyOnly, http.MethodPost, "/expenses"); code != http.StatusServiceUnavailable {
		t.Fatalf("case 7b (legacy-only MFA repo without fresh check): expected 503, got %d", code)
	}

	// 8. Capability revoked during active elevated session -> 403 immediately
	finCaps.grants["expenses.post"] = false
	if code := req(rFresh, http.MethodPost, "/expenses"); code != http.StatusForbidden {
		t.Fatalf("case 8 (capability revoked mid-session): expected 403, got %d", code)
	}

	// 9. Capability granted during existing un-elevated session -> 403 step-up required immediately
	finCaps.grants["expenses.post"] = true
	if code := req(rNoElev, http.MethodPost, "/expenses"); code != http.StatusForbidden {
		t.Fatalf("case 9 (capability granted mid-session): expected 403 step-up required, got %d", code)
	}

	// 10. Owner and Platform Operations still require global MFA
	for _, role := range []domain.Role{domain.RoleOwner, domain.RolePlatformOps} {
		rGlobal := gin.New()
		rGlobal.GET("/protected", func(c *gin.Context) {
			claims := &Claims{UserID: uuid.New(), Role: role, MFAVerified: false}
			if requirePrivilegedMFA(c, claims) {
				c.Status(http.StatusOK)
			}
		})
		if code := req(rGlobal, http.MethodGet, "/protected"); code != http.StatusForbidden {
			t.Fatalf("case 10 (%s without MFA): expected 403, got %d", role, code)
		}
	}
}
