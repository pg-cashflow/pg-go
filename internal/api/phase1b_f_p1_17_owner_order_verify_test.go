package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestPhase1B_F_P1_17_OwnerOrderPayVerify_SingleValidJSONResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()

	t.Run("owner request returns 200 OK with single valid JSON body (no 403 double-write)", func(t *testing.T) {
		h := &Handlers{}
		r := gin.New()
		r.POST("/api/owner/payments/orders/:order_id/verify", func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{
				UserID:     ownerID,
				PropertyID: &propID,
				Role:       domain.RoleOwner,
			})
			h.TenantOrderPayVerify(c)
		})

		req := httptest.NewRequest(http.MethodPost, "/api/owner/payments/orders/order_test_123/verify", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK for owner order verify, got %d (body=%s)", w.Code, w.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("expected single valid JSON body, got unmarshal error %v (raw=%s)", err, w.Body.String())
		}
		if payload["status"] != "PENDING" {
			t.Fatalf("expected status=PENDING, got %v", payload["status"])
		}
	})

	t.Run("revoked tenant without ContextTenantKey returns 403 Forbidden with single valid JSON", func(t *testing.T) {
		h := &Handlers{}
		r := gin.New()
		r.POST("/api/tenant/payments/orders/:order_id/verify", func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{
				UserID:     tenantID,
				PropertyID: &propID,
				Role:       domain.RoleTenant,
			})
			h.TenantOrderPayVerify(c)
		})

		req := httptest.NewRequest(http.MethodPost, "/api/tenant/payments/orders/order_test_123/verify", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden for revoked tenant, got %d (body=%s)", w.Code, w.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("expected single valid JSON body, got unmarshal error %v (raw=%s)", err, w.Body.String())
		}
	})

	t.Run("authenticated tenant with ContextTenantKey returns 200 OK with single valid JSON", func(t *testing.T) {
		h := &Handlers{}
		r := gin.New()
		r.POST("/api/tenant/payments/orders/:order_id/verify", func(c *gin.Context) {
			c.Set(auth.ContextTenantKey, &domain.Tenant{ID: tenantID, PropertyID: propID})
			h.TenantOrderPayVerify(c)
		})

		req := httptest.NewRequest(http.MethodPost, "/api/tenant/payments/orders/order_test_123/verify", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK for tenant order verify, got %d (body=%s)", w.Code, w.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("expected single valid JSON body, got unmarshal error %v (raw=%s)", err, w.Body.String())
		}
	})
}
