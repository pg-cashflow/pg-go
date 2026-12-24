package payment

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
)

type strictCorrectionDueRepo struct {
	dues  map[uuid.UUID]*domain.Due
	calls *[]string
	// Optional injected failure on Update.
	updateErr error
	// Optional override for GetDuesByIDsForUpdate to record sorted IDs.
	lockedDueIDs [][]uuid.UUID
}

func (r *strictCorrectionDueRepo) clone() *strictCorrectionDueRepo {
	cp := make(map[uuid.UUID]*domain.Due, len(r.dues))
	for k, v := range r.dues {
		d := *v
		cp[k] = &d
	}
	return &strictCorrectionDueRepo{
		dues:      cp,
		calls:     r.calls,
		updateErr: r.updateErr,
	}
}

func (r *strictCorrectionDueRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	d, ok := r.dues[id]
	if !ok {
		return nil, errors.New("due not found")
	}
	cp := *d
	return &cp, nil
}

func (r *strictCorrectionDueRepo) GetByIDForUpdate(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	*r.calls = append(*r.calls, "due.GetByIDForUpdate")
	d, ok := r.dues[id]
	if !ok {
		return nil, errors.New("due not found")
	}
	cp := *d
	return &cp, nil
}

func (r *strictCorrectionDueRepo) GetDuesByIDsForUpdate(_ context.Context, ids []uuid.UUID) ([]domain.Due, error) {
	*r.calls = append(*r.calls, "due.GetDuesByIDsForUpdate")
	cpIDs := append([]uuid.UUID(nil), ids...)
	r.lockedDueIDs = append(r.lockedDueIDs, cpIDs)
	out := make([]domain.Due, 0, len(ids))
	for _, id := range ids {
		if d, ok := r.dues[id]; ok {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (r *strictCorrectionDueRepo) GetByDueCode(context.Context, string) (*domain.Due, error) {
	return nil, errors.New("unused")
}

func (r *strictCorrectionDueRepo) Update(_ context.Context, d *domain.Due) error {
	*r.calls = append(*r.calls, "due.Update")
	if r.updateErr != nil {
		return r.updateErr
	}
	cp := *d
	r.dues[d.ID] = &cp
	return nil
}

func (r *strictCorrectionDueRepo) ListByTenant(_ context.Context, tenantID uuid.UUID) ([]domain.Due, error) {
	var out []domain.Due
	for _, d := range r.dues {
		if d.TenantID == tenantID {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (r *strictCorrectionDueRepo) FindByAmountAndDateWindow(context.Context, uuid.UUID, int64, time.Time, time.Time) ([]domain.Due, error) {
	return nil, nil
}

type strictCorrectionPayRepo struct {
	payments          map[uuid.UUID]*domain.Payment
	created           []*domain.Payment
	allocs            map[uuid.UUID][]domain.PaymentAllocation
	corrections       []*domain.FinancialCorrection
	hasParticipation  map[uuid.UUID]bool
	refundedByPay     map[uuid.UUID]int64
	reservedByPay     map[uuid.UUID]int64
	listDuesOverride  []uuid.UUID
	recordCorrErr     error
	calls             *[]string
	createdInTxCount  int
	updatedInTxCount  int
}

func (r *strictCorrectionPayRepo) clone() *strictCorrectionPayRepo {
	pMap := make(map[uuid.UUID]*domain.Payment, len(r.payments))
	for k, v := range r.payments {
		cp := *v
		pMap[k] = &cp
	}
	created := make([]*domain.Payment, len(r.created))
	for i, p := range r.created {
		cp := *p
		created[i] = &cp
	}
	corrs := make([]*domain.FinancialCorrection, len(r.corrections))
	for i, c := range r.corrections {
		cp := *c
		corrs[i] = &cp
	}
	return &strictCorrectionPayRepo{
		payments:         pMap,
		created:          created,
		allocs:           r.allocs,
		corrections:      corrs,
		hasParticipation: r.hasParticipation,
		refundedByPay:    r.refundedByPay,
		reservedByPay:    r.reservedByPay,
		listDuesOverride: r.listDuesOverride,
		recordCorrErr:    r.recordCorrErr,
		calls:            r.calls,
	}
}

func (r *strictCorrectionPayRepo) Create(_ context.Context, p *domain.Payment) error {
	*r.calls = append(*r.calls, "payment.Create")
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	cp := *p
	r.payments[p.ID] = &cp
	r.created = append(r.created, &cp)
	r.createdInTxCount++
	return nil
}

func (r *strictCorrectionPayRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Payment, error) {
	p, ok := r.payments[id]
	if !ok {
		return nil, errors.New("payment not found")
	}
	cp := *p
	return &cp, nil
}

func (r *strictCorrectionPayRepo) GetByIDForUpdate(_ context.Context, id uuid.UUID) (*domain.Payment, error) {
	*r.calls = append(*r.calls, "payment.GetByIDForUpdate")
	return r.GetByID(context.Background(), id)
}

func (r *strictCorrectionPayRepo) GetByUPITxnID(context.Context, string) (*domain.Payment, error) {
	return nil, errors.New("not found")
}

func (r *strictCorrectionPayRepo) ListDuesForPayment(_ context.Context, paymentID uuid.UUID) ([]uuid.UUID, error) {
	*r.calls = append(*r.calls, "payment.ListDuesForPayment")
	if r.listDuesOverride != nil {
		return append([]uuid.UUID(nil), r.listDuesOverride...), nil
	}
	p, ok := r.payments[paymentID]
	if !ok {
		return nil, nil
	}
	seen := make(map[uuid.UUID]struct{})
	var ids []uuid.UUID
	if p.DueID != uuid.Nil {
		seen[p.DueID] = struct{}{}
		ids = append(ids, p.DueID)
	}
	for _, a := range r.allocs[paymentID] {
		if _, exists := seen[a.DueID]; !exists && a.DueID != uuid.Nil {
			seen[a.DueID] = struct{}{}
			ids = append(ids, a.DueID)
		}
	}
	return ids, nil
}

func (r *strictCorrectionPayRepo) ListAllocationsByPaymentForUpdate(_ context.Context, paymentID uuid.UUID) ([]domain.PaymentAllocation, error) {
	*r.calls = append(*r.calls, "payment.ListAllocationsByPaymentForUpdate")
	return append([]domain.PaymentAllocation(nil), r.allocs[paymentID]...), nil
}

func (r *strictCorrectionPayRepo) LockRefundsByPayment(_ context.Context, _ uuid.UUID) error {
	*r.calls = append(*r.calls, "payment.LockRefundsByPayment")
	return nil
}

func (r *strictCorrectionPayRepo) HasCorrectionParticipation(_ context.Context, paymentID uuid.UUID) (bool, error) {
	*r.calls = append(*r.calls, "payment.HasCorrectionParticipation")
	if r.hasParticipation[paymentID] {
		return true, nil
	}
	for _, c := range r.corrections {
		if c.OriginalPaymentID == paymentID ||
			(c.ReversalPaymentID != nil && *c.ReversalPaymentID == paymentID) ||
			(c.CorrectedPaymentID != nil && *c.CorrectedPaymentID == paymentID) {
			return true, nil
		}
	}
	return false, nil
}

func (r *strictCorrectionPayRepo) GetPaymentRefundAggregates(_ context.Context, paymentID uuid.UUID) (int64, int64, error) {
	*r.calls = append(*r.calls, "payment.GetPaymentRefundAggregates")
	return r.refundedByPay[paymentID], r.reservedByPay[paymentID], nil
}

func (r *strictCorrectionPayRepo) RecordCorrection(_ context.Context, c *domain.FinancialCorrection) error {
	*r.calls = append(*r.calls, "payment.RecordCorrection")
	if r.recordCorrErr != nil {
		return r.recordCorrErr
	}
	if c.ID == uuid.Nil {
		c.ID = uuid.New()
	}
	cp := *c
	r.corrections = append(r.corrections, &cp)
	return nil
}

type strictCorrectionTenantRepo struct {
	tenants map[uuid.UUID]*domain.Tenant
	calls   *[]string
}

func (r *strictCorrectionTenantRepo) clone() *strictCorrectionTenantRepo {
	m := make(map[uuid.UUID]*domain.Tenant, len(r.tenants))
	for k, v := range r.tenants {
		cp := *v
		m[k] = &cp
	}
	return &strictCorrectionTenantRepo{tenants: m, calls: r.calls}
}

func (r *strictCorrectionTenantRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	t, ok := r.tenants[id]
	if !ok {
		return nil, errors.New("tenant not found")
	}
	cp := *t
	return &cp, nil
}

func (r *strictCorrectionTenantRepo) GetByIDForUpdate(_ context.Context, id uuid.UUID) (*domain.Tenant, error) {
	*r.calls = append(*r.calls, "tenant.GetByIDForUpdate")
	return r.GetByID(context.Background(), id)
}

func (r *strictCorrectionTenantRepo) Update(_ context.Context, t *domain.Tenant) error {
	cp := *t
	r.tenants[t.ID] = &cp
	return nil
}

func (r *strictCorrectionTenantRepo) AddCredit(_ context.Context, id uuid.UUID, delta int64) error {
	*r.calls = append(*r.calls, "tenant.AddCredit")
	r.tenants[id].CreditBalancePaise += delta
	return nil
}

func TestT4_CorrectPayment_RejectsIneligibleTargets(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	actorID := uuid.New()

	origID := uuid.New()
	revID := uuid.New()
	corrPayID := uuid.New()
	cleanPayID := uuid.New()

	tests := []struct {
		name          string
		setupPayment  func() *domain.Payment
		participating bool
		refunded      int64
		reserved      int64
		noDue         bool
		wantErr       error
		wantSubstr    string
	}{
		{
			name: "reversal_payment_id rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         revID,
					PropertyID: &propID,
					DueID:      dueID,
					TenantID:   tenantID,
					Amount:     10000, // even if positive in mock, correction participation blocks it
					Provider:   "manual",
				}
			},
			participating: true,
			wantErr:       ErrPaymentAlreadyCorrected,
		},
		{
			name: "corrected_payment_id rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         corrPayID,
					PropertyID: &propID,
					DueID:      dueID,
					TenantID:   tenantID,
					Amount:     400000,
					Provider:   "manual",
				}
			},
			participating: true,
			wantErr:       ErrPaymentAlreadyCorrected,
		},
		{
			name: "original_payment_id already corrected rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         origID,
					PropertyID: &propID,
					DueID:      dueID,
					TenantID:   tenantID,
					Amount:     500000,
					Provider:   "manual",
				}
			},
			participating: true,
			wantErr:       ErrPaymentAlreadyCorrected,
		},
		{
			name: "non-positive amount <= 0 rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         cleanPayID,
					PropertyID: &propID,
					DueID:      dueID,
					TenantID:   tenantID,
					Amount:     -500000,
					Provider:   "manual",
				}
			},
			wantErr: ErrCorrectionIneligible,
		},
		{
			name: "provider == correction rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         cleanPayID,
					PropertyID: &propID,
					DueID:      dueID,
					TenantID:   tenantID,
					Amount:     10000,
					Provider:   "correction",
				}
			},
			wantErr: ErrCorrectionIneligible,
		},
		{
			name: "unapplied payment rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:          cleanPayID,
					PropertyID:  &propID,
					DueID:       dueID,
					TenantID:    tenantID,
					Amount:      10000,
					Provider:    "cashfree",
					IsUnapplied: true,
				}
			},
			wantSubstr: "unapplied",
		},
		{
			name: "payment with existing succeeded refund rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         cleanPayID,
					PropertyID: &propID,
					DueID:      dueID,
					TenantID:   tenantID,
					Amount:     500000,
					Provider:   "cashfree",
				}
			},
			refunded: 100000,
			wantErr:  ErrPaymentHasRefunds,
		},
		{
			name: "payment with reserved/pending refund rejected",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         cleanPayID,
					PropertyID: &propID,
					DueID:      dueID,
					TenantID:   tenantID,
					Amount:     500000,
					Provider:   "cashfree",
				}
			},
			reserved: 100000,
			wantErr:  ErrPaymentHasRefunds,
		},
		{
			name: "nil PropertyID and no locked due fails closed with ErrPropertyMismatch",
			setupPayment: func() *domain.Payment {
				return &domain.Payment{
					ID:         cleanPayID,
					PropertyID: nil,
					DueID:      uuid.Nil,
					TenantID:   tenantID,
					Amount:     500000,
					Provider:   "manual",
				}
			},
			noDue:   true,
			wantErr: ErrPropertyMismatch,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			p := tc.setupPayment()
			dueMap := map[uuid.UUID]*domain.Due{}
			if !tc.noDue {
				dueMap[dueID] = &domain.Due{
					ID:             dueID,
					PropertyID:     propID,
					TenantID:       tenantID,
					OriginalAmount: 500000,
					Amount:         0,
					Status:         domain.DueStatusPaid,
				}
			}
			dues := &strictCorrectionDueRepo{dues: dueMap, calls: &calls}
			pays := &strictCorrectionPayRepo{
				payments:         map[uuid.UUID]*domain.Payment{p.ID: p},
				hasParticipation: map[uuid.UUID]bool{},
				refundedByPay:    map[uuid.UUID]int64{p.ID: tc.refunded},
				reservedByPay:    map[uuid.UUID]int64{p.ID: tc.reserved},
				calls:            &calls,
			}
			if tc.participating {
				pays.corrections = []*domain.FinancialCorrection{{
					ID:                 uuid.New(),
					PropertyID:         propID,
					OriginalPaymentID:  origID,
					ReversalPaymentID:  &revID,
					CorrectedPaymentID: &corrPayID,
				}}
			}
			tenants := &strictCorrectionTenantRepo{
				tenants: map[uuid.UUID]*domain.Tenant{tenantID: {ID: tenantID, PropertyID: propID}},
				calls:   &calls,
			}

			svc := NewService(dues, pays, tenants, noopSummaryRepo{}, events.NoopPublisher{})
			corr, err := svc.CorrectPayment(ctx, CorrectPaymentInput{
				PropertyID:      propID,
				PaymentID:       p.ID,
				CorrectedAmount: 450000,
				Reason:          "Test guard",
				CorrectedBy:     actorID,
			})
			if err == nil {
				t.Fatalf("expected error, got nil (corr=%+v)", corr)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
			if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSubstr, err)
			}
			if pays.createdInTxCount != 0 || len(pays.created) != 0 {
				t.Fatalf("expected 0 payments created on rejection, got %d", len(pays.created))
			}
			if slices.Contains(calls, "due.Update") || slices.Contains(calls, "tenant.AddCredit") || slices.Contains(calls, "payment.RecordCorrection") {
				t.Fatalf("expected zero mutations on rejection, got calls=%v", calls)
			}
		})
	}
}

