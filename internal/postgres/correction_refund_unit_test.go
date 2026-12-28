package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type pgUnitRow struct {
	scanFn func(dest ...any) error
}

func (r pgUnitRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

type pgUnitUUIDPtrRows struct {
	ids []*uuid.UUID
	idx int
}

func (r *pgUnitUUIDPtrRows) Close()                                       {}
func (r *pgUnitUUIDPtrRows) Err() error                                   { return nil }
func (r *pgUnitUUIDPtrRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *pgUnitUUIDPtrRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *pgUnitUUIDPtrRows) Values() ([]any, error)                       { return nil, nil }
func (r *pgUnitUUIDPtrRows) RawValues() [][]byte                          { return nil }
func (r *pgUnitUUIDPtrRows) Conn() *pgx.Conn                              { return nil }
func (r *pgUnitUUIDPtrRows) Next() bool {
	if r.idx >= len(r.ids) {
		return false
	}
	r.idx++
	return true
}
func (r *pgUnitUUIDPtrRows) Scan(dest ...any) error {
	*(dest[0].(**uuid.UUID)) = r.ids[r.idx-1]
	return nil
}

type sweepCandidate struct {
	refundID     uuid.UUID
	paymentID    uuid.UUID
	correctionID uuid.UUID
	propertyID   uuid.UUID
	tenantID     uuid.UUID
	amountPaise  int64
}

type sweepCandidateRows struct {
	items []sweepCandidate
	idx   int
}

func (r *sweepCandidateRows) Close()                                       {}
func (r *sweepCandidateRows) Err() error                                   { return nil }
func (r *sweepCandidateRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *sweepCandidateRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *sweepCandidateRows) Values() ([]any, error)                       { return nil, nil }
func (r *sweepCandidateRows) RawValues() [][]byte                          { return nil }
func (r *sweepCandidateRows) Conn() *pgx.Conn                              { return nil }
func (r *sweepCandidateRows) Next() bool {
	if r.idx >= len(r.items) {
		return false
	}
	r.idx++
	return true
}
func (r *sweepCandidateRows) Scan(dest ...any) error {
	c := r.items[r.idx-1]
	*(dest[0].(*uuid.UUID)) = c.refundID
	*(dest[1].(*uuid.UUID)) = c.paymentID
	*(dest[2].(*uuid.UUID)) = c.correctionID
	*(dest[3].(*uuid.UUID)) = c.propertyID
	*(dest[4].(*uuid.UUID)) = c.tenantID
	*(dest[5].(*int64)) = c.amountPaise
	return nil
}

type pgUnitReconcileTx struct {
	pgx.Tx
	payment            *domain.Payment
	due                *domain.Due
	receipt            *domain.UnmatchedGatewayReceipt
	correctionID       uuid.UUID
	hasCorrection      bool
	refundAggRefunded  int64
	refundAggReserved  int64
	existingExceptions map[uuid.UUID]uuid.UUID // refundID -> excID
	failExcInsertErr   error

	// Recorded telemetry
	ops                  []string
	outboxInserts        []outboxInsertRecord
	ledgerOutboxInserts  int
	dueUpdates           int
	refundAllocDeletes   int
	unmatchedTouchCount  int
	paymentUpdates       int
	tenantCreditUpdates  int
	sweepLimitArg        int
	sweepCandidates      []sweepCandidate
	persistedRefundState string
}

type outboxInsertRecord struct {
	eventType string
	propID    uuid.UUID
	tenantID  *uuid.UUID
	payload   []byte
	dedupKey  string
}

func (tx *pgUnitReconcileTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "INSERT INTO outbox_events"):
		rec := outboxInsertRecord{
			eventType: args[0].(string),
			propID:    args[1].(uuid.UUID),
		}
		if b, ok := args[3].([]byte); ok {
			rec.payload = b
			if len(args) >= 5 {
				if dk, ok := args[4].(string); ok {
					rec.dedupKey = dk
				}
			}
		} else if len(args) >= 5 {
			if b, ok := args[4].([]byte); ok {
				rec.payload = b
			}
		}
		if ptr, ok := args[2].(*uuid.UUID); ok {
			rec.tenantID = ptr
		}
		tx.outboxInserts = append(tx.outboxInserts, rec)
		tx.ops = append(tx.ops, "insert_outbox_events")
	case strings.Contains(sql, "INSERT INTO ledger_outbox_events"):
		tx.ledgerOutboxInserts++
		tx.ops = append(tx.ops, "insert_ledger_outbox")
	case strings.Contains(sql, "UPDATE dues SET"):
		tx.dueUpdates++
		tx.ops = append(tx.ops, "update_dues")
	case strings.Contains(sql, "DELETE FROM refund_allocations"):
		tx.refundAllocDeletes++
		tx.ops = append(tx.ops, "delete_refund_allocations")
	case strings.Contains(sql, "UPDATE unmatched_gateway_receipts"):
		tx.unmatchedTouchCount++
		tx.ops = append(tx.ops, "update_unmatched_receipt")
	case strings.Contains(sql, "UPDATE payments"):
		tx.paymentUpdates++
		tx.ops = append(tx.ops, "update_payments")
	case strings.Contains(sql, "UPDATE tenants"):
		tx.tenantCreditUpdates++
		tx.ops = append(tx.ops, "update_tenants_credit")
	}
	return pgconn.NewCommandTag("EXEC 1"), nil
}

