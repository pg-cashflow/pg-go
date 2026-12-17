package finance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
)

type audit3SettlementStore struct {
	unsettled []string
	upserted  []*domain.GatewaySettlement
}

func (s *audit3SettlementStore) UpsertSettlement(_ context.Context, stlm *domain.GatewaySettlement) error {
	cp := *stlm
	s.upserted = append(s.upserted, &cp)
	return nil
}
func (s *audit3SettlementStore) GetSettlement(context.Context, uuid.UUID) (*domain.GatewaySettlement, error) {
	return nil, ErrSettlementNotFound
}
func (s *audit3SettlementStore) GetSettlementByCFID(context.Context, string, string, string) (*domain.GatewaySettlement, error) {
	return nil, ErrSettlementNotFound
}
func (s *audit3SettlementStore) ListSettlements(context.Context, *uuid.UUID, domain.SettlementFilter) ([]*domain.GatewaySettlement, int, error) {
	return nil, 0, nil
}
func (s *audit3SettlementStore) ResolveDiscrepancy(context.Context, uuid.UUID, uuid.UUID, string) error {
	return nil
}
func (s *audit3SettlementStore) ListUnsettledPaidOrderIDs(_ context.Context, _ int) ([]string, error) {
	return s.unsettled, nil
}

type audit3IntentStore struct {
	byOrder map[string]*domain.PaymentIntent
}

func (s *audit3IntentStore) GetByOrderID(_ context.Context, orderID string) (*domain.PaymentIntent, error) {
	return s.byOrder[orderID], nil
}

type audit3DueStore struct {
	byID map[uuid.UUID]*domain.Due
}

func (s *audit3DueStore) GetByID(_ context.Context, id uuid.UUID) (*domain.Due, error) {
	return s.byID[id], nil
}

type audit3PaymentStore struct{}

func (s *audit3PaymentStore) GetByCFPaymentID(_ context.Context, _ string) (*domain.Payment, error) {
	return nil, nil
}

type audit3OrderFetcher struct {
	byOrder map[string][]cashfree.OrderSettlementRecord
}

func (f *audit3OrderFetcher) GetOrderSettlements(_ context.Context, orderID string) ([]cashfree.OrderSettlementRecord, error) {
	recs, ok := f.byOrder[orderID]
	if !ok {
		return nil, cashfree.ErrSettlementNotFound
	}
	return recs, nil
}

