package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// atomicMemBankTxnStore simulates a single-transaction FOR UPDATE PostgreSQL store
// with full rollback on error and mutex-serialized row locks for concurrency testing.
type atomicMemBankTxnStore struct {
	mu             sync.Mutex
	txns           map[uuid.UUID]domain.BankTransaction
	journalLines   []domain.JournalLine
	journalKeys    map[string]struct{}
	failLedgerErr  error
	failUpdateErr  error
	ledgerPosts    int32
	settleCalls    int32
}

func newAtomicMemBankTxnStore(seed ...domain.BankTransaction) *atomicMemBankTxnStore {
	m := &atomicMemBankTxnStore{
		txns:        map[uuid.UUID]domain.BankTransaction{},
		journalKeys: map[string]struct{}{},
	}
	for _, t := range seed {
		m.txns[t.ID] = t
	}
	return m
}

func (m *atomicMemBankTxnStore) InsertTransaction(_ context.Context, _ pgx.Tx, _ *domain.BankTransaction) (bool, error) {
	return false, nil
}
func (m *atomicMemBankTxnStore) GetByID(_ context.Context, id uuid.UUID) (*domain.BankTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.txns[id]
	if !ok {
		return nil, postgres.ErrBankTransactionNotFound
	}
	cp := t
	return &cp, nil
}
func (m *atomicMemBankTxnStore) GetByPropertyAndID(_ context.Context, propID, id uuid.UUID) (*domain.BankTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.txns[id]
	if !ok || t.PropertyID != propID {
		return nil, postgres.ErrBankTransactionNotFound
	}
	cp := t
	return &cp, nil
}
func (m *atomicMemBankTxnStore) ListByProperty(_ context.Context, _ uuid.UUID, _ domain.BankTransactionFilter) ([]*domain.BankTransaction, int, error) {
	return nil, 0, nil
}
func (m *atomicMemBankTxnStore) UpdateStatus(_ context.Context, _ pgx.Tx, _ uuid.UUID, _ domain.BankTransactionStatus, _ *uuid.UUID, _ *uuid.UUID, _ *time.Time, _ *uuid.UUID) error {
	return errors.New("non-atomic UpdateStatus must not be called directly")
}
func (m *atomicMemBankTxnStore) Reclassify(_ context.Context, _ pgx.Tx, _ uuid.UUID, _ string, _ *uuid.UUID) error {
	return errors.New("non-atomic Reclassify must not be called directly")
}

func (m *atomicMemBankTxnStore) insertJournalLocked(lines []domain.JournalLine) error {
	if len(lines) == 0 {
		return nil
	}
	if m.failLedgerErr != nil {
		return m.failLedgerErr
	}
	for _, l := range lines {
		key := l.SourceType + ":" + l.SourceID.String() + ":" + l.LineKind
		if _, dup := m.journalKeys[key]; dup {
			return nil
		}
	}
	for _, l := range lines {
		key := l.SourceType + ":" + l.SourceID.String() + ":" + l.LineKind
		m.journalKeys[key] = struct{}{}
		m.journalLines = append(m.journalLines, l)
	}
	atomic.AddInt32(&m.ledgerPosts, 1)
	return nil
}

func (m *atomicMemBankTxnStore) ClassifyAtomic(_ context.Context, propID, txnID uuid.UUID, classification string, lines []domain.JournalLine) (*domain.BankTransaction, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.txns[txnID]
	if !ok || t.PropertyID != propID {
		return nil, false, postgres.ErrBankTransactionNotFound
	}
	if t.Classification == classification {
		cp := t
		return &cp, true, nil
	}
	if t.Status == domain.BankTxnMatched || t.Status == domain.BankTxnRefunded {
		return nil, false, postgres.ErrBankTransactionInvalidState
	}
	if t.Classification != "" && t.Classification != "unclassified" {
		return nil, false, postgres.ErrBankTransactionAlreadyClassified
	}
	if m.failUpdateErr != nil {
		return nil, false, m.failUpdateErr
	}
	if err := m.insertJournalLocked(lines); err != nil {
		return nil, false, err
	}
	t.Classification = classification
	m.txns[txnID] = t
	cp := t
	return &cp, false, nil
}

func (m *atomicMemBankTxnStore) RefundAtomic(_ context.Context, propID, txnID, actorID uuid.UUID, at time.Time, lines []domain.JournalLine) (*domain.BankTransaction, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.txns[txnID]
	if !ok || t.PropertyID != propID {
		return nil, false, postgres.ErrBankTransactionNotFound
	}
	if t.Status == domain.BankTxnRefunded {
		cp := t
		return &cp, true, nil
	}
	if t.Status == domain.BankTxnMatched {
		return nil, false, postgres.ErrBankTransactionInvalidState
	}
	if t.RowType != "credit" || t.AmountPaise <= 0 {
		return nil, false, postgres.ErrBankTransactionInvalidState
	}
	if m.failUpdateErr != nil {
		return nil, false, m.failUpdateErr
	}
	if err := m.insertJournalLocked(lines); err != nil {
		return nil, false, err
	}
	t.Status = domain.BankTxnRefunded
	t.MatchedBy = &actorID
	t.MatchedAt = &at
	m.txns[txnID] = t
	cp := t
	return &cp, false, nil
}

