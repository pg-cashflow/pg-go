package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type m3FakeTx struct {
	receipt        *domain.UnmatchedGatewayReceipt
	payment        *domain.Payment
	intentUpdateErr error
	insertedPayArgs []any
	ledgerOutboxSQL string
	ledgerPayload   []byte
	ledgerCount     int
	creditUpdates   int
	payInserts      int
}

func (tx *m3FakeTx) Begin(context.Context) (pgx.Tx, error)       { return tx, nil }
func (tx *m3FakeTx) Commit(context.Context) error                { return nil }
func (tx *m3FakeTx) Rollback(context.Context) error              { return nil }
func (tx *m3FakeTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (tx *m3FakeTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (tx *m3FakeTx) LargeObjects() pgx.LargeObjects                        { return pgx.LargeObjects{} }
func (tx *m3FakeTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (tx *m3FakeTx) Conn() *pgx.Conn { return nil }
func (tx *m3FakeTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, nil
}

func (tx *m3FakeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	norm := normalizeSQL(sql)
	switch {
	case strings.HasPrefix(norm, "insert into payments "):
		tx.payInserts++
		tx.insertedPayArgs = args
	case strings.Contains(norm, "insert into ledger_outbox_events"):
		tx.ledgerCount++
		tx.ledgerOutboxSQL = sql
		if len(args) >= 4 {
			if b, ok := args[3].([]byte); ok {
				tx.ledgerPayload = b
			}
		}
	case strings.Contains(norm, "update payment_intents set status = 'paid'"):
		if tx.intentUpdateErr != nil {
			return pgconn.CommandTag{}, tx.intentUpdateErr
		}
	case strings.Contains(norm, "update tenants set credit_balance_paise"):
		tx.creditUpdates++
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (tx *m3FakeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	norm := normalizeSQL(sql)
	switch {
	case strings.Contains(norm, "from unmatched_gateway_receipts"):
		r := tx.receipt
		return pgUnitRow{scanFn: func(dest ...any) error {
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
			*(dest[18].(**string)) = r.ResolutionAction
			*(dest[20].(**string)) = r.ResolutionIdempotencyKey
			return nil
		}}
	case strings.Contains(norm, "select id from tenants where id = $1 for update"):
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = *tx.receipt.TenantID
			return nil
		}}
	case strings.Contains(norm, "from payments where id=$1 for update"):
		p := tx.payment
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = p.ID
			var duePtr *uuid.UUID
			if p.DueID != uuid.Nil {
				d := p.DueID
				duePtr = &d
			}
			*(dest[1].(**uuid.UUID)) = duePtr
			*(dest[2].(*uuid.UUID)) = p.TenantID
			*(dest[7].(*string)) = p.Provider
			*(dest[8].(*int64)) = p.Amount
			*(dest[9].(*domain.MatchedBy)) = p.MatchedBy
			*(dest[13].(*bool)) = p.IsUnapplied
			*(dest[15].(**uuid.UUID)) = p.PropertyID
			return nil
		}}
	case strings.Contains(norm, "select exists") && strings.Contains(norm, "from financial_corrections"):
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*bool)) = false
			return nil
		}}
	case strings.Contains(norm, "from gateway_refunds"):
		return pgUnitRow{scanFn: func(dest ...any) error {
			*(dest[0].(*int64)) = 0
			*(dest[1].(*int64)) = 0
			return nil
		}}
	}
	return pgUnitRow{scanFn: func(...any) error { return pgx.ErrNoRows }}
}

