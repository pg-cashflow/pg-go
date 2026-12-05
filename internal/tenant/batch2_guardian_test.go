package tenant

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
)

type batch2TenantRepoStub struct {
	Repository
	t *domain.Tenant
}

func (r *batch2TenantRepoStub) GetByID(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	return r.t, nil
}

func (r *batch2TenantRepoStub) Update(_ context.Context, t *domain.Tenant) error {
	r.t = t
	return nil
}

func TestBatch2_C303_AssignTermsBlocksMinorWithoutGuardianApproval(t *testing.T) {
	futureMajority := time.Now().UTC().AddDate(2, 0, 0)
	minor := &domain.Tenant{
		ID:           uuid.New(),
		PropertyID:   uuid.New(),
		Name:         "Minor Tenant",
		Status:       domain.TenantStatusPendingAllocation,
		MajorityDate: &futureMajority,
	}
	repo := &batch2TenantRepoStub{t: minor}
	svc := NewService(repo, nil, nil, events.NoopPublisher{})

	room := "101"
	_, err := svc.AssignTerms(context.Background(), minor.ID, &room, 1000000, 5, 1000000, 30)
	if !errors.Is(err, ErrGuardianApprovalRequired) {
		t.Fatalf("C3-03: expected ErrGuardianApprovalRequired for minor without guardian consent, got %v", err)
	}
	if repo.t.Status != domain.TenantStatusPendingAllocation {
		t.Fatalf("C3-03: minor tenant status must remain pending_allocation, got %s", repo.t.Status)
	}

	// Positive control: once GuardianConsentVerifiedAt is set, AssignTerms succeeds
	now := time.Now().UTC()
	minor.GuardianConsentVerifiedAt = &now
	got, err := svc.AssignTerms(context.Background(), minor.ID, &room, 1000000, 5, 1000000, 30)
	if err != nil {
		t.Fatalf("C3-03 positive control: expected AssignTerms to succeed with guardian approval, got %v", err)
	}
	if got.Status != domain.TenantStatusActive {
		t.Fatalf("expected active status, got %s", got.Status)
	}
}
