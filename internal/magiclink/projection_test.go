package magiclink

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type narrowTenantMock struct {
	getByIDCalled bool
	narrowCalled  bool
	tenant        *domain.Tenant
}

func (m *narrowTenantMock) GetByID(context.Context, uuid.UUID) (*domain.Tenant, error) {
	m.getByIDCalled = true
	return m.tenant, nil
}

func (m *narrowTenantMock) GetMagicLinkTenantDisplay(context.Context, uuid.UUID) (*domain.Tenant, error) {
	m.narrowCalled = true
	return m.tenant, nil
}

func TestResolveToken_PrefersNarrowTenantDisplayProjection(t *testing.T) {
	raw := "raw-token-narrow-test"
	secret := "test-secret"
	dueID := uuid.New()
	propID := uuid.New()
	tenantID := uuid.New()
	room := "204"
	phone := "+919876543210"

	tokRepo := &mockTokenRepo{
		tokens: map[string]*domain.PaymentToken{
			HashToken(secret, raw): {
				ID:        uuid.New(),
				DueID:     dueID,
				TokenHash: HashToken(secret, raw),
				ExpiresAt: time.Now().UTC().Add(time.Hour),
			},
		},
	}
	dueRepo := &mockDueRepo{
		dues: map[uuid.UUID]*domain.Due{
			dueID: {ID: dueID, PropertyID: propID, TenantID: tenantID, Amount: 500000, Status: domain.DueStatusPending},
		},
	}
	propRepo := &mockPropertyRepo{
		props: map[uuid.UUID]*domain.Property{
			propID: {ID: propID, Name: "Test PG", OwnerName: "Owner", UPIVPA: "o@upi", PaymentMode: "manual"},
		},
	}
	tenantRepo := &narrowTenantMock{
		tenant: &domain.Tenant{ID: tenantID, Name: "Ravi", RoomNumber: &room, Phone: &phone},
	}

	svc := NewService(tokRepo, dueRepo, propRepo, tenantRepo, secret)
	view, err := svc.ResolveToken(context.Background(), raw)
	if err != nil {
		t.Fatalf("ResolveToken failed: %v", err)
	}
	if !tenantRepo.narrowCalled {
		t.Fatal("expected ResolveToken to use GetMagicLinkTenantDisplay narrow projection")
	}
	if tenantRepo.getByIDCalled {
		t.Fatal("expected ResolveToken NOT to call full GetByID when narrow projection is available")
	}
	if view.TenantName != "Ravi" || view.TenantPhone != phone || view.RoomNumber == nil || *view.RoomNumber != room {
		t.Fatalf("unexpected DueView tenant display fields: %+v", view)
	}
}
