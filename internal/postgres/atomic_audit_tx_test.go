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

type atomicTestRows struct {
	idx   int
	rows  [][]any
	close bool
}

func (r *atomicTestRows) Close()                        { r.close = true }
func (r *atomicTestRows) Err() error                    { return nil }
func (r *atomicTestRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *atomicTestRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *atomicTestRows) Next() bool {
	if r.idx < len(r.rows) {
		r.idx++
		return true
	}
	return false
}
func (r *atomicTestRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = row[i].(uuid.UUID)
		case **uuid.UUID:
			if row[i] != nil {
				v := row[i].(uuid.UUID)
				*d = &v
			}
		}
	}
	return nil
}
func (r *atomicTestRows) Values() ([]any, error) { return nil, nil }
func (r *atomicTestRows) RawValues() [][]byte    { return nil }
func (r *atomicTestRows) Conn() *pgx.Conn        { return nil }

type atomicTestTx struct {
	pgx.Tx
	committed  bool
	rolledBack bool
	commitErr  error
	execCalls  []string
	queryFn    func(sql string, args ...any) (pgx.Rows, error)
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

func (t *atomicTestTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	if t.queryFn != nil {
		return t.queryFn(sql, args...)
	}
	return &atomicTestRows{}, nil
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

	t.Run("StoreRefreshTokenWithAuditHook returns pending onCommit on external tx without executing prematurely", func(t *testing.T) {
		tx := &atomicTestTx{}
		repo := NewRefreshTokenRepo(tx)
		rt := &domain.RefreshToken{UserID: userA, FamilyID: uuid.New(), TokenHash: "h", ExpiresAt: time.Now().Add(time.Hour)}

		called := false
		onCommit, err := repo.StoreRefreshTokenWithAuditHook(ctx, rt, AuthAuditEvent{EventType: "auth.login"}, func(context.Context, pgx.Tx, AuthAuditEvent) (func(), error) {
			return func() { called = true }, nil
		})
		if err != nil {
			t.Fatalf("StoreRefreshTokenWithAuditHook error: %v", err)
		}
		if called {
			t.Fatal("onCommit must NOT execute before external tx commits")
		}
		if onCommit == nil {
			t.Fatal("expected non-nil onCommit returned to external tx owner")
		}
		onCommit()
		if !called {
			t.Fatal("expected onCommit to run when invoked by external tx owner")
		}

		calledOnErr := false
		wantErr := errors.New("audit failed")
		onCommitErr, err := repo.StoreRefreshTokenWithAuditHook(ctx, rt, AuthAuditEvent{EventType: "auth.login"}, func(context.Context, pgx.Tx, AuthAuditEvent) (func(), error) {
			return func() { calledOnErr = true }, wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("want %v, got %v", wantErr, err)
		}
		if onCommitErr != nil || calledOnErr {
			t.Fatal("onCommit must be nil and NOT called on failure")
		}
	})

	t.Run("LinkUserIdentityAtomic, MergeUserIdentityAtomic, StoreRefreshTokenWithAuditHook, and RotateTokenWithAuditHookTx reject nil auditTxFn", func(t *testing.T) {
		repo := NewUserRepo(&atomicTestTx{})
		if _, err := repo.LinkUserIdentityAtomic(ctx, userA, "proj", "uid", "firebase", "link", nil); err == nil {
			t.Fatal("expected error when LinkUserIdentityAtomic called with nil auditTxFn")
		}
		if _, err := repo.MergeUserIdentityAtomic(ctx, userA, userB, "proj", "uid", "firebase", nil); err == nil {
			t.Fatal("expected error when MergeUserIdentityAtomic called with nil auditTxFn")
		}
		rtRepo := NewRefreshTokenRepo(&atomicTestTx{})
		rt := &domain.RefreshToken{UserID: userA, FamilyID: uuid.New(), TokenHash: "h", ExpiresAt: time.Now().Add(time.Hour)}
		if _, err := rtRepo.StoreRefreshTokenWithAuditHook(ctx, rt, AuthAuditEvent{EventType: "auth.login"}, nil); err == nil {
			t.Fatal("expected error when StoreRefreshTokenWithAuditHook called with nil auditTxFn")
		}
		if _, _, err := rtRepo.RotateTokenWithAuditHookTx(ctx, "old", rt, &AuthAuditEvent{EventType: "auth.refresh"}, nil, nil); err == nil {
			t.Fatal("expected error when RotateTokenWithAuditHookTx called with nil auditTxFn")
		}
	})

	shellRows := func(a, b uuid.UUID) func(string, ...any) (pgx.Rows, error) {
		return func(string, ...any) (pgx.Rows, error) {
			return &atomicTestRows{rows: [][]any{
				{a, nil, nil, nil, nil, nil},
				{b, nil, nil, nil, nil, nil},
			}}, nil
		}
	}

	t.Run("F-08: MergeUserIdentityAtomic rejects identity owned by unrelated user", func(t *testing.T) {
		tx := &atomicTestTx{
			queryFn: shellRows(userA, userB),
			queryRowFn: func(sql string, _ ...any) pgx.Row {
				if strings.Contains(sql, "user_identities") && strings.Contains(sql, "FOR UPDATE") {
					return atomicTestRow{scanFn: func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = unrelatedUser
						*(dest[1].(*string)) = "active"
						return nil
					}}
				}
				return atomicTestRow{scanFn: func(dest ...any) error {
					*(dest[0].(*bool)) = false
					return nil
				}}
			},
		}
		repo := NewUserRepo(tx)
		_, err := repo.MergeUserIdentityAtomic(ctx, userA, userB, "proj", "uid", "firebase", func(context.Context, pgx.Tx) (func(), error) {
			return func() {}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "another account") {
			t.Fatalf("expected foreign-ownership rejection, got %v", err)
		}
	})

	t.Run("F-08: MergeUserIdentityAtomic rejects revoked identity", func(t *testing.T) {
		tx := &atomicTestTx{
			queryFn: shellRows(userA, userB),
			queryRowFn: func(sql string, _ ...any) pgx.Row {
				if strings.Contains(sql, "user_identities") && strings.Contains(sql, "FOR UPDATE") {
					return atomicTestRow{scanFn: func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = userB
						*(dest[1].(*string)) = "revoked"
						return nil
					}}
				}
				return atomicTestRow{scanFn: func(dest ...any) error {
					*(dest[0].(*bool)) = false
					return nil
				}}
			},
		}
		repo := NewUserRepo(tx)
		_, err := repo.MergeUserIdentityAtomic(ctx, userA, userB, "proj", "uid", "firebase", func(context.Context, pgx.Tx) (func(), error) {
			return func() {}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("expected revoked rejection, got %v", err)
		}
	})
}
