package payment

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type allocAwareMemPaymentRepo struct {
	byID map[uuid.UUID]*domain.Payment
}

func (r *allocAwareMemPaymentRepo) Create(_ context.Context, p *domain.Payment) error {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	cp := *p
	r.byID[p.ID] = &cp
	return nil
}
func (r *allocAwareMemPaymentRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Payment, error) {
	if p, ok := r.byID[id]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}
func (r *allocAwareMemPaymentRepo) GetByUPITxnID(_ context.Context, _ string) (*domain.Payment, error) {
	return nil, domain.ErrNotFound
}
// Mirrors PostgreSQL behavior: sums all positive, non-unapplied payments on dueID
// excluding excludePaymentID, including any payments already created in the same tx.
func (r *allocAwareMemPaymentRepo) SumOtherActiveAllocationsForDue(_ context.Context, dueID, excludePaymentID uuid.UUID) (int64, error) {
	var total int64
	for _, p := range r.byID {
		if p.DueID == dueID && p.ID != excludePaymentID && p.Amount > 0 && !p.IsUnapplied {
			total += p.Amount
		}
	}
	return total, nil
}

type p1cDueRepo struct {
	dues map[uuid.UUID]*domain.Due
}

func (r *p1cDueRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	if d, ok := r.dues[id]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}
func (r *p1cDueRepo) GetByDueCode(_ context.Context, _ string) (*domain.Due, error) {
	return nil, domain.ErrNotFound
}
func (r *p1cDueRepo) Update(_ context.Context, d *domain.Due) error {
	cp := *d
	r.dues[d.ID] = &cp
	return nil
}
func (r *p1cDueRepo) ListByTenant(_ context.Context, tenantID uuid.UUID) ([]domain.Due, error) {
	var out []domain.Due
	for _, d := range r.dues {
		if d.TenantID == tenantID {
			out = append(out, *d)
		}
	}
	return out, nil
}
func (r *p1cDueRepo) FindByAmountAndDateWindow(_ context.Context, _ uuid.UUID, _ int64, _, _ time.Time) ([]domain.Due, error) {
	return nil, nil
}

type p1cTenantRepo struct {
	tenants map[uuid.UUID]*domain.Tenant
}

