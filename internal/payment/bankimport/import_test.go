package bankimport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/csv"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type stubBankWriter struct {
	inserted map[uuid.UUID]bool
	txns     []*domain.BankTransaction
	err      error
}

func (s *stubBankWriter) InsertTransaction(_ context.Context, _ pgx.Tx, txn *domain.BankTransaction) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	if s.inserted == nil {
		s.inserted = make(map[uuid.UUID]bool)
	}
	if s.inserted[txn.ID] {
		return false, nil
	}
	s.inserted[txn.ID] = true
	s.txns = append(s.txns, txn)
	return true, nil
}

func (s *stubBankWriter) UpdateStatus(_ context.Context, _ pgx.Tx, _ uuid.UUID, _ domain.BankTransactionStatus, _, _ *uuid.UUID, _ *time.Time, _ *uuid.UUID) error {
	return nil
}

type stubLedger struct {
	calls int
	err   error
}

func (s *stubLedger) MirrorBankStatementCredit(_ context.Context, _, _ uuid.UUID, _ int64, _ time.Time) error {
	s.calls++
	return s.err
}

type stubMatcher struct {
	res   *payment.MatchResult
	calls int
}

func (s *stubMatcher) SuggestMatch(_ context.Context, _ uuid.UUID, _ int64, _ time.Time, _ string) (*payment.MatchResult, error) {
	s.calls++
	return s.res, nil
}

func TestImport_CreditSuggestedDebitAndDuplicate(t *testing.T) {
	propID := uuid.New()
	dueID := uuid.New()
	day := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)

	bank := &stubBankWriter{}
	ledger := &stubLedger{}
	matcher := &stubMatcher{
		res: &payment.MatchResult{
			Due:             &domain.Due{ID: dueID},
			IsDeterministic: true,
		},
	}

	ptrInt64 := func(v int64) *int64 { return &v }
	rows := []csv.Row{
		{Type: csv.RowTypeCredit, Date: day, AmountPaise: 500000, TxnID: "UTR1", Note: "RENT-1", BalancePaise: ptrInt64(1000000), Occurrence: 1},
		{Type: csv.RowTypeCredit, Date: day, AmountPaise: 100000, TxnID: "REV1", IsReversal: true, BalancePaise: ptrInt64(1100000), Occurrence: 1},
		{Type: csv.RowTypeDebit, Date: day, AmountPaise: 20000, TxnID: "DEB1", IsInternalTransfer: true, BalancePaise: ptrInt64(1080000), Occurrence: 1},
	}

	res, err := Import(context.Background(), bank, ledger, matcher, Input{
		PropertyID:     propID,
		Rows:           rows,
		FinanceEnabled: true,
	})
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if res.Suggested != 1 || res.Unmatched != 1 || res.Debits != 1 || res.Duplicates != 0 {
		t.Fatalf("unexpected result counts: %+v", res)
	}
	if matcher.calls != 1 {
		t.Fatalf("expected SuggestMatch called once (skipping reversal), got %d", matcher.calls)
	}
	if ledger.calls != 2 {
		t.Fatalf("expected MirrorBankStatementCredit called for 2 credits only, got %d", ledger.calls)
	}
	if bank.txns[0].ConfidenceScore != 1.00 || bank.txns[0].SuggestedDueID == nil || *bank.txns[0].SuggestedDueID != dueID {
		t.Fatalf("expected deterministic match persisted on credit txn, got %+v", bank.txns[0])
	}

	// Re-importing the exact same rows should count duplicates and still retry ledger mirror.
	res2, err := Import(context.Background(), bank, ledger, matcher, Input{
		PropertyID:     propID,
		Rows:           rows,
		FinanceEnabled: true,
	})
	if err != nil {
		t.Fatalf("re-import failed: %v", err)
	}
	if res2.Duplicates != 3 {
		t.Fatalf("expected 3 duplicates on re-import, got %+v", res2)
	}
	if ledger.calls != 4 {
		t.Fatalf("expected ledger mirror retry on duplicate credits (total 4), got %d", ledger.calls)
	}
}

func TestImport_SafeErrors(t *testing.T) {
	propID := uuid.New()
	row := csv.Row{Type: csv.RowTypeCredit, Date: time.Now(), AmountPaise: 1000, TxnID: "T1", Occurrence: 1}

	_, err := Import(context.Background(), &stubBankWriter{err: errors.New("db down")}, nil, nil, Input{
		PropertyID: propID,
		Rows:       []csv.Row{row},
	})
	var impErr *Error
	if !errors.As(err, &impErr) || impErr.Message != "failed to record bank transaction" {
		t.Fatalf("expected safe bank Error, got %v", err)
	}

	_, err = Import(context.Background(), &stubBankWriter{}, &stubLedger{err: errors.New("ledger down")}, nil, Input{
		PropertyID:     propID,
		Rows:           []csv.Row{row},
		FinanceEnabled: true,
	})
	if !errors.As(err, &impErr) || impErr.Message != "failed to record financial entry" {
		t.Fatalf("expected safe ledger Error, got %v", err)
	}
}
