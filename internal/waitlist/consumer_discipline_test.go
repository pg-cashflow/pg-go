package waitlist

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type panicTenantLookup struct {
	called chan struct{}
}

func (p *panicTenantLookup) GetByID(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	close(p.called)
	panic("simulated tenant lookup panic")
}

type deadlineCaptureTenantLookup struct {
	hasDeadline chan bool
}

func (d *deadlineCaptureTenantLookup) GetByID(ctx context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	_, ok := ctx.Deadline()
	d.hasDeadline <- ok
	return nil, nil
}

func TestWaitlistEventConsumer_ProcessEventAsync_BoundedContextAndPanicRecovery(t *testing.T) {
	tid := uuid.New()
	evt := domain.Event{
		EventType: domain.EvtTenantVacated,
		TenantID:  &tid,
	}

	t.Run("passes context with deadline", func(t *testing.T) {
		lookup := &deadlineCaptureTenantLookup{hasDeadline: make(chan bool, 1)}
		c := NewEventConsumer(&Service{}, lookup, slog.Default())
		c.ProcessEventAsync(evt)

		select {
		case ok := <-lookup.hasDeadline:
			if !ok {
				t.Fatalf("expected ProcessEventAsync to pass a context with a deadline, got unbounded context")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ProcessEventAsync")
		}
	})

	t.Run("recovers panic without crashing process", func(t *testing.T) {
		lookup := &panicTenantLookup{called: make(chan struct{})}
		c := NewEventConsumer(&Service{}, lookup, nil)
		c.ProcessEventAsync(evt)

		select {
		case <-lookup.called:
			// Panic was triggered inside goroutine and recovered cleanly.
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for panicTenantLookup to be called")
		}
	})
}