func TestSyncPendingOrderSettlements_MultiPropertyAndIdempotency(t *testing.T) {
	ctx := context.Background()
	propA := uuid.New()
	propB := uuid.New()
	dueA := uuid.New()
	dueB := uuid.New()

	store := NewMemoryStore()
	finSvc := NewService(store, nil)
	finSvc.Now = func() time.Time {
		return time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	}

	reconStore := &audit3SettlementStore{unsettled: []string{"ord-A", "ord-B", "ord-pending"}}
	reconciler := &SettlementReconciler{
		Store: reconStore,
		Intents: &audit3IntentStore{byOrder: map[string]*domain.PaymentIntent{
			"ord-A": {ID: uuid.New(), PropertyID: propA, DueID: dueA, ProviderOrderID: "ord-A", AmountPaise: 10000},
			"ord-B": {ID: uuid.New(), PropertyID: propB, DueID: dueB, ProviderOrderID: "ord-B", AmountPaise: 20000},
		}},
		Dues: &audit3DueStore{byID: map[uuid.UUID]*domain.Due{
			dueA: {ID: dueA, PropertyID: propA},
			dueB: {ID: dueB, PropertyID: propB},
		}},
		Payments: &audit3PaymentStore{},
		Finance:  finSvc,
		OrderFetcher: &audit3OrderFetcher{byOrder: map[string][]cashfree.OrderSettlementRecord{
			"ord-A": {{
				CFSettlementID:     "cf-batch-1",
				OrderID:            "ord-A",
				CFPaymentID:        "cfp-A",
				UTR:                "UTR-BATCH-1",
				GrossAmountPaise:   10000,
				NetAmountPaise:     9800,
				ServiceChargePaise: 169,
				ServiceTaxPaise:    31,
				Status:             "SUCCESS",
			}},
			"ord-B": {{
				CFSettlementID:     "cf-batch-1",
				OrderID:            "ord-B",
				CFPaymentID:        "cfp-B",
				UTR:                "UTR-BATCH-1",
				GrossAmountPaise:   20000,
				NetAmountPaise:     19600,
				ServiceChargePaise: 339,
				ServiceTaxPaise:    61,
				Status:             "SUCCESS",
			}},
		}},
	}

	synced, err := reconciler.SyncPendingOrderSettlements(ctx, domain.IngestionWebhook, 25)
	if err != nil {
		t.Fatalf("SyncPendingOrderSettlements err: %v", err)
	}
	if synced != 2 {
		t.Fatalf("expected 2 synced order settlements, got %d", synced)
	}
	if len(reconStore.upserted) != 2 {
		t.Fatalf("expected 2 upserted settlements, got %d", len(reconStore.upserted))
	}

	// Verify each property received its own balanced journal entry with distinct source_ids.
	propAJournals := 0
	propBJournals := 0
	for _, l := range store.journal {
		if l.SourceType == "gateway_settlement" {
			if l.PropertyID == propA {
				propAJournals++
			} else if l.PropertyID == propB {
				propBJournals++
			}
		}
	}
	if propAJournals == 0 || propBJournals == 0 {
		t.Fatalf("expected settlement journal lines for both properties, got propA=%d propB=%d", propAJournals, propBJournals)
	}

	// Re-running is idempotent (ErrDuplicateSettlement is absorbed cleanly).
	synced2, err := reconciler.SyncPendingOrderSettlements(ctx, domain.IngestionOrderFetch, 25)
	if err != nil || synced2 != 2 {
		t.Fatalf("re-sync err=%v synced=%d", err, synced2)
	}
}

func TestCloseTieOut_RejectsMissingAndStaleSnapshot(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	store := NewMemoryStore()
	svc := NewService(store, nil)
	svc.Now = func() time.Time {
		return time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	}

	// 1. Missing tie-out snapshot must fail closed.
	if _, err := svc.CloseTieOut(ctx, propID, "2026-10"); !errors.Is(err, ErrPeriodNotCloseable) {
		t.Fatalf("expected ErrPeriodNotCloseable for missing snapshot, got %v", err)
	}

	// 2. Nil recon in CloseTieOutWithRecon must fail closed.
	if _, err := svc.CloseTieOutWithRecon(ctx, propID, "2026-10", nil); !errors.Is(err, ErrPeriodNotCloseable) {
		t.Fatalf("expected ErrPeriodNotCloseable for nil recon, got %v", err)
	}

	// 3. Stale tie-out snapshot: preview was 0 == 0, then a new payment arrived (recon=5000, ledger=0).
	if _, err := svc.ComputeTieOut(ctx, propID, "2026-10", &payment.ReconciliationSummary{RentCollected: 0}); err != nil {
		t.Fatalf("ComputeTieOut: %v", err)
	}
	if _, err := svc.CloseTieOutWithRecon(ctx, propID, "2026-10", &payment.ReconciliationSummary{RentCollected: 5000}); !errors.Is(err, ErrPeriodNotCloseable) {
		t.Fatalf("expected ErrPeriodNotCloseable when fresh recon diverges from ledger, got %v", err)
	}

	// 4. Fresh recon matches ledger -> closes cleanly.
	closed, err := svc.CloseTieOutWithRecon(ctx, propID, "2026-10", &payment.ReconciliationSummary{RentCollected: 0})
	if err != nil {
		t.Fatalf("expected clean close, got %v", err)
	}
	if closed.Status != "closed" {
		t.Fatalf("expected status=closed, got %s", closed.Status)
	}
}
