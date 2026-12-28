package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type corrGuardRow struct {
	scanFn func(dest ...any) error
}

func (r corrGuardRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

type corrGuardUUIDRows struct {
	ids []uuid.UUID
	idx int
}

func (r *corrGuardUUIDRows) Close()                                       {}
func (r *corrGuardUUIDRows) Err() error                                   { return nil }
func (r *corrGuardUUIDRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *corrGuardUUIDRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *corrGuardUUIDRows) Values() ([]any, error)                       { return nil, nil }
func (r *corrGuardUUIDRows) RawValues() [][]byte                          { return nil }
func (r *corrGuardUUIDRows) Conn() *pgx.Conn                              { return nil }
func (r *corrGuardUUIDRows) Next() bool {
	if r.idx >= len(r.ids) {
		return false
	}
	r.idx++
	return true
}
func (r *corrGuardUUIDRows) Scan(dest ...any) error {
	*(dest[0].(*uuid.UUID)) = r.ids[r.idx-1]
	return nil
}

type corrGuardAllocRows struct {
	dueID     uuid.UUID
	amount    int64
	dueDate   time.Time
	kind      domain.DueKind
	status    domain.DueStatus
	emitted   bool
	hasSingle bool
}

func (r *corrGuardAllocRows) Close()                                       {}
func (r *corrGuardAllocRows) Err() error                                   { return nil }
func (r *corrGuardAllocRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *corrGuardAllocRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *corrGuardAllocRows) Values() ([]any, error)                       { return nil, nil }
func (r *corrGuardAllocRows) RawValues() [][]byte                          { return nil }
func (r *corrGuardAllocRows) Conn() *pgx.Conn                              { return nil }
func (r *corrGuardAllocRows) Next() bool {
	if !r.hasSingle || r.emitted {
		return false
	}
	r.emitted = true
	return true
}
func (r *corrGuardAllocRows) Scan(dest ...any) error {
	*(dest[0].(*uuid.UUID)) = r.dueID
	*(dest[1].(*int64)) = r.amount
	*(dest[2].(*time.Time)) = r.dueDate
	*(dest[3].(*domain.DueKind)) = r.kind
	*(dest[4].(*int64)) = r.amount
	*(dest[5].(*int64)) = 0
	*(dest[6].(*domain.DueStatus)) = r.status
	return nil
}

type corrGuardFakeTx struct {
	pgx.Tx
	payment           *domain.Payment
	hasCorrection     bool
	creditedReceipt   bool // M-3 follow-up #3: payment resolved as advance credit
	failPaymentCmdErr error
	failOutboxErr     error

	// Recorded writes inside the current tx (staged until commit).
	gatewayRefundInserts    int
	refundAllocationInserts int
	paymentCommandInserts   int
	outboxEventInserts      int
	committed               bool
	rolledBack              bool
}

func (tx *corrGuardFakeTx) Commit(context.Context) error {
	tx.committed = true
	return nil
}

func (tx *corrGuardFakeTx) Rollback(context.Context) error {
	tx.rolledBack = true
	tx.gatewayRefundInserts = 0
	tx.refundAllocationInserts = 0
	tx.paymentCommandInserts = 0
	tx.outboxEventInserts = 0
	return nil
}

func (tx *corrGuardFakeTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "FROM payments WHERE id = $1 AND due_id IS NOT NULL"):
		if tx.payment.DueID != uuid.Nil {
			return &corrGuardUUIDRows{ids: []uuid.UUID{tx.payment.DueID}}, nil
		}
		return &corrGuardUUIDRows{}, nil
	case strings.Contains(sql, "FROM payment_allocations pa"):
		if tx.payment.DueID != uuid.Nil && tx.payment.Amount > 0 {
			return &corrGuardAllocRows{
				dueID:     tx.payment.DueID,
				amount:    tx.payment.Amount,
				dueDate:   time.Now().UTC(),
				kind:      domain.DueKindRent,
				status:    domain.DueStatusPaid,
				hasSingle: true,
			}, nil
		}
		return &corrGuardAllocRows{}, nil
	case strings.Contains(sql, "FROM gateway_refunds"):
		return &corrGuardUUIDRows{}, nil
	default:
		return &corrGuardUUIDRows{}, nil
	}
}

