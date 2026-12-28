package payment

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestM4_GatewayPaymentDueID(t *testing.T) {
	d1, d2 := uuid.New(), uuid.New()

	if got := gatewayPaymentDueID([]domain.PaymentIntentDue{{DueID: d1, AmountPaise: 1000}}); got != d1 {
		t.Fatalf("single-due: got %s, want %s", got, d1)
	}
	if got := gatewayPaymentDueID([]domain.PaymentIntentDue{
		{DueID: d1, AmountPaise: 1000},
		{DueID: d2, AmountPaise: 2000},
	}); got != uuid.Nil {
		t.Fatalf("multi-due: got %s, want uuid.Nil", got)
	}
	if got := gatewayPaymentDueID(nil); got != uuid.Nil {
		t.Fatalf("empty snapshot: got %s, want uuid.Nil", got)
	}
}

func TestM4_ComputeDueAllocationPaise(t *testing.T) {
	cases := []struct {
		name      string
		due       *domain.Due
		remaining int64
		want      int64
	}{
		{"nil due skipped", nil, 500000, 0},
		{"closed paid due skipped", &domain.Due{Status: domain.DueStatusPaid, Amount: 0}, 500000, 0},
		{"zero-amount pending due skipped", &domain.Due{Status: domain.DueStatusPending, Amount: 0}, 500000, 0},
		{"partially paid due with zero remaining skipped", &domain.Due{Status: domain.DueStatusPartial, Amount: 0}, 500000, 0},
		{"negative due amount skipped", &domain.Due{Status: domain.DueStatusPending, Amount: -100}, 500000, 0},
		{"zero remaining skipped", &domain.Due{Status: domain.DueStatusPending, Amount: 500000}, 0, 0},
		{"pending due capped by remaining", &domain.Due{Status: domain.DueStatusPending, Amount: 600000}, 400000, 400000},
		{"partial due exact remaining", &domain.Due{Status: domain.DueStatusPartial, Amount: 300000}, 500000, 300000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := computeDueAllocationPaise(tc.due, tc.remaining); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestM4_BuildSettledPaymentMirrorPayload(t *testing.T) {
	propID := uuid.New()
	payID := uuid.New()
	now := time.Now().UTC()

	t.Run("all dues skipped -> entire payment unapplied, no duplicate due0 allocation", func(t *testing.T) {
		mp, err := buildSettledPaymentMirrorPayload(propID, payID, 500000, domain.MatchedByCashfree, now, domain.DueKindRent, nil, 500000)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(mp.Allocations) != 0 {
			t.Fatalf("expected 0 allocations when entire payment is unapplied, got %+v", mp.Allocations)
		}
		if mp.UnappliedPaise != 500000 || mp.AmountPaise != 500000 {
			t.Fatalf("unexpected mirror payload: %+v", mp)
		}
	})

	t.Run("mixed allocation and unapplied enforces exact conservation", func(t *testing.T) {
		mp, err := buildSettledPaymentMirrorPayload(propID, payID, 1500000, domain.MatchedByCashfree, now, domain.DueKindRent,
			[]domain.PaymentAllocationItemPayload{{AmountPaise: 500000, DueKind: string(domain.DueKindDeposit)}},
			1000000,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(mp.Allocations) != 1 || mp.Allocations[0].AmountPaise != 500000 || mp.UnappliedPaise != 1000000 {
			t.Fatalf("unexpected mirror payload: %+v", mp)
		}
	})

	t.Run("rejects unbalanced conservation mismatch", func(t *testing.T) {
		if _, err := buildSettledPaymentMirrorPayload(propID, payID, 1500000, domain.MatchedByCashfree, now, domain.DueKindRent,
			[]domain.PaymentAllocationItemPayload{{AmountPaise: 500000, DueKind: string(domain.DueKindRent)}},
			500000,
		); err == nil {
			t.Fatal("expected error for unbalanced mirror payload")
		}
	})

	t.Run("rejects zero/negative allocation item", func(t *testing.T) {
		if _, err := buildSettledPaymentMirrorPayload(propID, payID, 500000, domain.MatchedByCashfree, now, domain.DueKindRent,
			[]domain.PaymentAllocationItemPayload{{AmountPaise: 0, DueKind: string(domain.DueKindRent)}},
			500000,
		); err == nil {
			t.Fatal("expected error for zero allocation item")
		}
	})
}
