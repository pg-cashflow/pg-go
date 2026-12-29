package finance

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

func TestPhase1C_F_P1_05_ClearingDriftFIFOAndRefunds(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC) // Thursday
	svc.Now = func() time.Time { return now }
	pid := uuid.New()

	// Payment collected 5 business days ago (before T-3 cutoff), settled 1 day ago (after T-3 cutoff).
	collectedAt := now.AddDate(0, 0, -7)
	settledAt := now.AddDate(0, 0, -1)
	colLines, _ := MakeLines(pid, uuid.New(), "payment", collectedAt, []LineSpec{
		{Account: domain.AcctGatewayClearing, Debit: 500_000, LineKind: "clearing_dr"},
		{Account: domain.AcctRentRevenue, Credit: 500_000, LineKind: "rent_cr"},
	})
	_ = mem.InsertJournal(ctx, colLines)

	setLines, _ := MakeLines(pid, uuid.New(), "gateway_settlement", settledAt, []LineSpec{
		{Account: domain.AcctBank, Debit: 400_000, LineKind: "bank_dr"},
		{Account: domain.AcctGatewayClearing, Credit: 400_000, LineKind: "clearing_cr"},
	})
	_ = mem.InsertJournal(ctx, setLines)

	refLines, _ := MakeLines(pid, uuid.New(), "refund", settledAt, []LineSpec{
		{Account: domain.AcctRentRevenue, Debit: 100_000, LineKind: "rent_dr"},
		{Account: domain.AcctGatewayClearing, Credit: 100_000, LineKind: "clearing_cr"},
	})
	_ = mem.InsertJournal(ctx, refLines)

	// Future-dated entry (+12h) must NOT be included.
	futLines, _ := MakeLines(pid, uuid.New(), "payment", now.Add(12*time.Hour), []LineSpec{
		{Account: domain.AcctGatewayClearing, Debit: 999_000, LineKind: "clearing_dr"},
		{Account: domain.AcctRentRevenue, Credit: 999_000, LineKind: "rent_cr"},
	})
	_ = mem.InsertJournal(ctx, futLines)

	rep, err := svc.GetClearingDriftReport(ctx, pid)
	if err != nil {
		t.Fatalf("GetClearingDriftReport: %v", err)
	}
	if rep.HasDriftBreach || rep.AgingPast3DaysPaise != 0 {
		t.Fatalf("already-settled T-5 payment must not trigger drift breach: aging=%d breach=%v", rep.AgingPast3DaysPaise, rep.HasDriftBreach)
	}
	if rep.TotalRefundedPaise != 100_000 {
		t.Fatalf("expected TotalRefundedPaise=100000, got %d", rep.TotalRefundedPaise)
	}
	if rep.TotalGrossSettledPaise != 400_000 {
		t.Fatalf("expected TotalGrossSettledPaise=400000 (excluding refunds), got %d", rep.TotalGrossSettledPaise)
	}
	if rep.TotalGrossCollectedPaise-rep.TotalGrossSettledPaise-rep.TotalRefundedPaise != rep.NetUnclearedPaise {
		t.Fatalf("clearing drift identity mismatch: collected(%d) - settled(%d) - refunded(%d) != net(%d)",
			rep.TotalGrossCollectedPaise, rep.TotalGrossSettledPaise, rep.TotalRefundedPaise, rep.NetUnclearedPaise)
	}
	if rep.TotalGrossCollectedPaise != 500_000 {
		t.Fatalf("future-dated entry must be excluded: expected collected=500000, got %d", rep.TotalGrossCollectedPaise)
	}
}