func (tx *corrGuardFakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "INSERT INTO refund_allocations"):
		tx.refundAllocationInserts++
	case strings.Contains(sql, "INSERT INTO payment_commands"):
		if tx.failPaymentCmdErr != nil {
			return pgconn.CommandTag{}, tx.failPaymentCmdErr
		}
		tx.paymentCommandInserts++
	case strings.Contains(sql, "INSERT INTO outbox_events"):
		if tx.failOutboxErr != nil {
			return pgconn.CommandTag{}, tx.failOutboxErr
		}
		tx.outboxEventInserts++
	}
	return pgconn.CommandTag{}, nil
}

func (tx *corrGuardFakeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "FROM tenants WHERE id=$1 FOR UPDATE"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = tx.payment.TenantID
			return nil
		}}
	case strings.Contains(sql, "SELECT amount, is_unapplied, provider_payment_at, due_id"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int)) = int(tx.payment.Amount)
			*(dest[1].(*bool)) = tx.payment.IsUnapplied
			*(dest[2].(**time.Time)) = tx.payment.ProviderPaymentAt
			var duePtr *uuid.UUID
			if tx.payment.DueID != uuid.Nil {
				d := tx.payment.DueID
				duePtr = &d
			}
			*(dest[3].(**uuid.UUID)) = duePtr
			return nil
		}}
	case strings.Contains(sql, "FROM payments WHERE id=$1"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			p := tx.payment
			*(dest[0].(*uuid.UUID)) = p.ID
			var duePtr *uuid.UUID
			if p.DueID != uuid.Nil {
				d := p.DueID
				duePtr = &d
			}
			*(dest[1].(**uuid.UUID)) = duePtr
			*(dest[2].(*uuid.UUID)) = p.TenantID
			*(dest[3].(**string)) = p.UPITxnID
			*(dest[4].(**string)) = p.BankReference
			*(dest[5].(**string)) = p.CFPaymentID
			*(dest[6].(**string)) = p.ProviderPaymentID
			*(dest[7].(*string)) = p.Provider
			*(dest[8].(*int64)) = p.Amount
			*(dest[9].(*domain.MatchedBy)) = p.MatchedBy
			*(dest[10].(**uuid.UUID)) = p.RecordedBy
			*(dest[11].(*time.Time)) = p.MatchedAt
			*(dest[12].(**string)) = p.RawNote
			*(dest[13].(*bool)) = p.IsUnapplied
			*(dest[14].(*time.Time)) = p.CreatedAt
			*(dest[15].(**uuid.UUID)) = p.PropertyID
			*(dest[16].(**time.Time)) = p.ProviderPaymentAt
			return nil
		}}
	case strings.Contains(sql, "FROM payment_intents"):
		return corrGuardRow{scanFn: func(...any) error { return pgx.ErrNoRows }}
	case strings.Contains(sql, "SELECT role FROM users"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*string)) = "owner"
			return nil
		}}
	case strings.Contains(sql, "FROM gateway_refunds WHERE payment_id=$1 AND idempotency_key=$2"):
		return corrGuardRow{scanFn: func(...any) error { return pgx.ErrNoRows }}
	case strings.Contains(sql, "SELECT EXISTS") && strings.Contains(sql, "FROM unmatched_gateway_receipts"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*bool)) = tx.creditedReceipt
			return nil
		}}
	case strings.Contains(sql, "SELECT EXISTS") && strings.Contains(sql, "FROM financial_corrections"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*bool)) = tx.hasCorrection
			return nil
		}}
	case strings.Contains(sql, "COALESCE((SELECT SUM(amount_paise) FROM payment_allocations"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int64)) = tx.payment.Amount
			return nil
		}}
	case strings.Contains(sql, "FROM tenant_departures"), strings.Contains(sql, "FROM departure_due_adjustments"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*bool)) = false
			return nil
		}}
	case strings.Contains(sql, "COALESCE(SUM(amount_paise), 0)"), strings.Contains(sql, "COALESCE(SUM(ra.amount_paise), 0)"):
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int64)) = 0
			return nil
		}}
	case strings.Contains(sql, "INSERT INTO gateway_refunds"):
		tx.gatewayRefundInserts++
		return corrGuardRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = uuid.New()
			*(dest[1].(*string)) = "initiated"
			return nil
		}}
	default:
		return corrGuardRow{scanFn: func(...any) error { return nil }}
	}
}

