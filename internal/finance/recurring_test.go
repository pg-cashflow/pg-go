package finance

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type mockPropsLister struct {
	props []domain.Property
}

func (m *mockPropsLister) List(_ context.Context) ([]domain.Property, error) {
	return m.props, nil
}

func TestRecurringExpenseScheduler(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)

	pid := uuid.New()
	ownerID := uuid.New()
	mem.SetPropertyOwnerUserID(pid, ownerID)

	// Register a custom fixed category for this property.
	mem.SetCategoryCostBehavior(pid, "security_retainer", "fixed")

	asOf := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return asOf }
	period := "2026-09"

	// 1. Fixed category with AutoAccrue=false (default disabled) -> MUST NOT accrue.
	_ = mem.UpsertBudget(ctx, &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "salary",
		PeriodMonth:  period,
		AmountPaise:  3000000,
		AutoAccrue:   false,
	})
	// 2. System fixed categories with AutoAccrue=true -> MUST accrue as pending_approval.
	internetBudget := &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "internet",
		PeriodMonth:  period,
		AmountPaise:  500000,
		AutoAccrue:   true,
	}
	_ = mem.UpsertBudget(ctx, internetBudget)
	leaseBudget := &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "lease",
		PeriodMonth:  period,
		AmountPaise:  50000000,
		AutoAccrue:   true,
	}
	_ = mem.UpsertBudget(ctx, leaseBudget)
	// 3. Custom fixed category with AutoAccrue=true -> MUST accrue as pending_approval.
	customBudget := &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "security_retainer",
		PeriodMonth:  period,
		AmountPaise:  1200000,
		AutoAccrue:   true,
	}
	_ = mem.UpsertBudget(ctx, customBudget)
	// 4. Variable categories even with AutoAccrue=true -> MUST NOT accrue.
	_ = mem.UpsertBudget(ctx, &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "food",
		PeriodMonth:  period,
		AmountPaise:  8000000,
		AutoAccrue:   true,
	})
	_ = mem.UpsertBudget(ctx, &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "electricity",
		PeriodMonth:  period,
		AmountPaise:  4000000,
		AutoAccrue:   true,
	})
	// 5. OCF target budget even with AutoAccrue=true -> MUST NOT accrue.
	_ = mem.UpsertBudget(ctx, &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "ocf",
		PeriodMonth:  period,
		AmountPaise:  15000000,
		AutoAccrue:   true,
	})
	// 6. Unknown / unmapped category even with AutoAccrue=true -> MUST NOT accrue.
	_ = mem.UpsertBudget(ctx, &domain.Budget{
		PropertyID:   pid,
		CategoryCode: "unknown_custom_cat",
		PeriodMonth:  period,
		AmountPaise:  900000,
		AutoAccrue:   true,
	})

	props := &mockPropsLister{
		props: []domain.Property{
			{
				ID:   pid,
				Name: "Test PG",
			},
		},
	}

	scheduler := NewRecurringExpenseScheduler(svc, mem, props)

	// First execution: should generate exactly 3 pending_approval recurring expenses.
	if err := scheduler.ProcessRecurringExpenses(ctx, asOf); err != nil {
		t.Fatalf("ProcessRecurringExpenses failed: %v", err)
	}

	expenses, err := mem.ListExpenses(ctx, pid)
	if err != nil {
		t.Fatalf("list expenses: %v", err)
	}
	if len(expenses) != 3 {
		t.Fatalf("expected exactly 3 recurring expenses (internet, lease, security_retainer), got %d", len(expenses))
	}

	gotCats := map[string]domain.Expense{}
	for _, e := range expenses {
		gotCats[e.CategoryCode] = e
		if e.Status != domain.ExpensePendingApproval {
			t.Fatalf("category %s: expected pending_approval (never auto-approved), got %s", e.CategoryCode, e.Status)
		}
		if !e.IsRecurring {
			t.Fatalf("category %s: expected IsRecurring=true", e.CategoryCode)
		}
		if e.CreatedBy != ownerID {
			t.Fatalf("category %s: expected created_by=%v, got %v", e.CategoryCode, ownerID, e.CreatedBy)
		}
	}
	for _, want := range []string{"internet", "lease", "security_retainer"} {
		if _, ok := gotCats[want]; !ok {
			t.Fatalf("missing expected recurring expense for category %q", want)
		}
	}

	// Zero journal entries must exist before explicit owner approval.
	jBefore, err := mem.ListJournal(ctx, pid, time.Time{}, time.Time{}, "")
	if err != nil {
		t.Fatalf("list journal before approval: %v", err)
	}
	if len(jBefore) != 0 {
		t.Fatalf("expected 0 journal lines before approval, got %d", len(jBefore))
	}

	// Approval requests must exist for all 3 and include source budget metadata.
	approvals, err := mem.ListApprovals(ctx, pid, "pending")
	if err != nil {
		t.Fatalf("list pending approvals: %v", err)
	}
	if len(approvals) != 3 {
		t.Fatalf("expected 3 pending approval requests, got %d", len(approvals))
	}
	for _, a := range approvals {
		if a.RequestedBy != ownerID {
			t.Fatalf("approval %s: expected requested_by=%v, got %v", a.ID, ownerID, a.RequestedBy)
		}
		if a.CreatedAt.IsZero() {
			t.Fatalf("approval %s: expected non-zero created_at", a.ID)
		}
		if !strings.Contains(a.Note, "source_budget_id=") || !strings.Contains(a.Note, "period="+period) || !strings.Contains(a.Note, "source_ref=recurring:budget:") {
			t.Fatalf("approval %s: missing required audit metadata in Note: %q", a.ID, a.Note)
		}
	}

	// Second execution: must be idempotent with zero duplicates.
	if err := scheduler.ProcessRecurringExpenses(ctx, asOf); err != nil {
		t.Fatalf("second ProcessRecurringExpenses must succeed idempotently, got: %v", err)
	}
	expensesAfter, err := mem.ListExpenses(ctx, pid)
	if err != nil {
		t.Fatalf("list expenses after second run: %v", err)
	}
	if len(expensesAfter) != 3 {
		t.Fatalf("expected still 3 expenses after duplicate run, got %d", len(expensesAfter))
	}
	approvalsAfter, err := mem.ListApprovals(ctx, pid, "pending")
	if err != nil {
		t.Fatalf("list approvals after second run: %v", err)
	}
	if len(approvalsAfter) != 3 {
		t.Fatalf("expected still 3 pending approvals after duplicate run, got %d", len(approvalsAfter))
	}

	// Explicit owner approval via DecideApproval posts balanced journal entries.
	firstApproval := approvals[0]
	if err := svc.DecideApproval(ctx, pid, ownerID, firstApproval.ID, true, "approved fixed recurring expense"); err != nil {
		t.Fatalf("DecideApproval failed: %v", err)
	}
	jAfter, err := mem.ListJournal(ctx, pid, time.Time{}, time.Time{}, "")
	if err != nil {
		t.Fatalf("list journal after approval: %v", err)
	}
	if len(jAfter) != 2 {
		t.Fatalf("expected 2 balanced journal lines after approving 1 recurring expense, got %d", len(jAfter))
	}
	var drSum, crSum int64
	for _, l := range jAfter {
		drSum += l.DebitPaise
		crSum += l.CreditPaise
	}
	if drSum != firstApproval.AmountPaise || crSum != firstApproval.AmountPaise {
		t.Fatalf("expected balanced journal for %d paise, got dr=%d cr=%d", firstApproval.AmountPaise, drSum, crSum)
	}

	// Duplicate approval attempt must be rejected.
	if err := svc.DecideApproval(ctx, pid, ownerID, firstApproval.ID, true, "duplicate"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on duplicate approval, got %v", err)
	}

	// Post-approval audit trail must retain original source_budget_id and source_ref metadata.
	decided, err := mem.GetApproval(ctx, firstApproval.ID)
	if err != nil {
		t.Fatalf("GetApproval after DecideApproval: %v", err)
	}
	if !strings.Contains(decided.Note, "source_budget_id=") || !strings.Contains(decided.Note, "source_ref=recurring:budget:") || !strings.Contains(decided.Note, "approved fixed recurring expense") {
		t.Fatalf("expected post-approval Note to retain source metadata and decision note, got %q", decided.Note)
	}

	// Manager below threshold with RequireApproval=true must stay pending_approval with 0 journal lines.
	mgrID := uuid.New()
	mgrExp, mgrAppr, err := svc.CreateExpense(ctx, CreateExpenseInput{
		PropertyID:      pid,
		ActorID:         mgrID,
		ActorRole:       string(domain.RoleManager),
		CategoryCode:    "internet",
		AmountPaise:     10_000, // well below default manager threshold
		IsRecurring:     true,
		RequireApproval: true,
		ApprovalNote:    "source_budget_id=test period=2026-09",
		IdempotencyKey:  "mgr-require-approval-1",
		OccurredAt:      asOf,
	})
	if err != nil {
		t.Fatalf("CreateExpense(manager, RequireApproval=true): %v", err)
	}
	if mgrExp.Status != domain.ExpensePendingApproval {
		t.Fatalf("expected manager RequireApproval expense to stay pending_approval, got %s", mgrExp.Status)
	}
	if mgrAppr == nil {
		t.Fatalf("expected non-nil ApprovalRequest for manager RequireApproval expense")
	}
	jMgr, err := mem.ListJournal(ctx, pid, time.Time{}, time.Time{}, "")
	if err != nil {
		t.Fatalf("list journal after manager RequireApproval: %v", err)
	}
	if len(jMgr) != 2 {
		t.Fatalf("expected no new journal lines for manager RequireApproval expense (still 2), got %d", len(jMgr))
	}
}
