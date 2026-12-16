package gamification

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type u01EventRecorder struct {
	events []domain.Event
}

func (r *u01EventRecorder) Publish(_ context.Context, ev domain.Event) error {
	r.events = append(r.events, ev)
	return nil
}

func TestU01_ResolveHazard_RejectsDuplicateAndPublishesOnce(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	hzID := uuid.New()
	resolverA := uuid.New()
	resolverB := uuid.New()

	store := newF1F2MemStore()
	store.hazards[hzID] = domain.HazardReport{
		ID:                 hzID,
		PropertyID:         propID,
		ReportedByTenantID: uuid.New(),
		Category:           "electrical",
		Description:        "Sparking switchboard",
		Status:             "open",
		PointsAwarded:      true,
	}
	pub := &u01EventRecorder{}
	svc := NewService(store, &memTenantRepo{}, &noopDueWriter{}, pub, NewBlobStore())

	if err := svc.ResolveHazard(ctx, propID, hzID, resolverA, "resolved"); err != nil {
		t.Fatalf("first ResolveHazard failed: %v", err)
	}
	err := svc.ResolveHazard(ctx, propID, hzID, resolverB, "resolved")
	if !errors.Is(err, domain.ErrHazardAlreadyResolved) {
		t.Fatalf("U-01: expected ErrHazardAlreadyResolved on second resolve, got %v", err)
	}

	resolvedEvents := 0
	for _, ev := range pub.events {
		if ev.EventType == domain.EvtHazardResolved {
			resolvedEvents++
		}
	}
	if resolvedEvents != 1 {
		t.Fatalf("U-01: expected EvtHazardResolved published exactly once, got %d", resolvedEvents)
	}
}