func TestT4_CorrectPayment_StrictLockOrder(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	dueA := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	dueB := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	payID := uuid.New()
	actorID := uuid.New()

	var calls []string
	dues := &strictCorrectionDueRepo{
		dues: map[uuid.UUID]*domain.Due{
			dueA: {ID: dueA, PropertyID: propID, TenantID: tenantID, OriginalAmount: 500000, Amount: 0, Status: domain.DueStatusPaid},
		},
		calls: &calls,
	}
	pays := &strictCorrectionPayRepo{
		payments: map[uuid.UUID]*domain.Payment{
			payID: {ID: payID, PropertyID: &propID, DueID: dueA, TenantID: tenantID, Amount: 500000, Provider: "manual"},
		},
		allocs: map[uuid.UUID][]domain.PaymentAllocation{
			payID: {{ID: uuid.New(), PaymentID: payID, DueID: dueA, AmountPaise: 500000}},
		},
		hasParticipation: map[uuid.UUID]bool{},
		refundedByPay:    map[uuid.UUID]int64{},
		reservedByPay:    map[uuid.UUID]int64{},
		calls:            &calls,
	}
	tenants := &strictCorrectionTenantRepo{
		tenants: map[uuid.UUID]*domain.Tenant{tenantID: {ID: tenantID, PropertyID: propID}},
		calls:   &calls,
	}

	svc := NewService(dues, pays, tenants, noopSummaryRepo{}, events.NoopPublisher{})
	if _, err := svc.CorrectPayment(ctx, CorrectPaymentInput{
		PropertyID:      propID,
		PaymentID:       payID,
		CorrectedAmount: 450000,
		Reason:          "Lock order verification",
		CorrectedBy:     actorID,
	}); err != nil {
		t.Fatalf("CorrectPayment failed: %v", err)
	}

	expectedPrefix := []string{
		"tenant.GetByIDForUpdate",                  // L1
		"payment.ListDuesForPayment",               // due discovery
		"due.GetDuesByIDsForUpdate",                // L2
		"payment.GetByIDForUpdate",                 // L3
		"payment.ListAllocationsByPaymentForUpdate", // L4
		"payment.LockRefundsByPayment",             // L5
		"payment.HasCorrectionParticipation",
		"payment.GetPaymentRefundAggregates",
		"payment.Create",
		"payment.Create",
		"due.Update",
		"payment.RecordCorrection",
	}
	if len(calls) != len(expectedPrefix) {
		t.Fatalf("expected calls %v, got %v", expectedPrefix, calls)
	}
	for i := range expectedPrefix {
		if calls[i] != expectedPrefix[i] {
			t.Fatalf("call[%d] = %q, want %q (all=%v)", i, calls[i], expectedPrefix[i], calls)
		}
	}

	// Verify due IDs passed to GetDuesByIDsForUpdate are deterministically sorted.
	var calls2 []string
	dues2 := &strictCorrectionDueRepo{
		dues: map[uuid.UUID]*domain.Due{
			dueA: {ID: dueA, PropertyID: propID, TenantID: tenantID, OriginalAmount: 500000, Amount: 0, Status: domain.DueStatusPaid},
			dueB: {ID: dueB, PropertyID: propID, TenantID: tenantID, OriginalAmount: 500000, Amount: 0, Status: domain.DueStatusPaid},
		},
		calls: &calls2,
	}
	pays2 := &strictCorrectionPayRepo{
		payments: map[uuid.UUID]*domain.Payment{
			payID: {ID: payID, PropertyID: &propID, DueID: dueB, TenantID: tenantID, Amount: 500000, Provider: "manual"},
		},
		// Deliberately return unsorted [dueB, dueA]
		listDuesOverride: []uuid.UUID{dueB, dueA},
		hasParticipation: map[uuid.UUID]bool{},
		refundedByPay:    map[uuid.UUID]int64{},
		reservedByPay:    map[uuid.UUID]int64{},
		calls:            &calls2,
	}
	tenants2 := &strictCorrectionTenantRepo{
		tenants: map[uuid.UUID]*domain.Tenant{tenantID: {ID: tenantID, PropertyID: propID}},
		calls:   &calls2,
	}
	svc2 := NewService(dues2, pays2, tenants2, noopSummaryRepo{}, events.NoopPublisher{})
	_, _ = svc2.CorrectPayment(ctx, CorrectPaymentInput{
		PropertyID:      propID,
		PaymentID:       payID,
		CorrectedAmount: 450000,
		Reason:          "Sorted due IDs check",
		CorrectedBy:     actorID,
	})
	if len(dues2.lockedDueIDs) != 1 || len(dues2.lockedDueIDs[0]) != 2 || bytes.Compare(dues2.lockedDueIDs[0][0][:], dues2.lockedDueIDs[0][1][:]) >= 0 {
		t.Fatalf("expected sorted due IDs [dueA, dueB], got %v", dues2.lockedDueIDs)
	}
}

