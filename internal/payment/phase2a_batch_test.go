package payment

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

func TestPhase2A_F_P2_22_PropertyScopeAmountAndUTRValidation(t *testing.T) {
	ctx := context.Background()
	propA := uuid.New()
	propB := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	depID := uuid.New()
	recID := uuid.New()

	dues := &p1cDueRepo{dues: map[uuid.UUID]*domain.Due{
		dueID: {
			ID:             dueID,
			PropertyID:     propA,
			TenantID:       tenantID,
			Kind:           domain.DueKindRent,
			Status:         domain.DueStatusPending,
			OriginalAmount: 10_000,
			Amount:         10_000,
			DueCode:        "RENT1234",
		},
		depID: {
			ID:             depID,
			PropertyID:     propA,
			TenantID:       tenantID,
			Kind:           domain.DueKindDeposit,
			Status:         domain.DueStatusPaid,
			OriginalAmount: 50_000,
			Amount:         0,
		},
	}}
	tenants := &p1cTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tenantID: {ID: tenantID, PropertyID: propA},
	}}
	pays := &allocAwareMemPaymentRepo{byID: map[uuid.UUID]*domain.Payment{}}
	svc := NewService(dues, pays, tenants, nil, &p1cPub{})

	// 1. MatchPayment rejects nil PropertyID, non-positive amount, and invalid UTR.
	if _, err := svc.MatchPayment(ctx, uuid.Nil, "UTR1234567890", 10_000, time.Now(), "PG-RENT1234"); !errors.Is(err, ErrPropertyMismatch) {
		t.Fatalf("MatchPayment(nil propertyID): want ErrPropertyMismatch, got %v", err)
	}
	if _, err := svc.MatchPayment(ctx, propA, "UTR1234567890", 0, time.Now(), "PG-RENT1234"); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("MatchPayment(amount=0): want ErrInvalidAmount, got %v", err)
	}
	if _, err := svc.MatchPayment(ctx, propA, "!!!", 10_000, time.Now(), "PG-RENT1234"); err == nil {
		t.Fatalf("MatchPayment(invalid UTR): expected error, got nil")
	}

	// 2. GatewaySettle rejects non-positive amount.
	if _, err := svc.GatewaySettle(ctx, dueID, 0, "UTR1234567890"); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("GatewaySettle(amount=0): want ErrInvalidAmount, got %v", err)
	}

	// 3. ManualMatch fails closed on missing or mismatched PropertyID and invalid UTR.
	if _, err := svc.ManualMatch(ctx, dueID, 5_000, "UTR1234567890", recID); !errors.Is(err, ErrPropertyMismatch) {
		t.Fatalf("ManualMatch(missing scope): want ErrPropertyMismatch, got %v", err)
	}
	if _, err := svc.ManualMatch(requestscope.WithPropertyID(ctx, propB), dueID, 5_000, "UTR1234567890", recID); !errors.Is(err, ErrPropertyMismatch) {
		t.Fatalf("ManualMatch(cross-property): want ErrPropertyMismatch, got %v", err)
	}
	if _, err := svc.ManualMatch(requestscope.WithPropertyID(ctx, propA), dueID, 5_000, "!!!", recID); err == nil {
		t.Fatalf("ManualMatch(invalid UTR): expected error, got nil")
	}

	// 4. MarkCashPaid fails closed on missing/mismatched PropertyID and non-positive amount.
	if _, err := svc.MarkCashPaid(ctx, dueID, 10_000, recID, "cash"); !errors.Is(err, ErrPropertyMismatch) {
		t.Fatalf("MarkCashPaid(missing scope): want ErrPropertyMismatch, got %v", err)
	}
	if _, err := svc.MarkCashPaid(requestscope.WithPropertyID(ctx, propB), dueID, 10_000, recID, "cash"); !errors.Is(err, ErrPropertyMismatch) {
		t.Fatalf("MarkCashPaid(cross-property): want ErrPropertyMismatch, got %v", err)
	}
	if _, err := svc.MarkCashPaid(requestscope.WithPropertyID(ctx, propA), dueID, 0, recID, "cash"); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("MarkCashPaid(amount=0): want ErrInvalidAmount, got %v", err)
	}

	// 5. SettleDeposit fails closed on missing or mismatched PropertyID.
	if err := svc.SettleDeposit(ctx, tenantID, 25_000, "move-out"); !errors.Is(err, ErrPropertyMismatch) {
		t.Fatalf("SettleDeposit(missing scope): want ErrPropertyMismatch, got %v", err)
	}
	if err := svc.SettleDeposit(requestscope.WithPropertyID(ctx, propB), tenantID, 25_000, "move-out"); !errors.Is(err, ErrPropertyMismatch) {
		t.Fatalf("SettleDeposit(cross-property): want ErrPropertyMismatch, got %v", err)
	}

	// 6. Valid property-scoped MarkCashPaid and SettleDeposit succeed.
	if _, err := svc.MarkCashPaid(requestscope.WithPropertyID(ctx, propA), dueID, 10_000, recID, "cash"); err != nil {
		t.Fatalf("MarkCashPaid(valid scope): unexpected error: %v", err)
	}
	if err := svc.SettleDeposit(requestscope.WithPropertyID(ctx, propA), tenantID, 25_000, "move-out"); err != nil {
		t.Fatalf("SettleDeposit(valid scope): unexpected error: %v", err)
	}
}