func (m *atomicMemBankTxnStore) ConfirmMatchAtomic(ctx context.Context, propID, txnID, dueID, actorID uuid.UUID, at time.Time, lines []domain.JournalLine, settleFn func(context.Context, pgx.Tx, *domain.BankTransaction) (*domain.Payment, error)) (*domain.BankTransaction, *domain.Payment, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.txns[txnID]
	if !ok || t.PropertyID != propID {
		return nil, nil, false, postgres.ErrBankTransactionNotFound
	}
	if t.Status == domain.BankTxnMatched {
		if t.MatchedDueID != nil && *t.MatchedDueID == dueID {
			cp := t
			return &cp, nil, true, nil
		}
		return nil, nil, false, postgres.ErrBankTransactionConflict
	}
	if t.Status == domain.BankTxnRefunded {
		return nil, nil, false, postgres.ErrBankTransactionInvalidState
	}
	if m.failUpdateErr != nil {
		return nil, nil, false, m.failUpdateErr
	}
	var pay *domain.Payment
	if settleFn != nil {
		var err error
		cp := t
		pay, err = settleFn(ctx, nil, &cp)
		if err != nil {
			return nil, nil, false, err
		}
		atomic.AddInt32(&m.settleCalls, 1)
	}
	if err := m.insertJournalLocked(lines); err != nil {
		return nil, nil, false, err
	}
	t.Status = domain.BankTxnMatched
	t.MatchedDueID = &dueID
	t.MatchedBy = &actorID
	t.MatchedAt = &at
	m.txns[txnID] = t
	cp := t
	return &cp, pay, false, nil
}

