package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type fakeRoleTx struct {
	pgx.Tx
	execErr       error
	queryRole     string
	queryErr      error
	committed     bool
	rolledBack    bool
	lastExecSQL   string
	lastExecArgs  []any
	lastQuerySQL  string
}

func (f *fakeRoleTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.lastExecSQL = sql
	f.lastExecArgs = args
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (f *fakeRoleTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	f.lastQuerySQL = sql
	return fakeStringRow{val: f.queryRole, err: f.queryErr}
}

func (f *fakeRoleTx) Commit(_ context.Context) error {
	f.committed = true
	return nil
}

func (f *fakeRoleTx) Rollback(_ context.Context) error {
	f.rolledBack = true
	return nil
}

type fakeStringRow struct {
	val string
	err error
}

func (r fakeStringRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) > 0 {
		if sp, ok := dest[0].(*string); ok {
			*sp = r.val
		}
	}
	return nil
}

type fakeTxBeginner struct {
	tx       *fakeRoleTx
	beginErr error
}

func (b *fakeTxBeginner) Begin(_ context.Context) (pgx.Tx, error) {
	if b.beginErr != nil {
		return nil, b.beginErr
	}
	return b.tx, nil
}

func TestWithinRoleTx_DeterministicFiveGUCsAndRoleVerification(t *testing.T) {
	uid := uuid.New()
	pid := uuid.New()
	tid := uuid.New()

	cases := []struct {
		name     string
		scope    txRoleScope
		wantArgs []any
	}{
		{
			name: "app role with full request scope",
			scope: txRoleScope{
				role:       dbRoleApp,
				userID:     uid.String(),
				propertyID: pid.String(),
				tenantID:   tid.String(),
				appRole:    "tenant",
			},
			wantArgs: []any{dbRoleApp, uid.String(), pid.String(), tid.String(), "tenant"},
		},
		{
			name:     "app role with empty request scope still sets all 5 GUCs",
			scope:    txRoleScope{role: dbRoleApp},
			wantArgs: []any{dbRoleApp, "", "", "", ""},
		},
		{
			name:     "worker role clears all 4 app GUCs",
			scope:    txRoleScope{role: dbRoleWorker},
			wantArgs: []any{dbRoleWorker, "", "", "", ""},
		},
		{
			name:     "maint role clears all 4 app GUCs",
			scope:    txRoleScope{role: dbRoleMaint},
			wantArgs: []any{dbRoleMaint, "", "", "", ""},
		},
		{
			name:     "property scope resets user/tenant/app role",
			scope:    txRoleScope{role: dbRoleApp, propertyID: pid.String()},
			wantArgs: []any{dbRoleApp, "", pid.String(), "", ""},
		},
		{
			name:     "platform_ops role clears all 4 app GUCs",
			scope:    txRoleScope{role: dbRolePlatformOps},
			wantArgs: []any{dbRolePlatformOps, "", "", "", ""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx := &fakeRoleTx{queryRole: tc.scope.role}
			beginner := &fakeTxBeginner{tx: tx}
			called := false

			err := withinRoleTx(context.Background(), beginner, tc.scope, tc.name, true, func(pgx.Tx) error {
				called = true
				return nil
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !called {
				t.Fatal("expected callback to execute")
			}
			if !tx.committed {
				t.Fatal("expected transaction commit")
			}
			if tx.lastExecSQL != setAllScopeGUCsSQL {
				t.Fatalf("expected deterministic 5-GUC SQL, got %q", tx.lastExecSQL)
			}
			if len(tx.lastExecArgs) != 5 {
				t.Fatalf("expected 5 GUC args, got %d", len(tx.lastExecArgs))
			}
			for i := range tc.wantArgs {
				if tx.lastExecArgs[i] != tc.wantArgs[i] {
					t.Fatalf("arg[%d]: want %q, got %q", i, tc.wantArgs[i], tx.lastExecArgs[i])
				}
			}
			if tx.lastQuerySQL != "SELECT current_user" {
				t.Fatalf("expected current_user verification query, got %q", tx.lastQuerySQL)
			}
		})
	}
}

func TestWithinRoleTx_FailClosedErrorsAndRoleMismatch(t *testing.T) {
	t.Run("nil pool fails closed", func(t *testing.T) {
		if err := WithinTx(context.Background(), nil, func(pgx.Tx) error { return nil }); err == nil {
			t.Fatal("expected error for nil pool in WithinTx")
		}
		if err := WithinWorkerTx(context.Background(), nil, "test_worker", func(pgx.Tx) error { return nil }); err == nil {
			t.Fatal("expected error for nil pool in WithinWorkerTx")
		}
		if err := WithinMaintTx(context.Background(), nil, "test_maint", func(pgx.Tx) error { return nil }); err == nil {
			t.Fatal("expected error for nil pool in WithinMaintTx")
		}
		if err := WithinPropertyTx(context.Background(), nil, uuid.New(), func(pgx.Tx) error { return nil }); err == nil {
			t.Fatal("expected error for nil pool in WithinPropertyTx")
		}
		if err := WithinPlatformOpsTx(context.Background(), nil, func(pgx.Tx) error { return nil }); err == nil {
			t.Fatal("expected error for nil pool in WithinPlatformOpsTx")
		}
	})

	t.Run("nil property ID fails closed", func(t *testing.T) {
		err := WithinPropertyTx(context.Background(), nil, uuid.Nil, func(pgx.Tx) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "property_id") {
			t.Fatalf("expected property_id error, got: %v", err)
		}
	})

	t.Run("set_config error rolls back and never runs callback", func(t *testing.T) {
		tx := &fakeRoleTx{execErr: errors.New("permission denied"), queryRole: dbRoleApp}
		called := false
		err := withinRoleTx(context.Background(), &fakeTxBeginner{tx: tx}, txRoleScope{role: dbRoleApp}, "test", true, func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("expected set_config error, got: %v", err)
		}
		if called || tx.committed || !tx.rolledBack {
			t.Fatalf("expected fail-closed rollback without commit/callback: called=%v committed=%v rolledBack=%v", called, tx.committed, tx.rolledBack)
		}
	})

	t.Run("current_user mismatch rolls back and never runs callback", func(t *testing.T) {
		tx := &fakeRoleTx{queryRole: dbRoleMaint} // wrong role!
		called := false
		err := withinRoleTx(context.Background(), &fakeTxBeginner{tx: tx}, txRoleScope{role: dbRoleApp}, "app", true, func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "role verification failed") {
			t.Fatalf("expected role verification failure, got: %v", err)
		}
		if called || tx.committed || !tx.rolledBack {
			t.Fatalf("expected rollback on role mismatch: called=%v committed=%v rolledBack=%v", called, tx.committed, tx.rolledBack)
		}
	})

	t.Run("nested transaction role mismatch is rejected", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleMaint}
		outerCtx := ContextWithTxRole(ContextWithTx(context.Background(), outerTx), dbRoleMaint)

		called := false
		err := WithinTx(outerCtx, nil, func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "nested transaction role mismatch") {
			t.Fatalf("expected nested role mismatch error, got: %v", err)
		}
		if called {
			t.Fatal("callback must NOT run when nested transaction role mismatches")
		}
	})

	t.Run("nested app transaction entering WithinMaintTx is rejected", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleApp}
		outerCtx := ContextWithTxRole(ContextWithTx(context.Background(), outerTx), dbRoleApp)

		called := false
		err := WithinMaintTx(outerCtx, nil, "test_maint", func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "nested transaction role mismatch") {
			t.Fatalf("expected nested role mismatch error, got: %v", err)
		}
		if called {
			t.Fatal("callback must NOT run when app tx enters WithinMaintTx")
		}
	})

	t.Run("untagged nested transaction missing role metadata is rejected", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleApp}
		outerCtx := ContextWithTx(context.Background(), outerTx) // intentionally untagged

		called := false
		err := WithinTx(outerCtx, nil, func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "missing role metadata") {
			t.Fatalf("expected missing role metadata error, got: %v", err)
		}
		if called {
			t.Fatal("callback must NOT run when nested tx lacks role metadata")
		}
	})

	t.Run("withinConfiguredTx rejects unknown role string", func(t *testing.T) {
		called := false
		err := withinConfiguredTx(context.Background(), nil, "pgapp_superuser", "bad", func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "invalid configured tx role") {
			t.Fatalf("expected invalid role error, got: %v", err)
		}
		if called {
			t.Fatal("callback must NOT run for invalid configured tx role")
		}
	})

	t.Run("spoofed context tag cannot mask actual postgres current_user mismatch", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleMaint} // actual DB role is pgapp_maint!
		spoofedCtx := ContextWithTxRole(ContextWithTx(context.Background(), outerTx), dbRoleApp)

		called := false
		err := WithinTx(spoofedCtx, nil, func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "role verification failed") {
			t.Fatalf("expected live current_user mismatch error even with matching context tag, got: %v", err)
		}
		if called {
			t.Fatal("callback must NOT run when actual current_user disagrees with spoofed context tag")
		}
	})

	t.Run("nested transaction matching role reuses outer tx", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleApp}
		outerCtx := ContextWithTxRole(ContextWithTx(context.Background(), outerTx), dbRoleApp)

		called := false
		err := WithinTx(outerCtx, nil, func(tx pgx.Tx) error {
			called = true
			if tx != outerTx {
				t.Fatal("expected outer tx reuse when role matches")
			}
			return nil
		})
		if err != nil || !called {
			t.Fatalf("expected matching nested tx reuse, got called=%v err=%v", called, err)
		}
	})

	t.Run("callback error rolls back and skips post-commit callbacks", func(t *testing.T) {
		tx := &fakeRoleTx{queryRole: dbRoleApp}
		wantErr := errors.New("domain failure")
		postCommitRan := false

		ctx := requestscope.WithRole(context.Background(), "owner")
		err := withinRoleTx(ctx, &fakeTxBeginner{tx: tx}, txRoleScope{role: dbRoleApp, appRole: "owner"}, "app", true, func(tCtx pgx.Tx) error {
			AddPostCommit(ctx, tCtx, func() { postCommitRan = true })
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected %v, got %v", wantErr, err)
		}
		if tx.committed || !tx.rolledBack || postCommitRan {
			t.Fatalf("expected rollback and no post-commit run: committed=%v rolledBack=%v postCommitRan=%v", tx.committed, tx.rolledBack, postCommitRan)
		}
	})
}

