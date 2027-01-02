package postgres

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

func TestC1_ResolveAppPropertyScope(t *testing.T) {
	propA := uuid.New()
	propB := uuid.New()

	t.Run("app_missing_ctx_non_nil_explicit_backfills", func(t *testing.T) {
		ctx, err := resolveAppPropertyScope(context.Background(), "", propA)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got, ok := requestscope.PropertyIDFromContext(ctx)
		if !ok || got != propA {
			t.Fatalf("got property=%v ok=%v, want %v", got, ok, propA)
		}
	})

	t.Run("app_explicit_role_missing_ctx_non_nil_explicit_backfills", func(t *testing.T) {
		ctx, err := resolveAppPropertyScope(context.Background(), DBRoleApp, propA)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got, ok := requestscope.PropertyIDFromContext(ctx)
		if !ok || got != propA {
			t.Fatalf("got property=%v ok=%v, want %v", got, ok, propA)
		}
	})

	t.Run("app_present_same_id_preserves_ctx", func(t *testing.T) {
		in := requestscope.WithPropertyID(context.Background(), propA)
		ctx, err := resolveAppPropertyScope(in, DBRoleApp, propA)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got, ok := requestscope.PropertyIDFromContext(ctx)
		if !ok || got != propA {
			t.Fatalf("got property=%v ok=%v, want %v", got, ok, propA)
		}
	})

	t.Run("app_present_different_id_rejects_mismatch", func(t *testing.T) {
		in := requestscope.WithPropertyID(context.Background(), propA)
		_, err := resolveAppPropertyScope(in, DBRoleApp, propB)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("app_missing_ctx_nil_explicit_fails_closed", func(t *testing.T) {
		_, err := resolveAppPropertyScope(context.Background(), "", uuid.Nil)
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
	})

	t.Run("app_present_ctx_nil_explicit_preserves_ctx", func(t *testing.T) {
		in := requestscope.WithPropertyID(context.Background(), propA)
		ctx, err := resolveAppPropertyScope(in, "", uuid.Nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got, ok := requestscope.PropertyIDFromContext(ctx)
		if !ok || got != propA {
			t.Fatalf("got property=%v ok=%v, want %v", got, ok, propA)
		}
	})

	for _, role := range []string{DBRoleMaint, DBRoleWorker, DBRolePlatformOps} {
		t.Run("non_app_role_"+role+"_passes_through", func(t *testing.T) {
			in := context.Background()
			ctx, err := resolveAppPropertyScope(in, role, uuid.Nil)
			if err != nil {
				t.Fatalf("unexpected error for role %s: %v", role, err)
			}
			if _, ok := requestscope.PropertyIDFromContext(ctx); ok {
				t.Fatalf("expected no property injected for role %s", role)
			}
		})
	}
}

// TestC1_FailClosedBeforeTx verifies that FinanceRepo and PayoutRepo atomic methods
// reject property scope mismatches and missing scopes BEFORE attempting to open a transaction
// (proven with a nil pool: if a tx were opened first, it would panic or return nil-pool error).
func TestC1_FailClosedBeforeTx(t *testing.T) {
	propA := uuid.New()
	propB := uuid.New()
	ctxA := requestscope.WithPropertyID(context.Background(), propA)

	fRepo := NewFinanceRepo(nil)
	pRepo := NewPayoutRepo(nil)

	t.Run("InsertCapitalAtomic_mismatch", func(t *testing.T) {
		err := fRepo.InsertCapitalAtomic(ctxA, &domain.CapitalTransaction{PropertyID: propB}, nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("InsertCapitalAtomic_missing_scope", func(t *testing.T) {
		err := fRepo.InsertCapitalAtomic(context.Background(), &domain.CapitalTransaction{}, nil)
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
	})

	t.Run("DecideApprovalAtomic_mismatch", func(t *testing.T) {
		err := fRepo.DecideApprovalAtomic(ctxA, &domain.ApprovalRequest{PropertyID: propB}, nil, nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("InsertExpenseAtomic_mismatch", func(t *testing.T) {
		err := fRepo.InsertExpenseAtomic(ctxA, &domain.Expense{PropertyID: propB}, nil, nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("VoidExpenseAtomic_missing_scope", func(t *testing.T) {
		err := fRepo.VoidExpenseAtomic(context.Background(), uuid.New(), domain.ExpenseApproved, nil, domain.ExpenseVoid{ActorRole: string(domain.RoleOwner)})
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
	})

	t.Run("RecordExpensePaymentAtomic_mismatch", func(t *testing.T) {
		_, err := fRepo.RecordExpensePaymentAtomic(ctxA, &domain.ExpensePayment{PropertyID: propB}, nil, nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("InsertReimbursementAtomic_mismatch", func(t *testing.T) {
		err := fRepo.InsertReimbursementAtomic(ctxA, &domain.ManagerReimbursement{PropertyID: propB}, nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("ListUnbatchedPendingPayoutItemsPaginated_mismatch", func(t *testing.T) {
		_, _, err := pRepo.ListUnbatchedPendingPayoutItemsPaginated(ctxA, propB, 10, nil, nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("CreateBatchFromUnbatchedItems_mismatch", func(t *testing.T) {
		_, _, err := pRepo.CreateBatchFromUnbatchedItems(ctxA, propB, uuid.New(), "B-1", []byte("secret"), nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("TryLockBatchDispatch_missing_scope", func(t *testing.T) {
		_, _, err := pRepo.TryLockBatchDispatch(context.Background(), uuid.New())
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
	})

	t.Run("TryLockBatchDispatch_rejects_nested_tx", func(t *testing.T) {
		type dummyTx struct{ pgx.Tx }
		nestedCtx := ContextWithTx(ctxA, &dummyTx{})
		_, _, err := pRepo.TryLockBatchDispatch(nestedCtx, uuid.New())
		if err == nil || !strings.Contains(err.Error(), "existing transaction") {
			t.Fatalf("got err=%v, want existing transaction rejection", err)
		}
	})

	t.Run("FinanceRepo_nil_struct_guards", func(t *testing.T) {
		if err := fRepo.InsertCapitalAtomic(ctxA, nil, nil); err == nil {
			t.Fatal("expected error for nil CapitalTransaction")
		}
		if err := fRepo.DecideApprovalAtomic(ctxA, nil, nil, nil); err == nil {
			t.Fatal("expected error for nil ApprovalRequest")
		}
		if err := fRepo.InsertExpenseAtomic(ctxA, nil, nil, nil); err == nil {
			t.Fatal("expected error for nil Expense")
		}
		if _, err := fRepo.RecordExpensePaymentAtomic(ctxA, nil, nil, nil); err == nil {
			t.Fatal("expected error for nil ExpensePayment")
		}
		if err := fRepo.InsertReimbursementAtomic(ctxA, nil, nil); err == nil {
			t.Fatal("expected error for nil ManagerReimbursement")
		}
	})

	t.Run("InitiateBatchTransferTx_missing_scope", func(t *testing.T) {
		_, _, err := pRepo.InitiateBatchTransferTx(context.Background(), uuid.New())
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
	})

	t.Run("ReconcilePayoutItemWithOutbox_mismatch", func(t *testing.T) {
		err := pRepo.ReconcilePayoutItemWithOutbox(ctxA, propB, uuid.New(), 100, domain.PayoutSucceeded, nil, nil, nil, nil)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("DisburseDepartureCashUnderLock_mismatch", func(t *testing.T) {
		_, err := pRepo.DisburseDepartureCashUnderLock(ctxA, DisburseCashParams{
			DepartureID: uuid.New(),
			PropertyID:  propB,
			ReceiptRef:  "CASH-1",
		})
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("InsertJournal_empty_lines_noop", func(t *testing.T) {
		if err := fRepo.InsertJournal(context.Background(), nil); err != nil {
			t.Fatalf("got err=%v, want nil", err)
		}
	})

	t.Run("InsertJournal_missing_scope", func(t *testing.T) {
		err := fRepo.InsertJournal(context.Background(), []domain.JournalLine{
			{ID: uuid.New(), PropertyID: uuid.Nil, AccountCode: domain.AcctBank, DebitPaise: 100},
			{ID: uuid.New(), PropertyID: uuid.Nil, AccountCode: domain.AcctRentRevenue, CreditPaise: 100},
		})
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
	})

	t.Run("InsertJournal_line_nil_property_after_valid_first", func(t *testing.T) {
		err := fRepo.InsertJournal(ctxA, []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctBank, DebitPaise: 100},
			{ID: uuid.New(), PropertyID: uuid.Nil, AccountCode: domain.AcctRentRevenue, CreditPaise: 100},
		})
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
	})

	t.Run("InsertJournal_mismatch_ctx", func(t *testing.T) {
		err := fRepo.InsertJournal(ctxA, []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propB, AccountCode: domain.AcctBank, DebitPaise: 100},
			{ID: uuid.New(), PropertyID: propB, AccountCode: domain.AcctRentRevenue, CreditPaise: 100},
		})
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("InsertJournal_mixed_line_properties", func(t *testing.T) {
		err := fRepo.InsertJournal(context.Background(), []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propA, AccountCode: domain.AcctBank, DebitPaise: 100},
			{ID: uuid.New(), PropertyID: propB, AccountCode: domain.AcctRentRevenue, CreditPaise: 100},
		})
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})

	t.Run("SaveTieOut_missing_scope_leaves_id_unmodified", func(t *testing.T) {
		tieOut := &domain.PeriodTieOut{
			PropertyID:  uuid.Nil,
			PeriodMonth: "2026-10",
			Status:      "open",
		}
		err := fRepo.SaveTieOut(context.Background(), tieOut)
		if !errors.Is(err, ErrPropertyScopeMissing) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMissing", err)
		}
		if tieOut.ID != uuid.Nil {
			t.Fatalf("SaveTieOut mutated ID to %v on missing-scope failure, want uuid.Nil", tieOut.ID)
		}
	})

	t.Run("SaveTieOut_mismatch_leaves_id_unmodified", func(t *testing.T) {
		tieOut := &domain.PeriodTieOut{
			PropertyID:  propB,
			PeriodMonth: "2026-10",
			Status:      "open",
		}
		err := fRepo.SaveTieOut(ctxA, tieOut)
		if !errors.Is(err, ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
		if tieOut.ID != uuid.Nil {
			t.Fatalf("SaveTieOut mutated ID to %v on mismatch failure, want uuid.Nil", tieOut.ID)
		}
	})

	t.Run("SaveTieOut_nil_struct", func(t *testing.T) {
		if err := fRepo.SaveTieOut(ctxA, nil); err == nil {
			t.Fatal("expected error for nil PeriodTieOut")
		}
	})
}

// TestC1_NoRawPoolBegin asserts that none of the C-1 repository files retain raw
// r.pool.Begin( calls (which bypass role and RLS GUC initialization).
// The intentional beginPlatformOpsTx helper uses pool.Begin(ctx), not r.pool.Begin(ctx).
func TestC1_NoRawPoolBegin(t *testing.T) {
	files := []string{
		"finance_repo.go",
		"finance_repo_expense.go",
		"payout_repo.go",
	}
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		lines := strings.Split(string(data), "\n")
		for idx, line := range lines {
			if strings.Contains(line, "r.pool.Begin(") {
				t.Errorf("%s:%d still calls raw r.pool.Begin(: %s", name, idx+1, strings.TrimSpace(line))
			}
		}
	}
}
