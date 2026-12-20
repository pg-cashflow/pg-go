package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubScopedIDPhotoStore struct {
	stubTenantStoreForKYC
	scopedCalled bool
	photo        []byte
}

func (s *stubScopedIDPhotoStore) GetIDPhotoForProperty(_ context.Context, propID, id uuid.UUID) ([]byte, error) {
	s.scopedCalled = true
	if s.tenant != nil && s.tenant.ID == id && s.tenant.PropertyID == propID && s.tenant.Status != domain.TenantStatusVacated && len(s.photo) > 0 {
		return s.photo, nil
	}
	return nil, errors.New("no rows")
}

func TestTenantIDPhoto_DeniesVacatedTenant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pid := uuid.New()
	tid := uuid.New()
	store := &stubScopedIDPhotoStore{
		stubTenantStoreForKYC: stubTenantStoreForKYC{
			tenant: &domain.Tenant{
				ID:         tid,
				PropertyID: pid,
				Status:     domain.TenantStatusVacated,
			},
		},
		photo: []byte{0xFF, 0xD8, 0xFF, 0xE0},
	}
	h := &Handlers{Deps: Deps{TenantStore: store}}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(auth.ContextClaimsKey, &auth.Claims{
			UserID:     uuid.New(),
			Role:       domain.RoleOwner,
			PropertyID: &pid,
		})
		c.Next()
	})
	r.GET("/owner/tenants/:id/id-photo", h.TenantIDPhoto)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/owner/tenants/"+tid.String()+"/id-photo", nil)
	r.ServeHTTP(w, req)

	if !store.scopedCalled {
		t.Fatal("expected single scoped GetIDPhotoForProperty query to be used")
	}
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for vacated tenant photo, got %d", w.Code)
	}
}