func TestM3_ResolveUnmatchedReceiptAsCredit_GuardsAndAccounting(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	receiptID := uuid.New()
	actorID := uuid.New()

	newNilPaymentReceipt := func() *domain.UnmatchedGatewayReceipt {
		return &domain.UnmatchedGatewayReceipt{
			ID:                receiptID,
			PaymentIntentID:   &intentID,
			DueID:             &dueID,
			TenantID:          &tenantID,
			PropertyID:        &propID,
			PaymentID:         nil,
			Provider:          "cashfree",
			ProviderOrderID:   "ord_m3",
			ProviderPaymentID: "cf_m3",
			AmountPaise:       150000,
			Currency:          "INR",
			Status:            domain.ReceiptStatusHeld,
		}
	}

	t.Run("PaymentID nil sets due_id NULL, is_unapplied true, MatchedByCashfree, enqueues payment_mirror, credits once", func(t *testing.T) {
		tx := &m3FakeTx{receipt: newNilPaymentReceipt()}
		repo := NewPaymentRepo(tx)
		p, err := repo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, actorID, "idem-m3-1", "credit note")
		if err != nil {
			t.Fatalf("ResolveUnmatchedReceiptAsCredit: %v", err)
		}
		if p.DueID != uuid.Nil {
			t.Fatalf("expected DueID == uuid.Nil to block auto-allocate trigger, got %s", p.DueID)
		}
		if !p.IsUnapplied {
			t.Fatal("expected IsUnapplied == true for PaymentID == nil branch")
		}
		if p.MatchedBy != domain.MatchedByCashfree {
			t.Fatalf("expected MatchedByCashfree (Dr AcctGatewayClearing), got %s", p.MatchedBy)
		}
		if tx.payInserts != 1 || tx.insertedPayArgs[2] != nil {
			t.Fatalf("expected 1 payment insert with SQL NULL due_id (args[2]), got inserts=%d due_id=%v", tx.payInserts, tx.insertedPayArgs[2])
		}
		if tx.creditUpdates != 1 {
			t.Fatalf("expected exactly 1 tenant credit update, got %d", tx.creditUpdates)
		}
		if tx.ledgerCount != 1 {
			t.Fatalf("expected 1 ledger_outbox_events insert (payment_mirror), got %d", tx.ledgerCount)
		}
		var mp domain.PaymentMirrorPayload
		if err := json.Unmarshal(tx.ledgerPayload, &mp); err != nil {
			t.Fatalf("unmarshal payment_mirror payload: %v", err)
		}
		if mp.UnappliedPaise != 150000 || !mp.IsUnapplied || mp.MatchedBy != domain.MatchedByCashfree {
			t.Fatalf("unexpected payment_mirror payload: %+v", mp)
		}
	})

	t.Run("PaymentID nil propagates payment_intents UPDATE error", func(t *testing.T) {
		boom := errors.New("intent update failed")
		tx := &m3FakeTx{receipt: newNilPaymentReceipt(), intentUpdateErr: boom}
		repo := NewPaymentRepo(tx)
		if _, err := repo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, actorID, "idem-m3-2", ""); !errors.Is(err, boom) {
			t.Fatalf("expected wrapped intent error %v, got %v", boom, err)
		}
	})

	t.Run("rejects non-INR currency", func(t *testing.T) {
		for _, cur := range []string{"USD", "UNKNOWN", "", "EUR"} {
			r := newNilPaymentReceipt()
			r.Currency = cur
			tx := &m3FakeTx{receipt: r}
			repo := NewPaymentRepo(tx)
			if _, err := repo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, actorID, "idem-cur", ""); err == nil {
				t.Fatalf("expected error for currency %q", cur)
			}
			if tx.payInserts != 0 || tx.creditUpdates != 0 || tx.ledgerCount != 0 {
				t.Fatalf("expected zero mutations for currency %q", cur)
			}
		}
	})

	t.Run("rejects amount_paise <= 0", func(t *testing.T) {
		for _, amt := range []int64{0, -500} {
			r := newNilPaymentReceipt()
			r.AmountPaise = amt
			tx := &m3FakeTx{receipt: r}
			repo := NewPaymentRepo(tx)
			if _, err := repo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, actorID, "idem-amt", ""); err == nil {
				t.Fatalf("expected error for amount_paise=%d", amt)
			}
		}
	})

	t.Run("rejects non-held receipt status", func(t *testing.T) {
		for _, st := range []string{domain.ReceiptStatusResolving, "dismissed"} {
			r := newNilPaymentReceipt()
			r.Status = st
			tx := &m3FakeTx{receipt: r}
			repo := NewPaymentRepo(tx)
			if _, err := repo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, actorID, "idem-st", ""); err == nil {
				t.Fatalf("expected error for status=%q", st)
			}
		}
	})

	t.Run("rejects missing property_id", func(t *testing.T) {
		r := newNilPaymentReceipt()
		r.PropertyID = nil
		tx := &m3FakeTx{receipt: r}
		repo := NewPaymentRepo(tx)
		if _, err := repo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, actorID, "idem-prop", ""); !errors.Is(err, ErrReceiptCreditInvalid) {
			t.Fatalf("expected ErrReceiptCreditInvalid for nil property_id, got %v", err)
		}
	})

	t.Run("PaymentID non-nil rejects mismatched identity, provider, or already-applied payment", func(t *testing.T) {
		payID := uuid.New()
		otherProp := uuid.New()
		otherTenant := uuid.New()
		cases := []struct {
			name    string
			pay     *domain.Payment
			wantErr error
		}{
			{
				name:    "amount mismatch",
				pay:     &domain.Payment{ID: payID, PropertyID: &propID, TenantID: tenantID, Amount: 149999, Provider: "cashfree", IsUnapplied: true},
				wantErr: ErrReceiptCreditInvalid,
			},
			{
				name:    "property mismatch",
				pay:     &domain.Payment{ID: payID, PropertyID: &otherProp, TenantID: tenantID, Amount: 150000, Provider: "cashfree", IsUnapplied: true},
				wantErr: ErrReceiptCreditInvalid,
			},
			{
				name:    "tenant mismatch",
				pay:     &domain.Payment{ID: payID, PropertyID: &propID, TenantID: otherTenant, Amount: 150000, Provider: "cashfree", IsUnapplied: true},
				wantErr: ErrReceiptCreditInvalid,
			},
			{
				name:    "provider mismatch",
				pay:     &domain.Payment{ID: payID, PropertyID: &propID, TenantID: tenantID, Amount: 150000, Provider: "manual", IsUnapplied: true},
				wantErr: ErrReceiptCreditInvalid,
			},
			{
				name:    "already applied payment",
				pay:     &domain.Payment{ID: payID, PropertyID: &propID, TenantID: tenantID, Amount: 150000, Provider: "cashfree", IsUnapplied: false},
				wantErr: ErrReceiptNotHeld,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := newNilPaymentReceipt()
				r.PaymentID = &payID
				tx := &m3FakeTx{receipt: r, payment: tc.pay}
				repo := NewPaymentRepo(tx)
				_, err := repo.ResolveUnmatchedReceiptAsCredit(ctx, receiptID, actorID, "idem-pay-guard", "")
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got %v, want %v", err, tc.wantErr)
				}
				if tx.creditUpdates != 0 || tx.ledgerCount != 0 {
					t.Fatalf("expected zero mutations on rejection, got credit=%d ledger=%d", tx.creditUpdates, tx.ledgerCount)
				}
			})
		}
	})
}
