package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type nonTxDB struct{}

func (nonTxDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (nonTxDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }
func (nonTxDB) QueryRow(context.Context, string, ...any) pgx.Row        { return nil }

// DB-12: PaymentRepo.Create and ReconcileRefundTransition must never silently fall back
// to non-transactional execution and must recognize *ScopedDB via PoolFromDB.
func TestPaymentRepo_DB12_TransactionAbstraction(t *testing.T) {
	t.Run("PoolFromDB recognizes ScopedDB and returns nil for unsupported handle", func(t *testing.T) {
		scoped := NewScopedDB(nil)
		if PoolFromDB(scoped) != nil {
			t.Fatal("expected nil pool from ScopedDB(nil)")
		}
		if PoolFromDB(nonTxDB{}) != nil {
			t.Fatal("expected nil pool from nonTxDB")
		}
	})

	t.Run("Create fails closed on non-transaction-capable handle", func(t *testing.T) {
		repo := NewPaymentRepo(nonTxDB{})
		p := &domain.Payment{ID: uuid.New(), Amount: 1000}
		err := repo.Create(context.Background(), p)
		if err == nil || !strings.Contains(err.Error(), "does not support transactions") {
			t.Fatalf("expected fail-closed non-tx error, got: %v", err)
		}
	})

	t.Run("ReconcileRefundTransition fails closed on non-transaction-capable handle", func(t *testing.T) {
		repo := NewPaymentRepo(nonTxDB{})
		ref := &domain.GatewayRefund{ID: uuid.New(), PaymentID: uuid.New(), Status: domain.RefundStatusInitiated}
		err := repo.ReconcileRefundTransition(context.Background(), ref, domain.RefundStatusSucceeded)
		if err == nil || !strings.Contains(err.Error(), "does not support transactions") {
			t.Fatalf("expected fail-closed non-tx error, got: %v", err)
		}
	})
}