func TestExecuteInTx_NestedRoleEnforcement(t *testing.T) {
	t.Run("rejects nested worker role mismatch", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleWorker}
		ctx := ContextWithTxRole(ContextWithTx(context.Background(), outerTx), dbRoleWorker)

		called := false
		err := ExecuteInTx(ctx, nil, func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "role mismatch") {
			t.Fatalf("expected role mismatch error, got: %v", err)
		}
		if called {
			t.Fatal("callback must not execute on role mismatch")
		}
	})

	t.Run("rejects nested tx missing role metadata", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleApp}
		ctx := ContextWithTx(context.Background(), outerTx)

		err := ExecuteInTx(ctx, nil, func(pgx.Tx) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "missing role metadata") {
			t.Fatalf("expected missing role metadata error, got: %v", err)
		}
	})

	t.Run("reuses outer tx when role metadata and current_user are pgapp_app", func(t *testing.T) {
		outerTx := &fakeRoleTx{queryRole: dbRoleApp}
		ctx := ContextWithTxRole(ContextWithTx(context.Background(), outerTx), dbRoleApp)

		called := false
		err := ExecuteInTx(ctx, nil, func(tx pgx.Tx) error {
			called = true
			if tx != outerTx {
				t.Fatal("expected outer tx reuse")
			}
			return nil
		})
		if err != nil || !called {
			t.Fatalf("expected reuse success, got called=%v err=%v", called, err)
		}
	})
}