func (r *p1cTenantRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	if t, ok := r.tenants[id]; ok {
		cp := *t
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}
func (r *p1cTenantRepo) Update(_ context.Context, t *domain.Tenant) error {
	cp := *t
	r.tenants[t.ID] = &cp
	return nil
}
func (r *p1cTenantRepo) AddCredit(_ context.Context, id uuid.UUID, delta int64) error {
	r.tenants[id].CreditBalancePaise += delta
	return nil
}

type p1cPub struct {
	events []domain.Event
}

func (p *p1cPub) Publish(_ context.Context, e domain.Event) error {
	p.events = append(p.events, e)
	return nil
}

func TestPhase1C_F_P1_12_CorrectPaymentPriorPartialCreditReclaimAndPaidAt(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC)
	pid := uuid.New()
	tid := uuid.New()
	dueID := uuid.New()
	origPayID := uuid.New()

	paidAt := now.Add(-24 * time.Hour)
	// Due OriginalAmount = 10,000. Prior partial P1 = 4,000.
	// P2 (orig) = 8,000 -> applied 6,000 to due (due.Amount=0, Status=paid, PaidAt!=nil)
	// and credited 2,000 to tenant.CreditBalancePaise.
	dues := &p1cDueRepo{dues: map[uuid.UUID]*domain.Due{
		dueID: {
			ID:             dueID,
			PropertyID:     pid,
			TenantID:       tid,
			Kind:           domain.DueKindRent,
			Status:         domain.DueStatusPaid,
			OriginalAmount: 10_000,
			Amount:         0,
			PaidAt:         &paidAt,
		},
	}}
	tenants := &p1cTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tid: {
			ID:                 tid,
			PropertyID:         pid,
			CreditBalancePaise: 2_000,
		},
	}}
	priorPayID := uuid.New()
	payments := &allocAwareMemPaymentRepo{
		byID: map[uuid.UUID]*domain.Payment{
			priorPayID: {
				ID:         priorPayID,
				PropertyID: &pid,
				DueID:      dueID,
				TenantID:   tid,
				Amount:     4_000, // prior partial P1
				MatchedBy:  domain.MatchedByManual,
				Provider:   "manual",
			},
			origPayID: {
				ID:         origPayID,
				PropertyID: &pid,
				DueID:      dueID,
				TenantID:   tid,
				Amount:     8_000,
				MatchedBy:  domain.MatchedByManual,
				Provider:   "manual",
			},
		},
	}
	pub := &p1cPub{}
	svc := NewService(dues, payments, tenants, nil, pub)
	svc.now = func() time.Time { return now }

	// Correct P2 from 8,000 down to 5,000 (below dueRemainingBeforeOrig=6,000).
	_, err := svc.CorrectPayment(ctx, CorrectPaymentInput{
		PropertyID:      pid,
		PaymentID:       origPayID,
		CorrectedAmount: 5_000,
		Reason:          "wrong amount keyed",
		CorrectedBy:     uuid.New(),
	})
	if err != nil {
		t.Fatalf("CorrectPayment failed: %v", err)
	}

	gotDue := dues.dues[dueID]
	if gotDue.Amount != 1_000 {
		t.Fatalf("expected due.Amount=1000 (6000 remaining before orig - 5000 corrected), got %d", gotDue.Amount)
	}
	if gotDue.Status != domain.DueStatusPartial {
		t.Fatalf("expected due.Status=partial, got %s", gotDue.Status)
	}
	if gotDue.PaidAt != nil {
		t.Fatalf("expected due.PaidAt to be cleared when reverting paid -> partial, got %v", *gotDue.PaidAt)
	}
	if tenants.tenants[tid].CreditBalancePaise != 0 {
		t.Fatalf("expected 2000 overpayment credit to be fully reclaimed (balance=0), got %d", tenants.tenants[tid].CreditBalancePaise)
	}
}

type stubDepositSettler struct {
	gotParams postgres.SettleDepositParams
	calls     int
}

func (s *stubDepositSettler) SettleDepositAtomic(_ context.Context, p postgres.SettleDepositParams) (*domain.DepositSettlement, error) {
	s.calls++
	s.gotParams = p
	return &domain.DepositSettlement{ID: uuid.New(), Status: domain.DepositSettlementSettled}, nil
}

type captureRowQuerier struct {
	lastSQL string
}

type dummyScanRow struct{}

func (dummyScanRow) Scan(dest ...any) error {
	// Populate 6 zero values matching QueryReconciliation Scan.
	*(dest[0].(*int64)) = 100_000
	*(dest[1].(*[]byte)) = []byte(`{}`)
	*(dest[2].(*int64)) = 0
	*(dest[3].(*int64)) = 0
	*(dest[4].(*int64)) = 50_000
	*(dest[5].(*int64)) = 25_000
	return nil
}

func (c *captureRowQuerier) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	c.lastSQL = sql
	return dummyScanRow{}
}

