package finance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type failingSumStore struct {
	*MemoryStore
	failAccount string
	failErr     error
}

func (f *failingSumStore) SumAccount(ctx context.Context, propertyID uuid.UUID, account string, from, to time.Time) (int64, int64, error) {
	if account == f.failAccount {
		return 0, 0, f.failErr
	}
	return f.MemoryStore.SumAccount(ctx, propertyID, account, from, to)
}

func (f *failingSumStore) SumAccountNetCredit(ctx context.Context, propertyID uuid.UUID, account string, from, to time.Time) (int64, error) {
	if account == f.failAccount {
		return 0, f.failErr
	}
	return f.MemoryStore.SumAccountNetCredit(ctx, propertyID, account, from, to)
}

func TestOperatingSummary_VoidedExpenseNetsToZero(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }

	pid := uuid.New()
	ownerID := uuid.New()
	period := "2026-09"

	// Post 10,000 INR rent revenue.
	rentLines, err := MakeLines(pid, uuid.New(), "payment", now, []LineSpec{
		{Account: domain.AcctBank, Debit: 1_000_000, LineKind: "bank_dr"},
		{Account: domain.AcctRentRevenue, Credit: 1_000_000, LineKind: "rent_cr"},
	})
	if err != nil {
		t.Fatalf("MakeLines rent: %v", err)
	}
	if err := mem.InsertJournal(ctx, rentLines); err != nil {
		t.Fatalf("InsertJournal rent: %v", err)
	}

	// Create and approve an expense (3,000 INR), then void it.
	exp, _, err := svc.CreateExpense(ctx, CreateExpenseInput{
		PropertyID:     pid,
		ActorID:        ownerID,
		ActorRole:      string(domain.RoleOwner),
		CategoryCode:   "repairs",
		AmountPaise:    300_000,
		IdempotencyKey: "exp-void-test-1",
		OccurredAt:     now,
	})
	if err != nil {
		t.Fatalf("CreateExpense: %v", err)
	}
	if _, err := svc.VoidExpense(ctx, VoidExpenseInput{
		PropertyID: pid,
		ExpenseID:  exp.ID,
		ActorID:    ownerID,
		ActorRole:  domain.PayerOwner,
		Reason:     "duplicate entry",
	}); err != nil {
		t.Fatalf("VoidExpense: %v", err)
	}

	sum, err := svc.OperatingSummary(ctx, pid, period, 1_000_000)
	if err != nil {
		t.Fatalf("OperatingSummary: %v", err)
	}
	if sum.OpexPaise != 0 {
		t.Fatalf("expected net OpexPaise=0 after voiding expense, got %d", sum.OpexPaise)
	}
	if sum.OCFPaise != 1_000_000 {
		t.Fatalf("expected OCFPaise=1000000 after voiding expense, got %d", sum.OCFPaise)
	}

	payback, err := svc.GetCapitalPaybackReport(ctx, pid)
	if err != nil {
		t.Fatalf("GetCapitalPaybackReport: %v", err)
	}
	if payback.CumulativeOCFPaise != 1_000_000 {
		t.Fatalf("expected CumulativeOCFPaise=1000000 after voiding expense, got %d", payback.CumulativeOCFPaise)
	}
}

func TestOperatingSummaryAndPayback_PropagateStoreErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("db connection lost")
	pid := uuid.New()

	for _, acct := range []string{
		domain.AcctRentRevenue,
		domain.AcctUtilityRecoveryRevenue,
		domain.AcctOperatingExpense,
		domain.AcctPaymentProcessingExpense,
		domain.AcctLoyaltyExpense,
	} {
		t.Run("OperatingSummary_"+acct, func(t *testing.T) {
			fs := &failingSumStore{MemoryStore: NewMemoryStore(), failAccount: acct, failErr: boom}
			svc := NewService(fs, nil)
			if _, err := svc.OperatingSummary(ctx, pid, "2026-09", 0); !errors.Is(err, boom) {
				t.Fatalf("expected error %v for account %s, got %v", boom, acct, err)
			}
		})
		t.Run("GetCapitalPaybackReport_"+acct, func(t *testing.T) {
			fs := &failingSumStore{MemoryStore: NewMemoryStore(), failAccount: acct, failErr: boom}
			svc := NewService(fs, nil)
			if _, err := svc.GetCapitalPaybackReport(ctx, pid); !errors.Is(err, boom) {
				t.Fatalf("expected error %v for account %s, got %v", boom, acct, err)
			}
		})
	}
}
