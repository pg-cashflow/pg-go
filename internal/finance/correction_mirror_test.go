package finance

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestCorrectionReversal_MatrixMatchesOriginal(t *testing.T) {
	matchedBys := []struct {
		by   domain.MatchedBy
		acct string
	}{
		{by: domain.MatchedByCash, acct: domain.AcctCash},
		{by: domain.MatchedByManual, acct: domain.AcctBank},
		{by: domain.MatchedByCashfree, acct: domain.AcctGatewayClearing},
	}
	kinds := []struct {
		kind domain.DueKind
		acct string
	}{
		{kind: domain.DueKindRent, acct: domain.AcctRentRevenue},
		{kind: domain.DueKindDeposit, acct: domain.AcctDepositLiability},
		{kind: domain.DueKindElectricity, acct: domain.AcctUtilityRecoveryRevenue},
	}

	now := time.Now().UTC()
	for _, mb := range matchedBys {
		for _, k := range kinds {
			name := string(mb.by) + "_" + string(k.kind)
			t.Run(name, func(t *testing.T) {
				store := NewMemoryStore()
				svc := NewService(store, nil)
				propID := uuid.New()
				payID := uuid.New()
				corrID := uuid.New()
				amt := int64(75000)

				p := &domain.Payment{
					ID:        payID,
					MatchedBy: mb.by,
					Amount:    amt,
					MatchedAt: now,
				}
				allocs := []PaymentAllocationItem{{DueKind: k.kind, AmountPaise: amt}}

				if err := svc.MirrorPaymentAllocations(context.Background(), propID, p, allocs, 0); err != nil {
					t.Fatalf("MirrorPaymentAllocations failed: %v", err)
				}
				if err := svc.MirrorPaymentCorrectionDetailed(context.Background(), propID, corrID, payID, amt, mb.by, allocs, false, now); err != nil {
					t.Fatalf("MirrorPaymentCorrectionDetailed failed: %v", err)
				}

				lines, err := store.ListJournal(context.Background(), propID, time.Time{}, time.Time{}, "")
				if err != nil {
					t.Fatalf("ListJournal failed: %v", err)
				}
				net := make(map[string]int64)
				for _, l := range lines {
					net[l.AccountCode] += l.DebitPaise - l.CreditPaise
				}
				if net[mb.acct] != 0 {
					t.Errorf("expected asset/clearing account %s to net to 0, got %d", mb.acct, net[mb.acct])
				}
				if net[k.acct] != 0 {
					t.Errorf("expected revenue/liability account %s to net to 0, got %d", k.acct, net[k.acct])
				}
			})
		}
	}
}

func TestCorrectionReversal_LegacyPayloadFallback(t *testing.T) {
	store := NewMemoryStore()
	svc := NewService(store, nil)
	propID := uuid.New()
	payID := uuid.New()
	corrID := uuid.New()
	now := time.Now().UTC()

	if err := svc.MirrorPaymentCorrection(context.Background(), propID, corrID, payID, 50000, now); err != nil {
		t.Fatalf("legacy MirrorPaymentCorrection failed: %v", err)
	}
	lines, err := store.ListJournal(context.Background(), propID, time.Time{}, time.Time{}, "")
	if err != nil {
		t.Fatalf("ListJournal failed: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 legacy reversal lines, got %d", len(lines))
	}
	var drRent, crCash int64
	for _, l := range lines {
		if l.AccountCode == domain.AcctRentRevenue {
			drRent += l.DebitPaise
		}
		if l.AccountCode == domain.AcctCash {
			crCash += l.CreditPaise
		}
	}
	if drRent != 50000 || crCash != 50000 {
		t.Fatalf("expected legacy Dr rent_revenue=50000 Cr cash=50000, got dr=%d cr=%d", drRent, crCash)
	}
}
