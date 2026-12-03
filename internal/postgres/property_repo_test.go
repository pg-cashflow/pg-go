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

type nonTxDBTX struct {
	execCalled  bool
	queryCalled bool
}

func (n *nonTxDBTX) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	n.execCalled = true
	return pgconn.CommandTag{}, nil
}

func (n *nonTxDBTX) Query(context.Context, string, ...any) (pgx.Rows, error) {
	n.queryCalled = true
	return nil, nil
}

func (n *nonTxDBTX) QueryRow(context.Context, string, ...any) pgx.Row {
	n.queryCalled = true
	return nil
}

func TestCreateWithOwner_FailsClosedWithoutPoolOrTx(t *testing.T) {
	db := &nonTxDBTX{}
	repo := NewPropertyRepo(db)
	prop := &domain.Property{Name: "Test PG"}
	err := repo.CreateWithOwner(context.Background(), prop, uuid.New())
	if err == nil {
		t.Fatal("expected error when CreateWithOwner is called without a pool or transaction")
	}
	if !strings.Contains(err.Error(), "transactional pool or tx required") {
		t.Fatalf("unexpected error: %v", err)
	}
	if db.execCalled || db.queryCalled {
		t.Fatal("expected CreateWithOwner to fail closed before executing SQL")
	}
}
