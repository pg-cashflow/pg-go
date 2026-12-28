package waitlist

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

const asyncConsumerTimeout = 30 * time.Second

type TenantRoomLookup interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Tenant, error)
}

type EventConsumer struct {
	svc     *Service
	tenants TenantRoomLookup
	logger  *slog.Logger
}

func NewEventConsumer(svc *Service, tenants TenantRoomLookup, logger *slog.Logger) *EventConsumer {
	return &EventConsumer{svc: svc, tenants: tenants, logger: logger}
}

func (c *EventConsumer) ProcessEvent(ctx context.Context, e domain.Event) error {
	if c.svc == nil || c.tenants == nil || e.EventType != domain.EvtTenantVacated || e.TenantID == nil {
		return nil
	}
	logger := c.logger
	if logger == nil {
		logger = slog.Default()
	}
	// Prefer narrow projection (id, property_id, room_id) when implemented by repository.
	type vacatedTenantRoomLookup interface {
		GetVacatedTenantRoom(ctx context.Context, id uuid.UUID) (*domain.Tenant, error)
	}
	var (
		t   *domain.Tenant
		err error
	)
	if narrow, ok := c.tenants.(vacatedTenantRoomLookup); ok {
		t, err = narrow.GetVacatedTenantRoom(ctx, *e.TenantID)
	} else {
		t, err = c.tenants.GetByID(ctx, *e.TenantID)
	}
	if err != nil || t == nil || t.RoomID == nil {
		return nil
	}
	if err := c.svc.TryOfferAfterVacate(ctx, t.PropertyID, *t.RoomID); err != nil {
		logger.Warn("waitlist vacate offer failed", "tenant_id", e.TenantID, "err", err)
	}
	return nil
}

func (c *EventConsumer) ProcessEventAsync(e domain.Event) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger := c.logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.Error("waitlist async consumer panic recovered", "event_type", e.EventType, "panic", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), asyncConsumerTimeout)
		defer cancel()
		_ = c.ProcessEvent(ctx, e)
	}()
}