func (tx *pgUnitReconcileTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "SELECT due_id FROM refund_allocations"):
		// Deliberately return empty refund_allocations (mismatching ref.AmountPaise) to verify
		// T5 bypasses ErrRefundAllocationMismatch when a financial correction exists.
		return &pgUnitUUIDPtrRows{}, nil
	case strings.Contains(sql, "SELECT due_id FROM payment_allocations"):
		if tx.payment != nil && tx.payment.DueID != uuid.Nil {
			d := tx.payment.DueID
			return &pgUnitUUIDPtrRows{ids: []*uuid.UUID{&d}}, nil
		}
		return &pgUnitUUIDPtrRows{}, nil
	case strings.Contains(sql, "FROM gateway_refunds gr") && strings.Contains(sql, "JOIN financial_corrections fc"):
		if len(args) > 0 {
			if l, ok := args[0].(int); ok {
				tx.sweepLimitArg = l
			}
		}
		return &sweepCandidateRows{items: tx.sweepCandidates}, nil
	default:
		return &pgUnitUUIDPtrRows{}, nil
	}
}

func (tx *pgUnitReconcileTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "FROM unmatched_gateway_receipts WHERE id = $1 FOR UPDATE"):
		tx.ops = append(tx.ops, "lock_unmatched_receipt")
		return pgUnitRow{scanFn: func(dest ...any) error {
			if tx.receipt == nil {
				return pgx.ErrNoRows
			}
			r := tx.receipt
			*(dest[0].(*uuid.UUID)) = r.ID
			*(dest[1].(**uuid.UUID)) = r.PropertyID
			*(dest[2].(**uuid.UUID)) = r.PaymentIntentID
			*(dest[3].(**uuid.UUID)) = r.DueID
			*(dest[4].(**uuid.UUID)) = r.TenantID
			*(dest[5].(**uuid.UUID)) = r.PaymentID
			*(dest[6].(*string)) = r.Provider
			*(dest[7].(*string)) = r.ProviderOrderID
			*(dest[8].(*string)) = r.ProviderPaymentID
			*(dest[9].(**string)) = r.CFPaymentID
			*(dest[10].(*int64)) = r.AmountPaise
			*(dest[11].(*string)) = r.Currency
			*(dest[12].(**string)) = r.PaymentMethod
			*(dest[13].(*string)) = r.FailureReason
			*(dest[14].(*[]byte)) = r.RawPayload
			*(dest[15].(*string)) = r.Status
			*(dest[16].(**time.Time)) = r.ResolvedAt
			*(dest[17].(**uuid.UUID)) = r.ResolvedBy
			*(dest[18].(**string)) = r.ResolutionAction
			*(dest[19].(**uuid.UUID)) = r.ResolutionRefundID
			*(dest[20].(**string)) = r.ResolutionIdempotencyKey
			*(dest[21].(**string)) = r.ResolutionNotes
			*(dest[22].(**time.Time)) = r.HeldNotifiedAt
			*(dest[23].(**time.Time)) = r.ResolutionNotifiedAt
			*(dest[24].(*time.Time)) = r.CreatedAt
			*(dest[25].(*time.Time)) = r.UpdatedAt
			return nil
		}}
	case strings.Contains(sql, "FROM unmatched_gateway_receipts WHERE resolution_refund_id"):
		tx.ops = append(tx.ops, "lock_unmatched_receipt")
		return pgUnitRow{scanFn: func(...any) error { return pgx.ErrNoRows }}
	case strings.Contains(sql, "FROM tenants WHERE id = $1 FOR UPDATE"):
		tx.ops = append(tx.ops, "lock_tenant")
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = tx.payment.TenantID
			return nil
		}}
	case strings.Contains(sql, "FROM dues WHERE id=$1") && !strings.Contains(sql, "FOR UPDATE"):
		return pgUnitRow{scanFn: func(dest ...any) error {
			if tx.due == nil {
				return pgx.ErrNoRows
			}
			d := tx.due
			*(dest[0].(*uuid.UUID)) = d.ID
			*(dest[1].(*string)) = d.DueCode
			*(dest[2].(*uuid.UUID)) = d.TenantID
			*(dest[3].(*uuid.UUID)) = d.PropertyID
			*(dest[4].(*domain.DueKind)) = d.Kind
			*(dest[5].(*int64)) = d.Amount
			*(dest[6].(*int64)) = d.OriginalAmount
			*(dest[7].(*time.Time)) = d.PeriodStart
			*(dest[8].(*time.Time)) = d.PeriodEnd
			*(dest[9].(*time.Time)) = d.DueDate
			*(dest[10].(*domain.DueStatus)) = d.Status
			*(dest[11].(**time.Time)) = d.PaidAt
			*(dest[12].(**int64)) = d.ContractualCeilingPaise
			*(dest[13].(*time.Time)) = d.CreatedAt
			*(dest[14].(*time.Time)) = d.UpdatedAt
			return nil
		}}
	case strings.Contains(sql, "FROM payments WHERE id=$1 FOR UPDATE"):
		tx.ops = append(tx.ops, "lock_payment_for_update")
		return scanMockPaymentRow(tx.payment)
	case strings.Contains(sql, "FROM payments WHERE id=$1"):
		return scanMockPaymentRow(tx.payment)
	case strings.Contains(sql, "SELECT id FROM payments WHERE id = $1 FOR UPDATE"):
		tx.ops = append(tx.ops, "lock_payment")
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = tx.payment.ID
			return nil
		}}
	case strings.Contains(sql, "SELECT id FROM gateway_refunds WHERE id = $1 FOR UPDATE"):
		tx.ops = append(tx.ops, "lock_gateway_refund")
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = uuid.New()
			return nil
		}}
	case strings.Contains(sql, "INSERT INTO gateway_refunds"):
		tx.ops = append(tx.ops, "upsert_gateway_refund")
		return pgUnitRow{scanFn: func(dest ...any) error {
			refID := args[0].(uuid.UUID)
			reqStatus := args[9].(string)
			// Forward-only status merge in SQL.
			if tx.persistedRefundState == domain.RefundStatusSucceeded {
				reqStatus = domain.RefundStatusSucceeded
			}
			tx.persistedRefundState = reqStatus
			*(dest[0].(*uuid.UUID)) = refID
			*(dest[1].(*string)) = reqStatus
			return nil
		}}
	case strings.Contains(sql, "SELECT id, property_id") && strings.Contains(sql, "FROM financial_corrections"):
		return pgUnitRow{scanFn: func(dest ...any) error {
			if !tx.hasCorrection {
				return pgx.ErrNoRows
			}
			*(dest[0].(*uuid.UUID)) = tx.correctionID
			*(dest[1].(*uuid.UUID)) = *tx.payment.PropertyID
			return nil
		}}
	case strings.Contains(sql, "SELECT EXISTS") && strings.Contains(sql, "FROM financial_corrections"):
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*bool)) = tx.hasCorrection
			return nil
		}}
	case strings.Contains(sql, "COALESCE(SUM(CASE WHEN status = 'succeeded'"):
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int64)) = tx.refundAggRefunded
			*(dest[1].(*int64)) = tx.refundAggReserved
			return nil
		}}
	case strings.Contains(sql, "INSERT INTO payment_reconciliation_exceptions"):
		tx.ops = append(tx.ops, "insert_recon_exception")
		return pgUnitRow{scanFn: func(dest ...any) error {
			if tx.failExcInsertErr != nil {
				return tx.failExcInsertErr
			}
			refundID := args[2].(uuid.UUID)
			if tx.existingExceptions == nil {
				tx.existingExceptions = make(map[uuid.UUID]uuid.UUID)
			}
			if _, exists := tx.existingExceptions[refundID]; exists {
				// Simulates ON CONFLICT (refund_id, exception_type) DO NOTHING RETURNING id.
				return pgx.ErrNoRows
			}
			excID := uuid.New()
			tx.existingExceptions[refundID] = excID
			*(dest[0].(*uuid.UUID)) = excID
			return nil
		}}
	default:
		return pgUnitRow{scanFn: func(...any) error { return nil }}
	}
}