func TestPhase1C_F_P1_06_MirrorDepositSettlementAccountsAndRefundMode(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	pid := uuid.New()

	// Invalid/empty refund mode must fail closed when refundedPaise > 0.
	if err := svc.MirrorDepositSettlement(ctx, pid, uuid.New(), uuid.New(), uuid.New(), 200_000, 150_000, 50_000, "", now); err == nil {
		t.Fatalf("expected error on empty refundMode when refundedPaise > 0")
	}
	if err := svc.MirrorDepositSettlement(ctx, pid, uuid.New(), uuid.New(), uuid.New(), 200_000, 150_000, 50_000, "crypto", now); err == nil {
		t.Fatalf("expected error on unsupported refundMode")
	}

	// Bank/UPI refund mode credits AcctBank and deductions credit AcctDamagesIncome (never AcctRentRevenue).
	sidBank := uuid.New()
	if err := svc.MirrorDepositSettlement(ctx, pid, sidBank, uuid.New(), uuid.New(), 200_000, 150_000, 50_000, "upi", now); err != nil {
		t.Fatalf("MirrorDepositSettlement(upi): %v", err)
	}
	lines, _ := mem.ListJournal(ctx, pid, time.Time{}, time.Time{}, "")
	var bankCr, damagesCr, rentCr int64
	for _, l := range lines {
		if l.SourceID != sidBank {
			continue
		}
		switch l.AccountCode {
		case domain.AcctBank:
			bankCr += l.CreditPaise
		case domain.AcctDamagesIncome:
			damagesCr += l.CreditPaise
		case domain.AcctRentRevenue:
			rentCr += l.CreditPaise
		}
	}
	if bankCr != 150_000 || damagesCr != 50_000 || rentCr != 0 {
		t.Fatalf("expected bankCr=150000 damagesCr=50000 rentCr=0, got bank=%d damages=%d rent=%d", bankCr, damagesCr, rentCr)
	}

	// Cash refund mode credits AcctCash.
	sidCash := uuid.New()
	if err := svc.MirrorDepositSettlement(ctx, pid, sidCash, uuid.New(), uuid.New(), 100_000, 100_000, 0, "cash", now); err != nil {
		t.Fatalf("MirrorDepositSettlement(cash): %v", err)
	}
	_, cashCrTotal, _ := mem.SumAccount(ctx, pid, domain.AcctCash, time.Time{}, now.Add(time.Hour))
	if cashCrTotal != 100_000 {
		t.Fatalf("expected AcctCash credit=100000 for cash refund mode, got %d", cashCrTotal)
	}
}

func TestPhase1C_F_P1_07_MirrorProrationPartialDueAndKind(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	pid := uuid.New()

	// Partial due: original 10,000, paid 4,000 (remaining due.Amount=6,000), prorated to 6,000 -> paid <= prorated -> 0 reversal!
	dueNoOverpay := &domain.Due{
		ID: uuid.New(), PropertyID: pid, Kind: domain.DueKindRent, Status: domain.DueStatusPartial,
		OriginalAmount: 10_000, Amount: 6_000,
	}
	if err := svc.MirrorProration(ctx, dueNoOverpay, 10_000, 6_000); err != nil {
		t.Fatalf("MirrorProration no-overpay: %v", err)
	}
	if lines, _ := mem.ListJournal(ctx, pid, time.Time{}, time.Time{}, ""); len(lines) != 0 {
		t.Fatalf("expected 0 reversal lines when paid (4000) <= prorated (6000), got %d", len(lines))
	}

	// Partial electricity due: original 10,000, paid 8,000 (remaining due.Amount=2,000), prorated to 6,000 -> reverse only 2,000 on AcctUtilityRecoveryRevenue!
	dueOverpay := &domain.Due{
		ID: uuid.New(), PropertyID: pid, Kind: domain.DueKindElectricity, Status: domain.DueStatusPartial,
		OriginalAmount: 10_000, Amount: 2_000,
	}
	if err := svc.MirrorProration(ctx, dueOverpay, 10_000, 6_000); err != nil {
		t.Fatalf("MirrorProration overpay: %v", err)
	}
	utilDr, _, _ := mem.SumAccount(ctx, pid, domain.AcctUtilityRecoveryRevenue, time.Time{}, now.Add(time.Hour))
	if utilDr != 2_000 {
		t.Fatalf("expected AcctUtilityRecoveryRevenue debit=2000 (paid 8000 - prorated 6000), got %d", utilDr)
	}
}

type errStore struct {
	*MemoryStore
	settingsErr error
	budgetErr   error
	rewardErr   error
}

func (e *errStore) GetSettings(ctx context.Context, pid uuid.UUID) (domain.PropertyFinanceSettings, error) {
	if e.settingsErr != nil {
		return domain.PropertyFinanceSettings{}, e.settingsErr
	}
	return e.MemoryStore.GetSettings(ctx, pid)
}

func (e *errStore) ListBudgets(ctx context.Context, pid uuid.UUID, period string) ([]domain.Budget, error) {
	if e.budgetErr != nil {
		return nil, e.budgetErr
	}
	return e.MemoryStore.ListBudgets(ctx, pid, period)
}