func TestPhase1C_F_P1_13_SettleDepositAtomicAndReconciliationSourceOfTruth(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC)
	pid := uuid.New()
	tid := uuid.New()
	depID := uuid.New()

	dues := &p1cDueRepo{dues: map[uuid.UUID]*domain.Due{
		depID: {
			ID:             depID,
			PropertyID:     pid,
			TenantID:       tid,
			Kind:           domain.DueKindDeposit,
			Status:         domain.DueStatusPaid,
			OriginalAmount: 100_000,
			Amount:         0,
		},
	}}
	tenants := &p1cTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tid: {ID: tid, PropertyID: pid},
	}}
	pub := &p1cPub{}
	settler := &stubDepositSettler{}

	svc := NewService(dues, &allocAwareMemPaymentRepo{byID: map[uuid.UUID]*domain.Payment{}}, tenants, nil, pub)
	svc.now = func() time.Time { return now }
	svc.SetDepositSettler(settler)

	if err := svc.SettleDeposit(requestscope.WithPropertyID(ctx, pid), tid, 75_000, "move-out"); err != nil {
		t.Fatalf("SettleDeposit: %v", err)
	}
	if settler.calls != 1 {
		t.Fatalf("expected 1 SettleDepositAtomic call, got %d", settler.calls)
	}
	if settler.gotParams.RefundMode != "bank" || settler.gotParams.RefundedPaise != 75_000 || settler.gotParams.DeductionsPaise != 25_000 {
		t.Fatalf("unexpected SettleDepositParams: %+v", settler.gotParams)
	}
	if len(pub.events) != 0 {
		t.Fatalf("expected no separate non-atomic pub.Publish when depositSettler handles event atomically, got %d events", len(pub.events))
	}

	// Verify QueryReconciliation reads authoritative deposit_settlements table, not events.
	cq := &captureRowQuerier{}
	repo := NewSQLSummaryRepository(cq)
	if _, err := repo.QueryReconciliation(ctx, pid, now.Add(-24*time.Hour), now); err != nil {
		t.Fatalf("QueryReconciliation: %v", err)
	}
	if !strings.Contains(cq.lastSQL, "FROM deposit_settlements") {
		t.Fatalf("expected QueryReconciliation SQL to query deposit_settlements, got:\n%s", cq.lastSQL)
	}
	if strings.Contains(cq.lastSQL, "DepositSettled") {
		t.Fatalf("QueryReconciliation SQL must NOT derive deposit metrics from events table:\n%s", cq.lastSQL)
	}
}

type stubCollisionGatewayRepo struct {
	recorded bool
	reason   string
}

func (s *stubCollisionGatewayRepo) RecordProcessedEvent(_ context.Context, _, _, _, _ string) (bool, error) {
	return true, nil
}
func (s *stubCollisionGatewayRepo) RecordUnmatchedReceipt(_ context.Context, _, _ string, _ *uuid.UUID, _ int64, reason string, _ []byte) error {
	s.recorded = true
	s.reason = reason
	return nil
}
func (s *stubCollisionGatewayRepo) Create(_ context.Context, _ *domain.Payment) error {
	return nil
}
func (s *stubCollisionGatewayRepo) CreateAllocation(_ context.Context, _, _ uuid.UUID, _ int64) error {
	return nil
}

func TestPhase1C_F_P1_14_HandlePostRollbackCollisionReturnsQuarantined(t *testing.T) {
	ctx := context.Background()
	gw := &stubCollisionGatewayRepo{}
	svc := &OrderSettlementService{
		gatewayPaymentRepo: gw,
	}
	coll := &settlementCollisionError{
		constraintName: canonicalCashfreePaymentConstraint,
		err:            errors.New("duplicate key"),
	}
	outcome, err := svc.handlePostRollbackCollision(
		ctx, coll, "ord_1", "cf_pay_1",
		&domain.PaymentIntent{ID: uuid.New(), PropertyID: uuid.New()},
		50_000, nil, uuid.Nil, false,
	)
	if err != nil {
		t.Fatalf("expected nil error after durable quarantine, got %v", err)
	}
	if outcome != OutcomeQuarantined {
		t.Fatalf("expected OutcomeQuarantined, got %q", outcome)
	}
	if !gw.recorded || gw.reason != "duplicate_payment" {
		t.Fatalf("expected unmatched receipt recorded with reason=duplicate_payment, got recorded=%v reason=%q", gw.recorded, gw.reason)
	}
}

func TestPhase1C_F_P1_15_GatewayPaymentDueIDMultiVsSingle(t *testing.T) {
	d1, d2 := uuid.New(), uuid.New()
	if got := gatewayPaymentDueID([]domain.PaymentIntentDue{{DueID: d1}}); got != d1 {
		t.Fatalf("single-due snapshot should return d1, got %v", got)
	}
	if got := gatewayPaymentDueID([]domain.PaymentIntentDue{{DueID: d1}, {DueID: d2}}); got != uuid.Nil {
		t.Fatalf("multi-due snapshot must return uuid.Nil, got %v", got)
	}
}