func TestT1T2T3_PrepareRefundTx_BlocksCorrectionParticipantsAndNonPositive(t *testing.T) {
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	recentPT := time.Now().UTC().Add(-2 * time.Hour)

	tests := []struct {
		name          string
		payment       *domain.Payment
		hasCorrection bool
		wantStatus    int
		wantCode      apierr.Code
		wantSubstr    string
	}{
		{
			name: "T1 original_payment_id of a correction -> 409 Conflict",
			payment: &domain.Payment{
				ID:                uuid.New(),
				PropertyID:        &propID,
				DueID:             dueID,
				TenantID:          tenantID,
				Amount:            500000,
				Provider:          "cashfree",
				ProviderPaymentAt: &recentPT,
			},
			hasCorrection: true,
			wantStatus:    http.StatusConflict,
			wantSubstr:    "financial correction",
		},
		{
			name: "T2 reversal_payment_id in financial_corrections -> 409 Conflict",
			payment: &domain.Payment{
				ID:                uuid.New(),
				PropertyID:        &propID,
				DueID:             dueID,
				TenantID:          tenantID,
				Amount:            -500000,
				Provider:          "correction",
				ProviderPaymentAt: nil,
			},
			hasCorrection: true,
			wantStatus:    http.StatusConflict,
			wantSubstr:    "financial correction",
		},
		{
			name: "T2 non-positive payment without correction -> 400 Bad Request",
			payment: &domain.Payment{
				ID:                uuid.New(),
				PropertyID:        &propID,
				DueID:             dueID,
				TenantID:          tenantID,
				Amount:            0,
				Provider:          "cashfree",
				ProviderPaymentAt: &recentPT,
			},
			hasCorrection: false,
			wantStatus:    http.StatusBadRequest,
			wantCode:      apierr.CodePaymentRefundNotEligible,
			wantSubstr:    "non-positive payment",
		},
		{
			name: "T3 corrected_payment_id (provider=manual, provider_payment_at=nil) -> 409 Conflict before gateway eligibility",
			payment: &domain.Payment{
				ID:                uuid.New(),
				PropertyID:        &propID,
				DueID:             dueID,
				TenantID:          tenantID,
				Amount:            450000,
				Provider:          "manual",
				ProviderPaymentAt: nil,
			},
			hasCorrection: true,
			wantStatus:    http.StatusConflict,
			wantSubstr:    "financial correction",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := &corrGuardFakeTx{
				payment:       tc.payment,
				hasCorrection: tc.hasCorrection,
			}
			idem := "idem-" + uuid.NewString()
			rfRow := &domain.GatewayRefund{
				ID:             uuid.New(),
				PaymentID:      tc.payment.ID,
				PropertyID:     propID,
				AmountPaise:    50000,
				Reason:         "Customer refund",
				Source:         "owner",
				IdempotencyKey: &idem,
			}
			req := OwnerRefundRequest{AmountPaise: 50000, Reason: "Customer refund"}
			err := prepareRefundTx(context.Background(), tx, propID, tc.payment, req, rfRow)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			var vErr *refundValidationErr
			if !errors.As(err, &vErr) {
				t.Fatalf("expected *refundValidationErr, got %T: %v", err, err)
			}
			if vErr.status != tc.wantStatus {
				t.Fatalf("expected HTTP status %d, got %d (msg=%q)", tc.wantStatus, vErr.status, vErr.msg)
			}
			if tc.wantCode != "" && vErr.code != tc.wantCode {
				t.Fatalf("expected code %q, got %q", tc.wantCode, vErr.code)
			}
			if tc.wantSubstr != "" && !strings.Contains(vErr.msg, tc.wantSubstr) {
				t.Fatalf("expected message containing %q, got %q", tc.wantSubstr, vErr.msg)
			}
			if tx.gatewayRefundInserts != 0 || tx.refundAllocationInserts != 0 || tx.paymentCommandInserts != 0 || tx.outboxEventInserts != 0 {
				t.Fatalf("expected zero inserts on rejection, got refunds=%d allocs=%d cmds=%d outbox=%d",
					tx.gatewayRefundInserts, tx.refundAllocationInserts, tx.paymentCommandInserts, tx.outboxEventInserts)
			}
		})
	}
}

