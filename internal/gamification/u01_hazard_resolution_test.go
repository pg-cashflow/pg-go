package gamification

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type u01EventRecorder struct {
	events []domain.Event
}

func (r *u01EventRecorder) Publish(_ context.Context, ev domain.Event) error {
	r.events = append(r.events, ev)
	return nil
}

type u01DurableStore struct {
	*f1f2MemStore
	domainEvents   []domain.Event
	outboxEvents   []domain.OutboxEvent
	domainEventErr error
	outboxErr      error
}

func newU01DurableStore() *u01DurableStore {
	return &u01DurableStore{f1f2MemStore: newF1F2MemStore()}
}

func (s *u01DurableStore) InsertDomainEventTx(_ context.Context, _ pgx.Tx, evt *domain.Event) error {
	if s.domainEventErr != nil {
		return s.domainEventErr
	}
	s.domainEvents = append(s.domainEvents, *evt)
	return nil
}

func (s *u01DurableStore) InsertNotificationOutboxTx(_ context.Context, _ pgx.Tx, evt *domain.OutboxEvent) error {
	if s.outboxErr != nil {
		return s.outboxErr
	}
	s.outboxEvents = append(s.outboxEvents, *evt)
	return nil
}

func TestU01_ResolveHazard_RejectsDuplicateAndPersistsEventAndOutboxOnce(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	hzID := uuid.New()
	resolverA := uuid.New()
	resolverB := uuid.New()

	store := newU01DurableStore()
	store.hazards[hzID] = domain.HazardReport{
		ID:                 hzID,
		PropertyID:         propID,
		ReportedByTenantID: tenantID,
		Category:           "electrical",
		Description:        "Sparking switchboard",
		Status:             "open",
		PointsAwarded:      true,
	}
	svc := NewService(store, &memTenantRepo{}, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())

	if err := svc.ResolveHazardWithRole(ctx, propID, hzID, resolverA, "owner", "resolved"); err != nil {
		t.Fatalf("first ResolveHazard failed: %v", err)
	}
	err := svc.ResolveHazardWithRole(ctx, propID, hzID, resolverB, "owner", "resolved")
	if !errors.Is(err, domain.ErrHazardAlreadyResolved) {
		t.Fatalf("U-01: expected ErrHazardAlreadyResolved on second resolve, got %v", err)
	}

	if len(store.domainEvents) != 1 || store.domainEvents[0].EventType != domain.EvtHazardResolved {
		t.Fatalf("U-01: expected 1 EvtHazardResolved domain event, got %+v", store.domainEvents)
	}
	if store.domainEvents[0].TenantID == nil || *store.domainEvents[0].TenantID != tenantID {
		t.Fatalf("U-01: expected domain event tenant_id=%s, got %v", tenantID, store.domainEvents[0].TenantID)
	}
	if len(store.outboxEvents) != 1 || store.outboxEvents[0].EventType != string(domain.EvtHazardResolved) {
		t.Fatalf("U-01: expected 1 outbox event, got %+v", store.outboxEvents)
	}
	if store.outboxEvents[0].ActorRole != "owner" || store.outboxEvents[0].DedupKey == nil || *store.outboxEvents[0].DedupKey != "hazard.resolved:"+hzID.String() {
		t.Fatalf("U-01: unexpected outbox metadata: %+v", store.outboxEvents[0])
	}
}

func TestU01_ResolveHazard_EventOrOutboxFailure_ReturnsErrorAndRejectedEmitsNoEvent(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	mgrID := uuid.New()

	t.Run("domain event failure returns error", func(t *testing.T) {
		hzID := uuid.New()
		store := newU01DurableStore()
		store.domainEventErr = errors.New("events insert failed")
		store.hazards[hzID] = domain.HazardReport{ID: hzID, PropertyID: propID, ReportedByTenantID: tenantID, Status: "open"}
		svc := NewService(store, &memTenantRepo{}, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())

		if err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved"); err == nil {
			t.Fatal("expected error when InsertDomainEventTx fails")
		}
		if len(store.outboxEvents) != 0 {
			t.Fatalf("outbox should not be written when domain event insert fails")
		}
	})

	t.Run("outbox failure returns error", func(t *testing.T) {
		hzID := uuid.New()
		store := newU01DurableStore()
		store.outboxErr = errors.New("outbox insert failed")
		store.hazards[hzID] = domain.HazardReport{ID: hzID, PropertyID: propID, ReportedByTenantID: tenantID, Status: "open"}
		svc := NewService(store, &memTenantRepo{}, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())

		if err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved"); err == nil {
			t.Fatal("expected error when InsertNotificationOutboxTx fails")
		}
	})

	t.Run("rejected hazard emits no EvtHazardResolved", func(t *testing.T) {
		hzID := uuid.New()
		store := newU01DurableStore()
		store.hazards[hzID] = domain.HazardReport{ID: hzID, PropertyID: propID, ReportedByTenantID: tenantID, Status: "open"}
		svc := NewService(store, &memTenantRepo{}, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())

		if err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "rejected"); err != nil {
			t.Fatalf("ResolveHazard rejected failed: %v", err)
		}
		if len(store.domainEvents) != 0 || len(store.outboxEvents) != 0 {
			t.Fatalf("rejected hazard must not emit EvtHazardResolved")
		}
	})

	t.Run("missing reporter tenant fails explicitly", func(t *testing.T) {
		hzID := uuid.New()
		store := newU01DurableStore()
		store.hazards[hzID] = domain.HazardReport{ID: hzID, PropertyID: propID, ReportedByTenantID: uuid.Nil, Status: "open"}
		svc := NewService(store, &memTenantRepo{}, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())

		if err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved"); err == nil {
			t.Fatal("expected explicit error when reported_by_tenant_id is missing")
		}
	})
}
