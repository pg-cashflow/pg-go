package finance

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type retryMockStore struct {
	orderIDs  []string
	attempts  map[string]int
	nextAt    map[string]time.Time
	errCodes  map[string]string
	recordErr error
	upsertErr error
	upserted  []*domain.GatewaySettlement
}

func newRetryMockStore(ids ...string) *retryMockStore {
	return &retryMockStore{
		orderIDs: ids,
		attempts: map[string]int{},
		nextAt:   map[string]time.Time{},
		errCodes: map[string]string{},
	}
}

func (s *retryMockStore) UpsertSettlement(_ context.Context, stlm *domain.GatewaySettlement) error {
	if s.upsertErr != nil {
		return s.upsertErr
	}
	s.upserted = append(s.upserted, stlm)
	return nil
}
func (s *retryMockStore) GetSettlement(_ context.Context, _ uuid.UUID) (*domain.GatewaySettlement, error) {
	return nil, nil
}
func (s *retryMockStore) GetSettlementByCFID(_ context.Context, _, _, _ string) (*domain.GatewaySettlement, error) {
	return nil, nil
}
func (s *retryMockStore) ListSettlements(_ context.Context, _ *uuid.UUID, _ domain.SettlementFilter) ([]*domain.GatewaySettlement, int, error) {
	return nil, 0, nil
}
func (s *retryMockStore) ResolveDiscrepancy(_ context.Context, _, _ uuid.UUID, _ string) error {
	return nil
}
func (s *retryMockStore) ListUnsettledPaidOrderIDs(_ context.Context, _ int) ([]string, error) {
	return s.orderIDs, nil
}
func (s *retryMockStore) RecordOrderSettlementAttempt(_ context.Context, orderID string, errCode string, manualReview bool) (int, error) {
	if s.recordErr != nil {
		return 0, s.recordErr
	}
	s.attempts[orderID]++
	if manualReview {
		s.nextAt[orderID] = time.Now().UTC().Add(3650 * 24 * time.Hour)
	} else {
		s.nextAt[orderID] = time.Now().UTC().Add(settlementRetryBackoff(s.attempts[orderID]))
	}
	s.errCodes[orderID] = errCode
	return s.attempts[orderID], nil
}

type retryMockFetcher struct {
	fn func(orderID string) ([]cashfree.OrderSettlementRecord, error)
}

func (f *retryMockFetcher) GetOrderSettlements(_ context.Context, orderID string) ([]cashfree.OrderSettlementRecord, error) {
	return f.fn(orderID)
}

// settlementRetryBackoff mirrors the authoritative SQL backoff schedule for mock unit tests.
func settlementRetryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 5 {
		shift = 5
	}
	base := 15 * time.Minute * time.Duration(1<<shift)
	if base > 480*time.Minute {
		base = 480 * time.Minute
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		jitterMax := base / 10
		if jitterMax > 0 {
			j := time.Duration(binary.LittleEndian.Uint64(buf[:]) % uint64(jitterMax))
			base += j
		}
	}
	return base
}