func TestPrepareRefundTx_RollbackOnMidFlightFailure(t *testing.T) {
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	recentPT := time.Now().UTC().Add(-1 * time.Hour)

	for _, tc := range []struct {
		name           string
		failPaymentCmd bool
		failOutbox     bool
	}{
		{name: "payment_commands insert fails", failPaymentCmd: true},
		{name: "outbox_events insert fails", failOutbox: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &domain.Payment{
				ID:                uuid.New(),
				PropertyID:        &propID,
				DueID:             dueID,
				TenantID:          tenantID,
				Amount:            500000,
				Provider:          "cashfree",
				ProviderPaymentAt: &recentPT,
			}
			tx := &corrGuardFakeTx{
				payment: p,
			}
			if tc.failPaymentCmd {
				tx.failPaymentCmdErr = errors.New("injected payment_commands failure")
			}
			if tc.failOutbox {
				tx.failOutboxErr = errors.New("injected outbox_events failure")
			}

			idem := "idem-rb-" + uuid.NewString()
			rfRow := &domain.GatewayRefund{
				ID:             uuid.New(),
				PaymentID:      p.ID,
				PropertyID:     propID,
				AmountPaise:    50000,
				Reason:         "Rollback check",
				Source:         "owner",
				IdempotencyKey: &idem,
			}
			req := OwnerRefundRequest{AmountPaise: 50000, Reason: "Rollback check"}

			// Simulate WithinTx rollback behavior on error.
			err := prepareRefundTx(context.Background(), tx, propID, p, req, rfRow)
			if err == nil {
				_ = tx.Commit(context.Background())
				t.Fatal("expected prepareRefundTx to fail")
			}
			_ = tx.Rollback(context.Background())

			if tx.committed || !tx.rolledBack {
				t.Fatalf("expected rollback without commit (committed=%v rolledBack=%v)", tx.committed, tx.rolledBack)
			}
			if tx.gatewayRefundInserts != 0 || tx.refundAllocationInserts != 0 || tx.paymentCommandInserts != 0 || tx.outboxEventInserts != 0 {
				t.Fatalf("expected all staged writes rolled back, got refunds=%d allocs=%d cmds=%d outbox=%d",
					tx.gatewayRefundInserts, tx.refundAllocationInserts, tx.paymentCommandInserts, tx.outboxEventInserts)
			}
		})
	}
}

type corrGuardPayRepo struct {
	*mockRefundPaymentRepo
	hasCorrection map[uuid.UUID]bool
}

func (m *corrGuardPayRepo) HasCorrectionParticipation(_ context.Context, paymentID uuid.UUID) (bool, error) {
	return m.hasCorrection[paymentID], nil
}

type corrGuardApprovalStore struct {
	*mockPhase4ApprovalStore
	txFactory func() pgx.Tx
}