func TestPhase1B_F_P1_18_BankStatementAtomicityAndConcurrency(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propA := uuid.New()
	propB := uuid.New()
	ownerID := uuid.New()
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)

	newRouter := func(h *Handlers, callerProp uuid.UUID) *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: ownerID, PropertyID: &callerProp, Role: domain.RoleOwner})
			c.Next()
		})
		r.POST("/owner/statements/transactions/:id/classify", h.ClassifyBankTransaction)
		r.POST("/owner/statements/transactions/:id/refund", h.RefundBankTransaction)
		r.POST("/owner/statements/transactions/:id/confirm", h.ConfirmBankTransactionMatch)
		return r
	}

	t.Run("two simultaneous refunds produce exactly one ledger posting and idempotent retry", func(t *testing.T) {
		txnID := uuid.New()
		store := newAtomicMemBankTxnStore(domain.BankTransaction{
			ID: txnID, PropertyID: propA, RowType: "credit", AmountPaise: 500000, TxnDate: now, Status: domain.BankTxnUnmatched, Classification: "unclassified",
		})
		h := &Handlers{Deps: Deps{BankTxnRepo: store, Finance: finance.NewService(finance.NewMemoryStore(), nil), FinanceEnabled: true}}
		r := newRouter(h, propA)

		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodPost, "/owner/statements/transactions/"+txnID.String()+"/refund", nil)
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				codes[idx] = w.Code
			}(i)
		}
		wg.Wait()

		for _, code := range codes {
			if code != http.StatusOK {
				t.Fatalf("expected 200 OK on concurrent refunds, got %v", codes)
			}
		}
		if got := atomic.LoadInt32(&store.ledgerPosts); got != 1 {
			t.Fatalf("expected exactly 1 ledger posting across concurrent refunds, got %d", got)
		}
	})

	t.Run("concurrent conflicting classifications allow exactly one transition and reject second with 409", func(t *testing.T) {
		txnID := uuid.New()
		store := newAtomicMemBankTxnStore(domain.BankTransaction{
			ID: txnID, PropertyID: propA, RowType: "credit", AmountPaise: 250000, TxnDate: now, Status: domain.BankTxnUnmatched, Classification: "unclassified",
		})
		h := &Handlers{Deps: Deps{BankTxnRepo: store, Finance: finance.NewService(finance.NewMemoryStore(), nil), FinanceEnabled: true}}
		r := newRouter(h, propA)

		var wg sync.WaitGroup
		codes := make([]int, 2)
		choices := []string{"interest_income", "owner_equity"}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				b, _ := json.Marshal(map[string]string{"classification": choices[idx]})
				req := httptest.NewRequest(http.MethodPost, "/owner/statements/transactions/"+txnID.String()+"/classify", bytes.NewReader(b))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				codes[idx] = w.Code
			}(i)
		}
		wg.Wait()

		okCount, conflictCount := 0, 0
		for _, c := range codes {
			if c == http.StatusOK {
				okCount++
			} else if c == http.StatusConflict {
				conflictCount++
			}
		}
		if okCount != 1 || conflictCount != 1 {
			t.Fatalf("expected one 200 and one 409 on conflicting concurrent classifications, got %v", codes)
		}
		if got := atomic.LoadInt32(&store.ledgerPosts); got != 1 {
			t.Fatalf("expected exactly 1 ledger posting, got %d", got)
		}
	})

	t.Run("failure during ledger posting rolls back refund completely", func(t *testing.T) {
		txnID := uuid.New()
		store := newAtomicMemBankTxnStore(domain.BankTransaction{
			ID: txnID, PropertyID: propA, RowType: "credit", AmountPaise: 300000, TxnDate: now, Status: domain.BankTxnUnmatched, Classification: "unclassified",
		})
		store.failLedgerErr = errors.New("simulated ledger insert failure")
		h := &Handlers{Deps: Deps{BankTxnRepo: store, Finance: finance.NewService(finance.NewMemoryStore(), nil), FinanceEnabled: true}}
		r := newRouter(h, propA)

		req := httptest.NewRequest(http.MethodPost, "/owner/statements/transactions/"+txnID.String()+"/refund", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on ledger failure, got %d", w.Code)
		}
		after, _ := store.GetByPropertyAndID(context.Background(), propA, txnID)
		if after.Status != domain.BankTxnUnmatched {
			t.Fatalf("expected bank transaction status to remain unmatched after rollback, got %s", after.Status)
		}
	})

	t.Run("cross-property refund and classify rejected with 404 and zero mutations", func(t *testing.T) {
		txnID := uuid.New()
		store := newAtomicMemBankTxnStore(domain.BankTransaction{
			ID: txnID, PropertyID: propA, RowType: "credit", AmountPaise: 400000, TxnDate: now, Status: domain.BankTxnUnmatched, Classification: "unclassified",
		})
		h := &Handlers{Deps: Deps{BankTxnRepo: store, Finance: finance.NewService(finance.NewMemoryStore(), nil), FinanceEnabled: true}}
		r := newRouter(h, propB) // caller owns propB, txn belongs to propA

		req := httptest.NewRequest(http.MethodPost, "/owner/statements/transactions/"+txnID.String()+"/refund", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for cross-property refund, got %d", w.Code)
		}

		b, _ := json.Marshal(map[string]string{"classification": "interest_income"})
		req2 := httptest.NewRequest(http.MethodPost, "/owner/statements/transactions/"+txnID.String()+"/classify", bytes.NewReader(b))
		req2.Header.Set("Content-Type", "application/json")
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, req2)
		if w2.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for cross-property classify, got %d", w2.Code)
		}
		if got := atomic.LoadInt32(&store.ledgerPosts); got != 0 {
			t.Fatalf("expected 0 ledger postings on cross-property attempts, got %d", got)
		}
	})

	t.Run("ConfirmMatchAtomic two simultaneous confirmations produce single settle and rollback on ledger failure", func(t *testing.T) {
		txnID := uuid.New()
		dueID := uuid.New()
		store := newAtomicMemBankTxnStore(domain.BankTransaction{
			ID: txnID, PropertyID: propA, RowType: "credit", AmountPaise: 700000, TxnDate: now, Status: domain.BankTxnUnmatched, Classification: "unclassified",
		})
		lines, err := finance.MakeLines(propA, txnID, "unapplied_allocation", now, []finance.LineSpec{
			{Account: domain.AcctUnappliedReceipts, Debit: 700000, LineKind: "unapplied_receipt_allocated_dr"},
			{Account: domain.AcctRentRevenue, Credit: 700000, LineKind: "due_earned_cr"},
		})
		if err != nil {
			t.Fatalf("MakeLines: %v", err)
		}
		settleFn := func(_ context.Context, _ pgx.Tx, locked *domain.BankTransaction) (*domain.Payment, error) {
			return &domain.Payment{ID: uuid.New(), DueID: dueID, Amount: locked.AmountPaise}, nil
		}

		// 1. Failure during ledger posting rolls back bank_transactions status.
		store.failLedgerErr = errors.New("closed period LG001")
		if _, _, _, err := store.ConfirmMatchAtomic(context.Background(), propA, txnID, dueID, ownerID, now, lines, settleFn); err == nil {
			t.Fatalf("expected error on ledger failure")
		}
		afterFail, _ := store.GetByPropertyAndID(context.Background(), propA, txnID)
		if afterFail.Status != domain.BankTxnUnmatched {
			t.Fatalf("expected unmatched after rollback, got %s", afterFail.Status)
		}

		// 2. Two simultaneous confirmations settle exactly once and post exactly once.
		store.failLedgerErr = nil
		atomic.StoreInt32(&store.settleCalls, 0)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, _, _, errs[idx] = store.ConfirmMatchAtomic(context.Background(), propA, txnID, dueID, ownerID, now, lines, settleFn)
			}(i)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil {
				t.Fatalf("expected nil errors on concurrent idempotent confirm, got %v", errs)
			}
		}
		if got := atomic.LoadInt32(&store.settleCalls); got != 1 {
			t.Fatalf("expected exactly 1 settle call across concurrent confirms, got %d", got)
		}
		if got := atomic.LoadInt32(&store.ledgerPosts); got != 1 {
			t.Fatalf("expected exactly 1 ledger post across concurrent confirms, got %d", got)
		}
	})
}