func scanMockPaymentRow(p *domain.Payment) pgx.Row {
	return pgUnitRow{scanFn: func(dest ...any) error {
		if p == nil {
			return pgx.ErrNoRows
		}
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
}

func TestT5T6_ReconcileRefundTransition_WithCorrection(t *testing.T) {
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	payID := uuid.New()
	corrID := uuid.New()
	refundID := uuid.New()

	p := &domain.Payment{
		ID:         payID,
		PropertyID: &propID,
		DueID:      dueID,
		TenantID:   tenantID,
		Amount:     500000,
		Provider:   "cashfree",
		MatchedBy:  domain.MatchedByCashfree,
	}
	d := &domain.Due{
		ID:             dueID,
		PropertyID:     propID,
		TenantID:       tenantID,
		Kind:           domain.DueKindRent,
		Amount:         0,
		OriginalAmount: 500000,
		Status:         domain.DueStatusPaid,
	}

	t.Run("T5 delayed succeeded webhook after correction records exception & 1 alert, skips dues/ledger, bypasses ErrRefundAllocationMismatch", func(t *testing.T) {
		tx := &pgUnitReconcileTx{
			payment:       p,
			due:           d,
			correctionID:  corrID,
			hasCorrection: true,
		}
		repo := NewPaymentRepo(tx)
		ref := &domain.GatewayRefund{
			ID:          refundID,
			PaymentID:   payID,
			PropertyID:  propID,
			Provider:    "cashfree",
			AmountPaise: 500000,
			Status:      domain.RefundStatusPending,
		}

		if err := repo.ReconcileRefundTransition(context.Background(), ref, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("expected T5 ReconcileRefundTransition to succeed and bypass allocation mismatch, got: %v", err)
		}
		if ref.Status != domain.RefundStatusSucceeded || tx.persistedRefundState != domain.RefundStatusSucceeded {
			t.Fatalf("expected refund status succeeded, got ref=%q db=%q", ref.Status, tx.persistedRefundState)
		}
		if len(tx.existingExceptions) != 1 {
			t.Fatalf("expected 1 open payment_reconciliation_exceptions row, got %d", len(tx.existingExceptions))
		}
		if len(tx.outboxInserts) != 1 {
			t.Fatalf("expected 1 EvtReconcilingAlert outbox row, got %d", len(tx.outboxInserts))
		}
		alert := tx.outboxInserts[0]
		if alert.eventType != string(domain.EvtReconcilingAlert) {
			t.Fatalf("expected eventType=%q, got %q", domain.EvtReconcilingAlert, alert.eventType)
		}
		expectedDedup := "pay_recon_exception:" + tx.existingExceptions[refundID].String()
		if alert.dedupKey != expectedDedup {
			t.Fatalf("expected dedupKey=%q, got %q", expectedDedup, alert.dedupKey)
		}
		var payload map[string]any
		if err := json.Unmarshal(alert.payload, &payload); err != nil {
			t.Fatalf("unmarshal alert payload: %v", err)
		}
		if payload["type"] != "refund_after_correction" || payload["refund_id"] != refundID.String() {
			t.Fatalf("unexpected alert payload: %v", payload)
		}
		if tx.dueUpdates != 0 || tx.ledgerOutboxInserts != 0 {
			t.Fatalf("expected dues and ledger untouched, got dueUpdates=%d ledgerOutboxInserts=%d", tx.dueUpdates, tx.ledgerOutboxInserts)
		}

		// T6: Duplicate succeeded webhook delivery -> idempotent: 1 exception, 1 alert (0 new alerts).
		if err := repo.ReconcileRefundTransition(context.Background(), ref, domain.RefundStatusSucceeded); err != nil {
			t.Fatalf("T6 duplicate succeeded webhook should be idempotent, got: %v", err)
		}
		if len(tx.existingExceptions) != 1 {
			t.Fatalf("T6 expected 1 exception total, got %d", len(tx.existingExceptions))
		}
		if len(tx.outboxInserts) != 1 {
			t.Fatalf("T6 expected zero duplicate outbox alerts (total=1), got %d", len(tx.outboxInserts))
		}
		if tx.dueUpdates != 0 || tx.ledgerOutboxInserts != 0 {
			t.Fatalf("T6 expected zero due/ledger changes, got dueUpdates=%d ledger=%d", tx.dueUpdates, tx.ledgerOutboxInserts)
		}
	})

	t.Run("T5 terminal failed/cancelled transition with correction cleans stray allocations and creates 0 exceptions", func(t *testing.T) {
		for _, status := range []string{domain.RefundStatusFailed, domain.RefundStatusCancelled} {
			tx := &pgUnitReconcileTx{
				payment:       p,
				due:           d,
				correctionID:  corrID,
				hasCorrection: true,
			}
			repo := NewPaymentRepo(tx)
			ref := &domain.GatewayRefund{
				ID:          uuid.New(),
				PaymentID:   payID,
				PropertyID:  propID,
				Provider:    "cashfree",
				AmountPaise: 500000,
				Status:      domain.RefundStatusPending,
			}
			if err := repo.ReconcileRefundTransition(context.Background(), ref, status); err != nil {
				t.Fatalf("failed/cancelled reconcile (%s): %v", status, err)
			}
			if tx.refundAllocDeletes != 1 {
				t.Fatalf("expected 1 refund_allocations cleanup delete, got %d", tx.refundAllocDeletes)
			}
			if len(tx.existingExceptions) != 0 || len(tx.outboxInserts) != 0 {
				t.Fatalf("expected 0 exceptions and 0 alerts on %s, got exc=%d outbox=%d",
					status, len(tx.existingExceptions), len(tx.outboxInserts))
			}
			if tx.dueUpdates != 0 || tx.ledgerOutboxInserts != 0 {
				t.Fatalf("expected zero due/ledger writes, got due=%d ledger=%d", tx.dueUpdates, tx.ledgerOutboxInserts)
			}
		}
	})

	t.Run("Rollback when inserting payment_reconciliation_exceptions fails reverts refund status and writes zero alerts", func(t *testing.T) {
		tx := &pgUnitReconcileTx{
			payment:          p,
			due:              d,
			correctionID:     corrID,
			hasCorrection:    true,
			failExcInsertErr: errors.New("injected exception insert failure"),
		}
		repo := NewPaymentRepo(tx)
		origTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		ref := &domain.GatewayRefund{
			ID:          refundID,
			PaymentID:   payID,
			PropertyID:  propID,
			Provider:    "cashfree",
			AmountPaise: 500000,
			Status:      domain.RefundStatusPending,
			UpdatedAt:   origTime,
		}
		err := repo.ReconcileRefundTransition(context.Background(), ref, domain.RefundStatusSucceeded)
		if err == nil {
			t.Fatal("expected ReconcileRefundTransition to fail when exception insert fails")
		}
		if ref.Status != domain.RefundStatusPending {
			t.Fatalf("expected ref.Status reverted to %q, got %q", domain.RefundStatusPending, ref.Status)
		}
		if !ref.UpdatedAt.Equal(origTime) {
			t.Fatalf("expected ref.UpdatedAt reverted to %v, got %v", origTime, ref.UpdatedAt)
		}
		if len(tx.existingExceptions) != 0 || len(tx.outboxInserts) != 0 {
			t.Fatalf("expected 0 exceptions and 0 alerts on rollback, got exc=%d alerts=%d",
				len(tx.existingExceptions), len(tx.outboxInserts))
		}
	})
}

func TestT4_ResolveUnmatchedReceiptAsCredit_LockOrderAndGuards(t *testing.T) {
	propID := uuid.New()
	tenantID := uuid.New()
	receiptID := uuid.New()
	paymentID := uuid.New()
	actorID := uuid.New()

	baseReceipt := func() *domain.UnmatchedGatewayReceipt {
		return &domain.UnmatchedGatewayReceipt{
			ID:                receiptID,
			PropertyID:        &propID,
			TenantID:          &tenantID,
			PaymentID:         &paymentID,
			Provider:          "cashfree",
			ProviderOrderID:   "order_unm_1",
			ProviderPaymentID: "cf_unm_1",
			AmountPaise:       100000,
			Currency:          "INR",
			Status:            domain.ReceiptStatusHeld,
		}
	}

	t.Run("enforces canonical lock order 0 -> 1 -> 3 before mutating", func(t *testing.T) {
		tx := &pgUnitReconcileTx{
			receipt: baseReceipt(),
			payment: &domain.Payment{
				ID:          paymentID,
				PropertyID:  &propID,
				TenantID:    tenantID,
				Amount:      100000,
				Provider:    "cashfree",
				IsUnapplied: true,
			},
		}
		repo := NewPaymentRepo(tx)
		res, err := repo.ResolveUnmatchedReceiptAsCredit(context.Background(), receiptID, actorID, "idem-credit-1", "Apply credit")
		if err != nil {
			t.Fatalf("ResolveUnmatchedReceiptAsCredit failed: %v", err)
		}
		if res == nil || res.IsUnapplied {
			t.Fatalf("expected payment marked applied, got %+v", res)
		}
		wantOrder := []string{
			"lock_unmatched_receipt",
			"lock_tenant",
			"lock_payment_for_update",
			"update_payments",
			"insert_ledger_outbox",
			"update_tenants_credit",
			"update_unmatched_receipt",
			"insert_outbox_events",
		}
		if len(tx.ops) != len(wantOrder) {
			t.Fatalf("expected ops %v, got %v", wantOrder, tx.ops)
		}
		for i := range wantOrder {
			if tx.ops[i] != wantOrder[i] {
				t.Fatalf("op[%d] = %q, want %q (all=%v)", i, tx.ops[i], wantOrder[i], tx.ops)
			}
		}
	})

	t.Run("rejects payment with correction participation, active refund, or amount <= 0", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			amount        int64
			hasCorrection bool
			refunded      int64
			reserved      int64
		}{
			{name: "non-positive payment", amount: -1000},
			{name: "correction participation", amount: 100000, hasCorrection: true},
			{name: "existing succeeded refund", amount: 100000, refunded: 50000},
			{name: "pending reserved refund", amount: 100000, reserved: 50000},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tx := &pgUnitReconcileTx{
					receipt: baseReceipt(),
					payment: &domain.Payment{
						ID:          paymentID,
						PropertyID:  &propID,
						TenantID:    tenantID,
						Amount:      tc.amount,
						Provider:    "cashfree",
						IsUnapplied: true,
					},
					hasCorrection:     tc.hasCorrection,
					refundAggRefunded: tc.refunded,
					refundAggReserved: tc.reserved,
				}
				repo := NewPaymentRepo(tx)
				if _, err := repo.ResolveUnmatchedReceiptAsCredit(context.Background(), receiptID, actorID, "idem-reject", "note"); err == nil {
					t.Fatal("expected ResolveUnmatchedReceiptAsCredit to reject ineligible payment")
				}
				if tx.paymentUpdates != 0 || tx.tenantCreditUpdates != 0 || tx.unmatchedTouchCount != 0 {
					t.Fatalf("expected zero mutations on rejection, got pay=%d credit=%d receipt=%d",
						tx.paymentUpdates, tx.tenantCreditUpdates, tx.unmatchedTouchCount)
				}
			})
		}
	})
}