func TestSettlement01_RetryStateMachine(t *testing.T) {
	ctx := context.Background()

	t.Run("not found, transient error, and empty response schedule backoff", func(t *testing.T) {
		store := newRetryMockStore("ord_notfound", "ord_500", "ord_empty")
		r := NewSettlementReconciler(store, nil, nil, nil, nil)
		r.OrderFetcher = &retryMockFetcher{fn: func(orderID string) ([]cashfree.OrderSettlementRecord, error) {
			switch orderID {
			case "ord_notfound":
				return nil, cashfree.ErrSettlementNotFound
			case "ord_500":
				return nil, errors.New("http 503")
			default:
				return nil, nil
			}
		}}

		synced, err := r.SyncPendingOrderSettlements(ctx, domain.IngestionOrderFetch, 50)
		if err == nil {
			t.Fatal("expected transient provider error to be returned")
		}
		if synced != 0 {
			t.Fatalf("expected 0 synced, got %d", synced)
		}
		for id, wantCode := range map[string]string{
			"ord_notfound": "settlement_not_found",
			"ord_500":      "provider_fetch_error",
			"ord_empty":    "empty_settlement_response",
		} {
			if store.attempts[id] != 1 {
				t.Fatalf("%s: expected attempts=1, got %d", id, store.attempts[id])
			}
			if store.errCodes[id] != wantCode {
				t.Fatalf("%s: expected errCode=%s, got %s", id, wantCode, store.errCodes[id])
			}
			if !store.nextAt[id].After(time.Now().UTC().Add(10 * time.Minute)) {
				t.Fatalf("%s: expected nextAt >= 10m in future, got %v", id, store.nextAt[id])
			}
		}
	})

	t.Run("permanent discrepancy routes to manual review hold", func(t *testing.T) {
		store := newRetryMockStore("ord_bad_math")
		r := NewSettlementReconciler(store, nil, nil, nil, nil)
		r.OrderFetcher = &retryMockFetcher{fn: func(orderID string) ([]cashfree.OrderSettlementRecord, error) {
			return []cashfree.OrderSettlementRecord{{
				CFSettlementID:   "stlm_bad",
				OrderID:          orderID,
				GrossAmountPaise: 100000,
				NetAmountPaise:   90000, // arithmetic imbalance
			}}, nil
		}}

		synced, err := r.SyncPendingOrderSettlements(ctx, domain.IngestionOrderFetch, 50)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if synced != 0 {
			t.Fatalf("expected 0 synced for discrepancy, got %d", synced)
		}
		if store.errCodes["ord_bad_math"] != "discrepancy_manual_review" {
			t.Fatalf("expected discrepancy_manual_review, got %s", store.errCodes["ord_bad_math"])
		}
	})

	t.Run("record attempt DB error remains observable", func(t *testing.T) {
		store := newRetryMockStore("ord_notfound")
		store.recordErr = errors.New("db write failed")
		r := NewSettlementReconciler(store, nil, nil, nil, nil)
		r.OrderFetcher = &retryMockFetcher{fn: func(_ string) ([]cashfree.OrderSettlementRecord, error) {
			return nil, cashfree.ErrSettlementNotFound
		}}
		if _, err := r.SyncPendingOrderSettlements(ctx, domain.IngestionOrderFetch, 50); err == nil {
			t.Fatal("expected RecordOrderSettlementAttempt error to be surfaced")
		}
	})

	t.Run("UpsertSettlement error on discrepancy is not swallowed", func(t *testing.T) {
		store := newRetryMockStore("ord_bad_math")
		store.upsertErr = errors.New("upsert failed")
		r := NewSettlementReconciler(store, nil, nil, nil, nil)
		r.OrderFetcher = &retryMockFetcher{fn: func(orderID string) ([]cashfree.OrderSettlementRecord, error) {
			return []cashfree.OrderSettlementRecord{{
				CFSettlementID:   "stlm_bad",
				OrderID:          orderID,
				GrossAmountPaise: 100000,
				NetAmountPaise:   90000,
			}}, nil
		}}
		if _, err := r.SyncPendingOrderSettlements(ctx, domain.IngestionOrderFetch, 50); err == nil {
			t.Fatal("expected UpsertSettlement error to be propagated")
		}
		if store.errCodes["ord_bad_math"] != "reconciliation_db_error" {
			t.Fatalf("expected reconciliation_db_error, got %s", store.errCodes["ord_bad_math"])
		}
	})

	t.Run("exponential backoff schedule and jitter bounds", func(t *testing.T) {
		expectedBase := map[int]time.Duration{
			1: 15 * time.Minute,
			2: 30 * time.Minute,
			3: 60 * time.Minute,
			4: 120 * time.Minute,
			5: 240 * time.Minute,
			6: 480 * time.Minute,
			7: 480 * time.Minute,
		}
		for attempt, base := range expectedBase {
			maxDelay := base + base/10
			for iter := 0; iter < 10; iter++ {
				got := settlementRetryBackoff(attempt)
				if got < base || got > maxDelay {
					t.Fatalf("attempt %d: delay %v outside [%v, %v]", attempt, got, base, maxDelay)
				}
			}
		}
	})
}