func (e *errStore) SumRewardLiability(ctx context.Context, pid uuid.UUID, kind string, from, to time.Time) (int64, error) {
	if e.rewardErr != nil {
		return 0, e.rewardErr
	}
	return e.MemoryStore.SumRewardLiability(ctx, pid, kind, from, to)
}

func TestPhase1C_F_P1_08_VarianceBridgeBudgetRateAndErrorPropagation(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)
	pid := uuid.New()
	period := "2026-09"
	_ = mem.UpsertBudget(ctx, &domain.Budget{PropertyID: pid, CategoryCode: "ocf", PeriodMonth: period, AmountPaise: 500_000})
	_ = mem.UpsertBudget(ctx, &domain.Budget{PropertyID: pid, CategoryCode: "rent_per_bed", PeriodMonth: period, AmountPaise: 100_000})
	_ = mem.UpsertBudget(ctx, &domain.Budget{PropertyID: pid, CategoryCode: "occupancy_bps", PeriodMonth: period, AmountPaise: 9000}) // 90%

	// Actual billed rent is 120,000/bed across 5 occupied beds (600,000 billed) vs budget 100,000/bed -> rate variance = +100,000.
	// Occupancy: 50% actual vs 90% budget across 10 beds -> -4 beds * 100,000 = -400,000.
	br, err := svc.VarianceBridge(ctx, pid, period, &payment.ReconciliationSummary{RentCollected: 600_000}, Occupancy{CapacityBeds: 10, OccupiedBeds: 5}, 600_000)
	if err != nil {
		t.Fatalf("VarianceBridge: %v", err)
	}
	var foundRate, foundOcc bool
	for _, l := range br.Lines {
		if l.Driver == "rate_rent_per_bed" && l.AmountPaise == 100_000 {
			foundRate = true
		}
		if l.Driver == "occupancy_volume" && l.AmountPaise == -400_000 {
			foundOcc = true
		}
	}
	if !foundRate || !foundOcc {
		t.Fatalf("expected rate=+100000 and occupancy=-400000 in VarianceBridge lines, got %+v", br.Lines)
	}

	// Store errors must propagate instead of being swallowed.
	emptyRecon := &payment.ReconciliationSummary{}
	if _, err := NewService(&errStore{MemoryStore: mem, budgetErr: errors.New("budget boom")}, nil).VarianceBridge(ctx, pid, period, emptyRecon, Occupancy{}, 0); err == nil || !strings.Contains(err.Error(), "budget boom") {
		t.Fatalf("expected ListBudgets error to propagate, got %v", err)
	}
	if _, err := NewService(&errStore{MemoryStore: mem, rewardErr: errors.New("reward boom")}, nil).VarianceBridge(ctx, pid, period, emptyRecon, Occupancy{}, 0); err == nil || !strings.Contains(err.Error(), "reward boom") {
		t.Fatalf("expected SumRewardLiability error to propagate, got %v", err)
	}
	if _, err := NewService(&errStore{MemoryStore: mem, settingsErr: errors.New("settings boom")}, nil).VarianceBridge(ctx, pid, period, emptyRecon, Occupancy{}, 0); err == nil || !strings.Contains(err.Error(), "settings boom") {
		t.Fatalf("expected GetSettings error to propagate, got %v", err)
	}
}

func TestPhase1C_F_P1_09_ReopenTieOutPersistsTrimmedReason(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)
	pid := uuid.New()
	now := time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }

	closedAt := now.Add(-time.Hour)
	_ = mem.SaveTieOut(ctx, &domain.PeriodTieOut{PropertyID: pid, PeriodMonth: "2026-09", Status: "closed", ClosedAt: &closedAt})

	// Whitespace-only reason must be rejected.
	if _, err := svc.ReopenTieOut(ctx, pid, "2026-09", "owner:1", "   "); err == nil {
		t.Fatalf("expected whitespace-only reopen reason to be rejected")
	}

	// Valid reopen must persist trimmed reason to Store.
	if _, err := svc.ReopenTieOut(ctx, pid, "2026-09", "owner:1", "  audit restatement  "); err != nil {
		t.Fatalf("ReopenTieOut: %v", err)
	}
	if len(mem.reopenAudits) != 1 || mem.reopenAudits[0].Reason != "audit restatement" || mem.reopenAudits[0].Actor != "owner:1" {
		t.Fatalf("expected durable reopen audit with trimmed reason and separate actor, got %+v", mem.reopenAudits)
	}
}

