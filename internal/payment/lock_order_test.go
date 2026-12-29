package payment

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type lockOrderDueRepo struct {
	due   *domain.Due
	calls *[]string
}

func (r *lockOrderDueRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.Due, error) {
	return r.due, nil
}
func (r *lockOrderDueRepo) GetByIDForUpdate(_ context.Context, _ uuid.UUID) (*domain.Due, error) {
	*r.calls = append(*r.calls, "due.GetByIDForUpdate")
	cp := *r.due
	return &cp, nil
}
func (r *lockOrderDueRepo) GetByDueCode(_ context.Context, _ string) (*domain.Due, error) {
	return r.due, nil
}
func (r *lockOrderDueRepo) Update(_ context.Context, d *domain.Due) error {
	cp := *d
	r.due = &cp
	return nil
}
func (r *lockOrderDueRepo) ListByTenant(_ context.Context, _ uuid.UUID) ([]domain.Due, error) {
	return []domain.Due{*r.due}, nil
}
func (r *lockOrderDueRepo) FindByAmountAndDateWindow(_ context.Context, _ uuid.UUID, _ int64, _, _ time.Time) ([]domain.Due, error) {
	return nil, nil
}

type lockOrderPayRepo struct {
	p *domain.Payment
}

func (r *lockOrderPayRepo) Create(_ context.Context, p *domain.Payment) error {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	r.p = p
	return nil
}
func (r *lockOrderPayRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.Payment, error) {
	return r.p, nil
}
func (r *lockOrderPayRepo) GetByUPITxnID(_ context.Context, _ string) (*domain.Payment, error) {
	return nil, nil
}

type lockOrderTenantRepo struct {
	tenant *domain.Tenant
	calls  *[]string
}

func (r *lockOrderTenantRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	return r.tenant, nil
}
func (r *lockOrderTenantRepo) GetByIDForUpdate(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	*r.calls = append(*r.calls, "tenant.GetByIDForUpdate")
	cp := *r.tenant
	return &cp, nil
}
func (r *lockOrderTenantRepo) Update(_ context.Context, t *domain.Tenant) error {
	r.tenant = t
	return nil
}
func (r *lockOrderTenantRepo) AddCredit(_ context.Context, _ uuid.UUID, delta int64) error {
	*r.calls = append(*r.calls, "tenant.AddCredit")
	r.tenant.CreditBalancePaise += delta
	return nil
}

type noopSummaryRepo struct{}

func (noopSummaryRepo) QueryReconciliation(_ context.Context, _ uuid.UUID, _, _ time.Time) (*ReconciliationSummary, error) {
	return &ReconciliationSummary{}, nil
}

func TestLockOrder_TenantBeforeDue_PreventsABBA(t *testing.T) {
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()

	newSvc := func(status domain.DueStatus) (*Service, *[]string, *lockOrderPayRepo) {
		var calls []string
		dues := &lockOrderDueRepo{
			due: &domain.Due{
				ID:             dueID,
				PropertyID:     propID,
				TenantID:       tenantID,
				DueCode:        "RENT-1",
				Kind:           domain.DueKindRent,
				OriginalAmount: 500000,
				Amount:         500000,
				Status:         status,
			},
			calls: &calls,
		}
		pays := &lockOrderPayRepo{
			p: &domain.Payment{
				ID:         uuid.New(),
				PropertyID: &propID,
				DueID:      dueID,
				TenantID:   tenantID,
				Amount:     500000,
			},
		}
		tenants := &lockOrderTenantRepo{
			tenant: &domain.Tenant{ID: tenantID, PropertyID: propID},
			calls:  &calls,
		}
		return NewService(dues, pays, tenants, noopSummaryRepo{}, events.NoopPublisher{}), &calls, pays
	}

	t.Run("MarkCashPaid", func(t *testing.T) {
		svc, calls, _ := newSvc(domain.DueStatusPending)
		if _, err := svc.MarkCashPaid(requestscope.WithPropertyID(context.Background(), propID), dueID, 500000, uuid.New(), "cash"); err != nil {
			t.Fatalf("MarkCashPaid: %v", err)
		}
		if len(*calls) < 2 || (*calls)[0] != "tenant.GetByIDForUpdate" || (*calls)[1] != "due.GetByIDForUpdate" {
			t.Fatalf("expected [tenant.GetByIDForUpdate, due.GetByIDForUpdate], got %v", *calls)
		}
	})

	t.Run("ManualMatch", func(t *testing.T) {
		svc, calls, _ := newSvc(domain.DueStatusPending)
		if _, err := svc.ManualMatch(requestscope.WithPropertyID(context.Background(), propID), dueID, 600000, "UTR1234567890", uuid.New()); err != nil {
			t.Fatalf("ManualMatch: %v", err)
		}
		if len(*calls) < 3 || (*calls)[0] != "tenant.GetByIDForUpdate" || (*calls)[1] != "due.GetByIDForUpdate" || (*calls)[2] != "tenant.AddCredit" {
			t.Fatalf("expected tenant lock -> due lock -> AddCredit, got %v", *calls)
		}
	})

	t.Run("CorrectPayment", func(t *testing.T) {
		svc, calls, pays := newSvc(domain.DueStatusPaid)
		_, err := svc.CorrectPayment(context.Background(), CorrectPaymentInput{
			PaymentID:       pays.p.ID,
			PropertyID:      propID,
			CorrectedAmount: 550000,
			Reason:          "bank adjustment",
			CorrectedBy:     uuid.New(),
		})
		if err != nil {
			t.Fatalf("CorrectPayment: %v", err)
		}
		if len(*calls) < 3 || (*calls)[0] != "tenant.GetByIDForUpdate" || (*calls)[1] != "due.GetByIDForUpdate" || (*calls)[2] != "tenant.AddCredit" {
			t.Fatalf("expected tenant lock -> due lock -> AddCredit, got %v", *calls)
		}
	})
}
