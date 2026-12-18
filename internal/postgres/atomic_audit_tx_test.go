package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type atomicTestRow struct {
	scanFn func(dest ...any) error
}

func (r atomicTestRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

type atomicTestTx struct {
	pgx.Tx
	committed  bool
	rolledBack bool
	commitErr  error
	execCalls  []string
	queryRowFn func(sql string, args ...any) pgx.Row
	execFn     func(sql string, args ...any) (pgconn.CommandTag, error)
}

func (t *atomicTestTx) Commit(context.Context) error {
	if t.commitErr != nil {
		return t.commitErr
	}
	t.committed = true
	return nil
}

func (t *atomicTestTx) Rollback(context.Context) error {
	if !t.committed {
		t.rolledBack = true
	}
	return nil
}

func (t *atomicTestTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.execCalls = append(t.execCalls, sql)
	if t.execFn != nil {
		return t.execFn(sql, args...)
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (t *atomicTestTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if t.queryRowFn != nil {
		return t.queryRowFn(sql, args...)
	}
	return atomicTestRow{scanFn: func(...any) error { return pgx.ErrNoRows }}
}

func TestAtomicAuditRepoHooks_And_MergeOwnership(t *testing.T) {
	ctx := context.Background()
	userA := uuid.New()
	userB := uuid.New()
	unrelatedUser := uuid.New()

	t.Run("InsertSpoolReceiptTx inserts into auth_audit_spool_receipts", func(t *testing.T) {
		tx := &atomicTestTx{}
		if err := InsertSpoolReceiptTx(ctx, tx, uuid.New(), "auth.login"); err != nil {
			t.Fatalf("InsertSpoolReceiptTx error: %v", err)
		}
		if len(tx.execCalls) != 1 || !strings.Contains(tx.execCalls[0], "auth_audit_spool_receipts") {
			t.Fatalf("expected insert into auth_audit_spool_receipts, got %v", tx.execCalls)
		}
	})

	t.Run("StoreRefreshTokenWithAuditHook invokes onCommit only on success", func(t *testing.T) {
		tx := &atomicTestTx{}
		repo := NewRefreshTokenRepo(tx)
		rt := &domain.RefreshToken{UserID: userA, FamilyID: uuid.New(), TokenHash: "h", ExpiresAt: time.Now().Add(time.Hour)}

		called := false
		err := repo.StoreRefreshTokenWithAuditHook(ctx, rt, AuthAuditEvent{EventType: "auth.login"}, func(context.Context, pgx.Tx, AuthAuditEvent) (func(), error) {
			return func() { called = true }, nil
		})
		if err != nil {
			t.Fatalf("StoreRefreshTokenWithAuditHook error: %v", err)
		}
		if !called {
			t.Fatal("expected onCommit to be called")
		}

		calledOnErr := false
		wantErr := errors.New("audit failed")
		err = repo.StoreRefreshTokenWithAuditHook(ctx, rt, AuthAuditEvent{EventType: "auth.login"}, func(context.Context, pgx.Tx, AuthAuditEvent) (func(), error) {
			return func() { calledOnErr = true }, wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("want %v, got %v", wantErr, err)
		}
		if calledOnErr {
			t.Fatal("onCommit must NOT be called on failure")
		}
	})

	t.Run("LinkUserIdentityAtomic and MergeUserIdentityAtomic reject nil auditTxFn", func(t *testing.T) {
		repo := NewUserRepo(&atomicTestTx{})
		if err := repo.LinkUserIdentityAtomic(ctx, userA, "proj", "uid", "firebase", "link", nil); err == nil {
			t.Fatal("expected error when LinkUserIdentityAtomic called with nil auditTxFn")
		}
		if err := repo.MergeUserIdentityAtomic(ctx, userA, userB, "proj", "uid", "firebase", nil); err == nil {
			t.Fatal("expected error when MergeUserIdentityAtomic called with nil auditTxFn")
		}
	})

	t.Run("F-08: MergeUserIdentityAtomic rejects identity owned by unrelated user", func(t *testing.T) {
		tx := &atomicTestTx{
			queryRowFn: func(sql string, _ ...any) pgx.Row {
				return atomicTestRow{scanFn: func(dest ...any) error {
					*(dest[0].(*uuid.UUID)) = unrelatedUser
					*(dest[1].(*string)) = "active"
					return nil
				}}
			},
		}
		repo := NewUserRepo(tx)
		err := repo.MergeUserIdentityAtomic(ctx, userA, userB, "proj", "uid", "firebase", func(context.Context, pgx.Tx) (func(), error) {
			return func() {}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "another account") {
			t.Fatalf("expected foreign-ownership rejection, got %v", err)
		}
	})

	t.Run("F-08: MergeUserIdentityAtomic rejects revoked identity", func(t *testing.T) {
		tx := &atomicTestTx{
			queryRowFn: func(sql string, _ ...any) pgx.Row {
				return atomicTestRow{scanFn: func(dest ...any) error {
					*(dest[0].(*uuid.UUID)) = userB
					*(dest[1].(*string)) = "revoked"
					return nil
				}}
			},
		}
		repo := NewUserRepo(tx)
		err := repo.MergeUserIdentityAtomic(ctx, userA, userB, "proj", "uid", "firebase", func(context.Context, pgx.Tx) (func(), error) {
			return func() {}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("expected revoked rejection, got %v", err)
		}
	})
}