func TestPhase1C_F_P1_10_CreateExpenseDateValidationAndRoleAllowlist(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	svc := NewService(mem, nil)
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	pid := uuid.New()

	// Backdated > 90 days must fail via ValidateExpenseDate.
	_, _, err := svc.CreateExpense(ctx, CreateExpenseInput{
		PropertyID: pid, ActorID: uuid.New(), ActorRole: string(domain.RoleOwner),
		CategoryCode: "repairs", AmountPaise: 50_000, IdempotencyKey: "old-exp",
		OccurredAt: now.AddDate(0, 0, -120),
	})
	if err == nil {
		t.Fatalf("expected CreateExpense to reject >90 day backdated expense")
	}

	// Unrecognized role must fail closed (ErrForbidden), never auto-approve.
	_, _, err = svc.CreateExpense(ctx, CreateExpenseInput{
		PropertyID: pid, ActorID: uuid.New(), ActorRole: "untrusted_staff",
		CategoryCode: "repairs", AmountPaise: 50_000, IdempotencyKey: "bad-role-exp",
		OccurredAt: now,
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for unrecognized ActorRole, got %v", err)
	}
}

type failingMailer struct{ err error }

func (f failingMailer) Send(_ context.Context, _, _, _ string) error { return f.err }

type failingSMS struct{ err error }

func (f failingSMS) Send(_ context.Context, _, _ string) error { return f.err }

type testNoopSMS struct{ called bool }

func (s *testNoopSMS) Send(_ context.Context, _, _ string) error {
	s.called = true
	return nil
}

func TestPhase1C_F_P1_11_AlertersPropagateErrors(t *testing.T) {
	ctx := context.Background()
	mailErr := errors.New("smtp down")
	smsErr := errors.New("sms down")
	n := NewEmailDeadLetterNotifier(failingMailer{err: mailErr}, "ops@example.com").WithSMSBackstop(failingSMS{err: smsErr}, "+919999999999")

	if err := n.NotifyPaymentCommandDeadLetter(ctx, &domain.PaymentCommand{ID: 1, CommandType: "refund"}, "boom"); err == nil || !strings.Contains(err.Error(), "smtp down") || !strings.Contains(err.Error(), "sms down") {
		t.Fatalf("NotifyPaymentCommandDeadLetter must return joined mailer+sms errors, got %v", err)
	}
	if err := n.NotifyPayoutProtectAlert(ctx, uuid.New(), uuid.New(), 100_000, "cf_1"); err == nil || !strings.Contains(err.Error(), "smtp down") || !strings.Contains(err.Error(), "sms down") {
		t.Fatalf("NotifyPayoutProtectAlert must return joined mailer+sms errors, got %v", err)
	}
	if err := n.NotifyRefundStuck(ctx, "ref_1", "ord_1", 100_000, "stuck", time.Hour); err == nil || !strings.Contains(err.Error(), "smtp down") || !strings.Contains(err.Error(), "sms down") {
		t.Fatalf("NotifyRefundStuck must return joined mailer+sms errors, got %v", err)
	}

	// Noop SMS gateway must be skipped (not invoked).
	noop := &testNoopSMS{}
	nNoop := NewEmailDeadLetterNotifier(failingMailer{err: nil}, "ops@example.com").WithSMSBackstop(noop, "+919999999999")
	if err := nNoop.NotifyPaymentCommandDeadLetter(ctx, &domain.PaymentCommand{ID: 2, CommandType: "refund"}, "boom"); err != nil {
		t.Fatalf("NotifyPaymentCommandDeadLetter with healthy mailer + noop SMS: %v", err)
	}
	if noop.called {
		t.Fatalf("expected Noop SMS gateway to be skipped, not invoked")
	}

	// Unconfigured notifier must return error (fail closed, matching NotifyDeadLetter).
	var nilNotifier *EmailDeadLetterNotifier
	if err := nilNotifier.NotifyPaymentCommandDeadLetter(ctx, &domain.PaymentCommand{ID: 3}, "boom"); err == nil {
		t.Fatalf("expected error from nil notifier")
	}
}
