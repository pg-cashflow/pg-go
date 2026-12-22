package waitlist

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type narrowWaitlistTenantMock struct {
	getByIDCalled bool
	narrowCalled  bool
	tenant        *domain.Tenant
}

func (m *narrowWaitlistTenantMock) GetByID(context.Context, uuid.UUID) (*domain.Tenant, error) {
	m.getByIDCalled = true
	return m.tenant, nil
}

func (m *narrowWaitlistTenantMock) GetVacatedTenantRoom(context.Context, uuid.UUID) (*domain.Tenant, error) {
	m.narrowCalled = true
	return m.tenant, nil
}

func TestWaitlistConsumer_PrefersNarrowTenantRoomProjection(t *testing.T) {
	tenantID := uuid.New()
	propID := uuid.New()
	mock := &narrowWaitlistTenantMock{
		tenant: &domain.Tenant{ID: tenantID, PropertyID: propID, RoomID: nil},
	}
	consumer := NewEventConsumer(&Service{}, mock, nil)
	err := consumer.ProcessEvent(context.Background(), domain.Event{
		EventType: domain.EvtTenantVacated,
		TenantID:  &tenantID,
	})
	if err != nil {
		t.Fatalf("ProcessEvent returned unexpected error: %v", err)
	}
	if !mock.narrowCalled {
		t.Fatal("expected ProcessEvent to call GetVacatedTenantRoom narrow projection")
	}
	if mock.getByIDCalled {
		t.Fatal("expected ProcessEvent NOT to call full GetByID when narrow projection is available")
	}
}
