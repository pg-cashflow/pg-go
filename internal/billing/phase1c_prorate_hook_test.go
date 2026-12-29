package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/billing"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
)

type memProrateDueRepo struct {
	dues map[uuid.UUID]*domain.Due
}

func (r *memProrateDueRepo) Create(_ context.Context, d *domain.Due) error {
	cp := *d
	r.dues[d.ID] = &cp
	return nil
}
func (r *memProrateDueRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	if d, ok := r.dues[id]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}
func (r *memProrateDueRepo) ListByTenant(_ context.Context, tenantID uuid.UUID) ([]domain.Due, error) {
	var out []domain.Due
	for _, d := range r.dues {
		if d.TenantID == tenantID {
			out = append(out, *d)
		}
	}
	return out, nil
}
func (r *memProrateDueRepo) ListByPropertyAndPeriod(_ context.Context, _ uuid.UUID, _ time.Time) ([]domain.Due, error) {
	return nil, nil
}
func (r *memProrateDueRepo) Update(_ context.Context, d *domain.Due) error {
	cp := *d
	r.dues[d.ID] = &cp
	return nil
}
func (r *memProrateDueRepo) HasOpenRentDue(_ context.Context, _ uuid.UUID) (bool, error) {
	return false, nil
}

type noopProratePub struct{}

func (noopProratePub) Publish(_ context.Context, _ domain.Event) error { return nil }

func TestPhase1C_F_P1_07_BillingProrateHookPassesPreProrationBalance(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)

	t.Run("overpaid partial due reverses only paid minus prorated", func(t *testing.T) {
		pid := uuid.New()
		tid := uuid.New()
		dueID := uuid.New()
		// 30-day period (Sep 1..Sep 30), vacate Sep 15 => 15/30 => prorated = 5,000.
		// Original = 10,000, paid = 8,000, remaining Amount = 2,000.
		// Overpaid excess = 8,000 - 5,000 = 3,000.
		repo := &memProrateDueRepo{dues: map[uuid.UUID]*domain.Due{
			dueID: {
				ID:             dueID,
				PropertyID:     pid,
				TenantID:       tid,
				Kind:           domain.DueKindRent,
				Status:         domain.DueStatusPartial,
				OriginalAmount: 10_000,
				Amount:         2_000,
				PeriodStart:    time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
				PeriodEnd:      time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC),
			},
		}}
		fMem := finance.NewMemoryStore()
		fSvc := finance.NewService(fMem, nil)
		fSvc.Now = func() time.Time { return now }

		bSvc := billing.NewService(repo, nil, noopProratePub{})
		bSvc.SetProrateHook(func(ctx context.Context, due *domain.Due, original, prorated int64) {
			if err := fSvc.MirrorProration(ctx, due, original, prorated); err != nil {
				t.Errorf("MirrorProration failed: %v", err)
			}
		})

		got, err := bSvc.Prorate(ctx, tid, time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
		if err != nil {
			t.Fatalf("Prorate failed: %v", err)
		}
		if got.Amount != 5_000 {
			t.Fatalf("expected updated due.Amount=5000, got %d", got.Amount)
		}
		rentDr, _, _ := fMem.SumAccount(ctx, pid, domain.AcctRentRevenue, time.Time{}, now.Add(time.Hour))
		if rentDr != 3_000 {
			t.Fatalf("expected AcctRentRevenue debit=3000 (paid 8000 - prorated 5000), got %d", rentDr)
		}
	})

	t.Run("underpaid partial due posts zero reversal", func(t *testing.T) {
		pid := uuid.New()
		tid := uuid.New()
		dueID := uuid.New()
		// Original = 10,000, paid = 1,000, remaining Amount = 9,000, prorated = 5,000.
		// paid (1,000) <= prorated (5,000) => 0 reversal.
		repo := &memProrateDueRepo{dues: map[uuid.UUID]*domain.Due{
			dueID: {
				ID:             dueID,
				PropertyID:     pid,
				TenantID:       tid,
				Kind:           domain.DueKindRent,
				Status:         domain.DueStatusPartial,
				OriginalAmount: 10_000,
				Amount:         9_000,
				PeriodStart:    time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
				PeriodEnd:      time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC),
			},
		}}
		fMem := finance.NewMemoryStore()
		fSvc := finance.NewService(fMem, nil)
		fSvc.Now = func() time.Time { return now }

		bSvc := billing.NewService(repo, nil, noopProratePub{})
		bSvc.SetProrateHook(func(ctx context.Context, due *domain.Due, original, prorated int64) {
			if err := fSvc.MirrorProration(ctx, due, original, prorated); err != nil {
				t.Errorf("MirrorProration failed: %v", err)
			}
		})

		if _, err := bSvc.Prorate(ctx, tid, time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("Prorate failed: %v", err)
		}
		lines, _ := fMem.ListJournal(ctx, pid, time.Time{}, time.Time{}, "")
		if len(lines) != 0 {
			t.Fatalf("expected 0 journal lines when paid (1000) <= prorated (5000), got %d", len(lines))
		}
	})
}