func TestReconcileUncapturedRefundCorrectionExceptions_BoundedAndIdempotent(t *testing.T) {
	propID := uuid.New()
	tenantID := uuid.New()
	payID := uuid.New()
	corrID := uuid.New()
	ref1 := uuid.New()
	ref2 := uuid.New()

	tx := &pgUnitReconcileTx{
		sweepCandidates: []sweepCandidate{
			{refundID: ref1, paymentID: payID, correctionID: corrID, propertyID: propID, tenantID: tenantID, amountPaise: 50000},
			{refundID: ref2, paymentID: payID, correctionID: corrID, propertyID: propID, tenantID: tenantID, amountPaise: 25000},
		},
	}
	repo := NewPaymentRepo(tx)

	// Passing limit <= 0 must default to bounded 50.
	created, err := repo.ReconcileUncapturedRefundCorrectionExceptions(context.Background(), 0)
	if err != nil {
		t.Fatalf("sweep failed: %v", err)
	}
	if tx.sweepLimitArg != 50 {
		t.Fatalf("expected default bounded limit=50, got %d", tx.sweepLimitArg)
	}
	if created != 2 || len(tx.existingExceptions) != 2 || len(tx.outboxInserts) != 2 {
		t.Fatalf("expected 2 created exceptions and 2 alerts, got created=%d exc=%d alerts=%d",
			created, len(tx.existingExceptions), len(tx.outboxInserts))
	}

	// Second sweep against same candidates (simulating concurrent race / ON CONFLICT DO NOTHING) -> 0 new alerts.
	created2, err := repo.ReconcileUncapturedRefundCorrectionExceptions(context.Background(), 25)
	if err != nil {
		t.Fatalf("second sweep failed: %v", err)
	}
	if tx.sweepLimitArg != 25 {
		t.Fatalf("expected explicit bounded limit=25, got %d", tx.sweepLimitArg)
	}
	if created2 != 0 || len(tx.outboxInserts) != 2 {
		t.Fatalf("expected idempotent 0 new creations on repeat, got created2=%d totalAlerts=%d", created2, len(tx.outboxInserts))
	}
}