func (s *corrGuardApprovalStore) RecordApprovalAtomic(
	_ context.Context,
	requestID uuid.UUID,
	decision domain.RefundApprovalDecision,
	requiredApprovals int,
	onApproved func(tx pgx.Tx, req *domain.RefundApprovalRequest) error,
) (*domain.RefundApprovalRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	req, ok := s.requests[requestID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	req.Approvals = append(req.Approvals, decision)
	req.RequiredApprovals = requiredApprovals

	if onApproved != nil && s.txFactory != nil {
		tx := s.txFactory()
		if err := onApproved(tx, req); err != nil {
			_ = tx.Rollback(context.Background())
			req.Approvals = req.Approvals[:len(req.Approvals)-1]
			return nil, err
		}
		_ = tx.Commit(context.Background())
	}
	req.Status = domain.RefundApprovalDispatched
	cp := *req
	return &cp, nil
}

func TestT1_DualControlRefundFlow_BlocksCorrectedPaymentWith409(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	makerID := uuid.New()
	checkerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	cfPayID := "cf_pay_dual_t1"
	recentPT := time.Now().UTC().Add(-2 * time.Hour)

	origPayment := &domain.Payment{
		ID:                uuid.New(),
		PropertyID:        &propID,
		DueID:             dueID,
		TenantID:          tenantID,
		Amount:            500000,
		Provider:          "cashfree",
		CFPaymentID:       &cfPayID,
		ProviderPaymentID: &cfPayID,
		ProviderPaymentAt: &recentPT,
	}

	t.Run("executeCreateRefundRequest returns 409 Conflict when payment is in financial_corrections", func(t *testing.T) {
		gwRepo := &corrGuardPayRepo{
			mockRefundPaymentRepo: newMockRefundPaymentRepo(),
			hasCorrection:         map[uuid.UUID]bool{origPayment.ID: true},
		}
		_ = gwRepo.Create(context.Background(), origPayment)

		h := &Handlers{Deps: Deps{
			GatewayPaymentRepo: gwRepo,
			TenantStore:        &mockRefundTenantStore{t: &domain.Tenant{ID: tenantID, PropertyID: propID}},
			RefundApprovalRepo: newMockPhase4ApprovalStore(),
			OnboardingSettings: &stubOnboardingSettingsStore{},
		}}

		r := gin.New()
		r.POST("/owner/payments/:id/refund/requests", func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: makerID, PropertyID: &propID, Role: domain.RoleOwner})
			h.OwnerCreateRefundRequest(c)
		})

		body, _ := json.Marshal(map[string]any{"amount_paise": 50000, "reason": "Dual control T1 test"})
		req := httptest.NewRequest(http.MethodPost, "/owner/payments/"+origPayment.ID.String()+"/refund/requests", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-create-t1")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("OwnerApproveRefundRequest -> dispatchApprovedRefundTx -> prepareRefundTx returns 409 Conflict when corrected concurrently", func(t *testing.T) {
		gwRepo := &corrGuardPayRepo{
			mockRefundPaymentRepo: newMockRefundPaymentRepo(),
			hasCorrection:         map[uuid.UUID]bool{origPayment.ID: false},
		}
		_ = gwRepo.Create(context.Background(), origPayment)

		users := newPhase4UserStore()
		users.users[makerID] = &domain.User{ID: makerID, Phone: "+919000000011", Role: domain.RoleOwner, PropertyID: &propID, TokenVersion: 1}
		users.users[checkerID] = &domain.User{ID: checkerID, Phone: "+919000000012", Role: domain.RoleOwner, PropertyID: &propID, TokenVersion: 1}
		users.owners[propID] = []domain.User{*users.users[makerID], *users.users[checkerID]}

		fakeTx := &corrGuardFakeTx{
			payment:       origPayment,
			hasCorrection: true, // Payment was corrected after request creation!
		}
		approvalStore := &corrGuardApprovalStore{
			mockPhase4ApprovalStore: newMockPhase4ApprovalStore(),
			txFactory:               func() pgx.Tx { return fakeTx },
		}

		reqID := uuid.New()
		reason := "Concurrent correction test"
		approvalStore.requests[reqID] = &domain.RefundApprovalRequest{
			ID:                reqID,
			PropertyID:        propID,
			PaymentID:         origPayment.ID,
			TenantID:          tenantID,
			AmountPaise:       50000,
			Reason:            reason,
			IdempotencyKey:    "idem-approve-t1",
			RequestedBy:       makerID,
			RequestedByRole:   "owner",
			Status:            domain.RefundApprovalPending,
			RequiredApprovals: 1,
			MaterialHash:      domain.ComputeRefundMaterialHash(propID, origPayment.ID, tenantID, 50000, reason),
		}

		intents := &mockRefundIntentStore{
			byCF: map[string]*domain.PaymentIntent{
				cfPayID: {ID: uuid.New(), PropertyID: propID, ProviderOrderID: "order_t1_dual"},
			},
			byOrder: map[string]*domain.PaymentIntent{},
		}

		h := &Handlers{Deps: Deps{
			GatewayPaymentRepo: gwRepo,
			TenantStore:        &mockRefundTenantStore{t: &domain.Tenant{ID: tenantID, PropertyID: propID}},
			UserStore:          users,
			Auth:               &refundStepUpAuthService{validOTP: "123456"},
			RefundApprovalRepo: approvalStore,
			IntentStore:        intents,
			OnboardingSettings: &stubOnboardingSettingsStore{},
		}}

		r := gin.New()
		r.POST("/owner/refund-requests/:id/approve", func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: checkerID, PropertyID: &propID, Role: domain.RoleOwner, TokenVersion: 1})
			h.OwnerApproveRefundRequest(c)
		})

		body, _ := json.Marshal(map[string]any{"otp": "123456", "note": "Approve"})
		req := httptest.NewRequest(http.MethodPost, "/owner/refund-requests/"+reqID.String()+"/approve", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict from OwnerApproveRefundRequest -> prepareRefundTx, got %d: %s", rec.Code, rec.Body.String())
		}
		if fakeTx.committed || !fakeTx.rolledBack {
			t.Fatalf("expected tx rollback on 409, committed=%v rolledBack=%v", fakeTx.committed, fakeTx.rolledBack)
		}
		if fakeTx.gatewayRefundInserts != 0 || fakeTx.refundAllocationInserts != 0 || fakeTx.paymentCommandInserts != 0 || fakeTx.outboxEventInserts != 0 {
			t.Fatalf("expected zero inserts on approval 409, got refunds=%d allocs=%d cmds=%d outbox=%d",
				fakeTx.gatewayRefundInserts, fakeTx.refundAllocationInserts, fakeTx.paymentCommandInserts, fakeTx.outboxEventInserts)
		}
	})
}