func TestCorrectPayment_RollbackOnMidFlightFailure(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	payID := uuid.New()
	actorID := uuid.New()

	for _, tc := range []struct {
		name          string
		failDueUpdate bool
		failRecord    bool
	}{
		{name: "rollback on due.Update failure", failDueUpdate: true},
		{name: "rollback on RecordCorrection failure", failRecord: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			dues := &strictCorrectionDueRepo{
				dues: map[uuid.UUID]*domain.Due{
					dueID: {
						ID:             dueID,
						PropertyID:     propID,
						TenantID:       tenantID,
						OriginalAmount: 500000,
						Amount:         0,
						Status:         domain.DueStatusPaid,
					},
				},
				calls: &calls,
			}
			pays := &strictCorrectionPayRepo{
				payments: map[uuid.UUID]*domain.Payment{
					payID: {ID: payID, PropertyID: &propID, DueID: dueID, TenantID: tenantID, Amount: 500000, Provider: "manual"},
				},
				hasParticipation: map[uuid.UUID]bool{},
				refundedByPay:    map[uuid.UUID]int64{},
				reservedByPay:    map[uuid.UUID]int64{},
				calls:            &calls,
			}
			tenants := &strictCorrectionTenantRepo{
				tenants: map[uuid.UUID]*domain.Tenant{
					tenantID: {ID: tenantID, PropertyID: propID, CreditBalancePaise: 1000},
				},
				calls: &calls,
			}

			var committed, rolledBack bool
			svc := NewService(dues, pays, tenants, noopSummaryRepo{}, events.NoopPublisher{})
			svc.runInTx = func(_ context.Context, fn func(DueRepository, PaymentRepository, TenantRepository, events.Publisher) error) error {
				txDues := dues.clone()
				txPays := pays.clone()
				txTenants := tenants.clone()
				if tc.failDueUpdate {
					txDues.updateErr = errors.New("injected due update failure")
				}
				if tc.failRecord {
					txPays.recordCorrErr = errors.New("injected RecordCorrection failure")
				}
				if err := fn(txDues, txPays, txTenants, events.NoopPublisher{}); err != nil {
					rolledBack = true
					return err
				}
				dues = txDues
				pays = txPays
				tenants = txTenants
				committed = true
				return nil
			}

			_, err := svc.CorrectPayment(ctx, CorrectPaymentInput{
				PropertyID:      propID,
				PaymentID:       payID,
				CorrectedAmount: 600000, // would adjust tenant credit if committed
				Reason:          "Mid-flight tx failure test",
				CorrectedBy:     actorID,
			})
			if err == nil {
				t.Fatal("expected error from CorrectPayment, got nil")
			}
			if committed || !rolledBack {
				t.Fatalf("expected rollback without commit (committed=%v rolledBack=%v)", committed, rolledBack)
			}
			if len(pays.payments) != 1 || len(pays.created) != 0 || len(pays.corrections) != 0 {
				t.Fatalf("expected committed state untouched: payments=%d created=%d corrections=%d",
					len(pays.payments), len(pays.created), len(pays.corrections))
			}
			if dues.dues[dueID].Amount != 0 || dues.dues[dueID].Status != domain.DueStatusPaid {
				t.Fatalf("due state leaked after rollback: %+v", dues.dues[dueID])
			}
			if tenants.tenants[tenantID].CreditBalancePaise != 1000 {
				t.Fatalf("tenant credit leaked after rollback: got %d, want 1000", tenants.tenants[tenantID].CreditBalancePaise)
			}
		})
	}
}
