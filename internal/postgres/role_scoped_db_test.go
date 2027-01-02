package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

type scopedFakeBatchSender struct {
	calls   int
	batches []*pgx.Batch
	result  *scopedFakeBatchResults
}

func (f *scopedFakeBatchSender) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	f.calls++
	f.batches = append(f.batches, b)
	return f.result
}

type scopedFakeBatchResults struct {
	execCalls    int
	execErrs     []error
	queryErr     error
	queryRows    pgx.Rows
	row          pgx.Row
	closeCalled  int
	closeErr     error
}

func (f *scopedFakeBatchResults) Exec() (pgconn.CommandTag, error) {
	idx := f.execCalls
	f.execCalls++
	if idx < len(f.execErrs) && f.execErrs[idx] != nil {
		return pgconn.CommandTag{}, f.execErrs[idx]
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (f *scopedFakeBatchResults) Query() (pgx.Rows, error) {
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return f.queryRows, nil
}

func (f *scopedFakeBatchResults) QueryRow() pgx.Row {
	return f.row
}

func (f *scopedFakeBatchResults) Close() error {
	f.closeCalled++
	return f.closeErr
}

type scopedFakeRow struct {
	scanErr error
	called  int
}

func (r *scopedFakeRow) Scan(_ ...any) error {
	r.called++
	return r.scanErr
}

type scopedFakeRows struct {
	closed bool
	err    error
}

func (r *scopedFakeRows) Close()                                       { r.closed = true }
func (r *scopedFakeRows) Err() error                                   { return r.err }
func (r *scopedFakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *scopedFakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *scopedFakeRows) Next() bool                                   { return false }
func (r *scopedFakeRows) Scan(_ ...any) error                          { return nil }
func (r *scopedFakeRows) Values() ([]any, error)                       { return nil, nil }
func (r *scopedFakeRows) RawValues() [][]byte                          { return nil }
func (r *scopedFakeRows) Conn() *pgx.Conn                              { return nil }

type scopedFakeTx struct {
	execCalls     int
	queryCalls    int
	queryRowCalls int
	lastSQL       string
	pgx.Tx
}

func (t *scopedFakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	t.execCalls++
	t.lastSQL = sql
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (t *scopedFakeTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	t.queryCalls++
	t.lastSQL = sql
	return &scopedFakeRows{}, nil
}

func (t *scopedFakeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	t.queryRowCalls++
	t.lastSQL = sql
	return &scopedFakeRow{}
}

func TestNewRoleScopedDB_Validation(t *testing.T) {
	dummyPool := &pgxpool.Pool{}

	allowed := []string{
		DBRoleApp,
		DBRoleWorker,
		DBRoleMaint,
		DBRolePlatformOps,
	}
	for _, role := range allowed {
		t.Run("allows_"+role, func(t *testing.T) {
			db, err := NewRoleScopedDB(dummyPool, role)
			if err != nil {
				t.Fatalf("expected role %q to be allowed, got error: %v", role, err)
			}
			if db.Role() != role {
				t.Fatalf("expected role %q, got %q", role, db.Role())
			}
			if gotPool := PoolFromDB(db); gotPool != dummyPool {
				t.Fatalf("PoolFromDB mismatch")
			}
			gotRole, ok := DBRoleFromDB(db)
			if !ok || gotRole != role {
				t.Fatalf("DBRoleFromDB = (%q, %v), want (%q, true)", gotRole, ok, role)
			}
		})
	}

	invalid := []string{
		"",
		"postgres",
		"neondb_owner",
		"pgapp_auth_writer",
		"pgapp_app; DROP TABLE users",
		"unknown",
	}
	for _, role := range invalid {
		t.Run("rejects_invalid_role_"+role, func(t *testing.T) {
			db, err := NewRoleScopedDB(dummyPool, role)
			if err == nil {
				t.Fatalf("expected error for invalid role %q, got nil", role)
			}
			if db != nil {
				t.Fatalf("expected nil db for invalid role %q", role)
			}
		})
	}

	t.Run("rejects_nil_pool", func(t *testing.T) {
		db, err := NewRoleScopedDB(nil, DBRoleApp)
		if err == nil {
			t.Fatal("expected error for nil pool, got nil")
		}
		if db != nil {
			t.Fatal("expected nil db for nil pool")
		}
	})
}

func TestRoleScopedDB_ActiveTxRoleChecks(t *testing.T) {
	ctx := context.Background()

	t.Run("matching_active_tx_executes_directly_without_batch", func(t *testing.T) {
		tx := &scopedFakeTx{}
		sender := &scopedFakeBatchSender{}
		db := newRoleScopedDBWithSender(&pgxpool.Pool{}, sender, DBRoleApp)
		txCtx := ContextWithTxRole(context.WithValue(ctx, txContextKey{}, tx), DBRoleApp)

		if _, err := db.Exec(txCtx, "SELECT 1"); err != nil {
			t.Fatalf("Exec failed: %v", err)
		}
		if _, err := db.Query(txCtx, "SELECT 2"); err != nil {
			t.Fatalf("Query failed: %v", err)
		}
		var v int
		if err := db.QueryRow(txCtx, "SELECT 3").Scan(&v); err != nil {
			t.Fatalf("QueryRow failed: %v", err)
		}

		if tx.execCalls != 1 || tx.queryCalls != 1 || tx.queryRowCalls != 1 {
			t.Fatalf("unexpected tx calls: exec=%d query=%d queryRow=%d", tx.execCalls, tx.queryCalls, tx.queryRowCalls)
		}
		if sender.calls != 0 {
			t.Fatalf("expected 0 SendBatch calls when active tx matches role, got %d", sender.calls)
		}
	})

	cases := []struct {
		name      string
		txRole    string
		setRole   bool
		wantError string
	}{
		{
			name:      "missing_role_metadata_fails_closed",
			setRole:   false,
			wantError: "missing role metadata",
		},
		{
			name:      "mismatched_role_maint_vs_app_fails_closed",
			txRole:    DBRoleMaint,
			setRole:   true,
			wantError: "role mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx := &scopedFakeTx{}
			sender := &scopedFakeBatchSender{}
			db := newRoleScopedDBWithSender(&pgxpool.Pool{}, sender, DBRoleApp)
			txCtx := context.WithValue(ctx, txContextKey{}, tx)
			if tc.setRole {
				txCtx = ContextWithTxRole(txCtx, tc.txRole)
			}

			if _, err := db.Exec(txCtx, "UPDATE dues SET status = 'waived'"); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Exec error = %v, want substring %q", err, tc.wantError)
			}
			if rows, err := db.Query(txCtx, "SELECT id FROM dues"); rows != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Query = (%v, %v), want (nil, %q)", rows, err, tc.wantError)
			}
			var v string
			if err := db.QueryRow(txCtx, "SELECT id FROM dues").Scan(&v); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("QueryRow.Scan error = %v, want substring %q", err, tc.wantError)
			}

			if tx.execCalls != 0 || tx.queryCalls != 0 || tx.queryRowCalls != 0 {
				t.Fatalf("expected ZERO SQL calls on active tx, got exec=%d query=%d queryRow=%d", tx.execCalls, tx.queryCalls, tx.queryRowCalls)
			}
			if sender.calls != 0 {
				t.Fatalf("expected ZERO SendBatch fallback calls on role mismatch, got %d", sender.calls)
			}
		})
	}
}

func TestRoleScopedDB_ScopeIsolationByRole(t *testing.T) {
	propID := uuid.New()
	userID := uuid.New()
	tenantID := uuid.New()

	scopedCtx := context.Background()
	scopedCtx = requestscope.WithPropertyID(scopedCtx, propID)
	scopedCtx = requestscope.WithUserID(scopedCtx, userID)
	scopedCtx = requestscope.WithTenantID(scopedCtx, tenantID)
	scopedCtx = requestscope.WithRole(scopedCtx, "owner")

	t.Run("app_role_forwards_request_scope_GUCs", func(t *testing.T) {
		br := &scopedFakeBatchResults{}
		sender := &scopedFakeBatchSender{result: br}
		db := newRoleScopedDBWithSender(&pgxpool.Pool{}, sender, DBRoleApp)

		if _, err := db.Exec(scopedCtx, "SELECT 1"); err != nil {
			t.Fatalf("Exec failed: %v", err)
		}
		if len(sender.batches) != 1 || sender.batches[0].Len() != 4 {
			t.Fatalf("expected 1 batch with 4 statements, got %d batches", len(sender.batches))
		}
		setCfg := sender.batches[0].QueuedQueries[1]
		if setCfg.Arguments[0] != DBRoleApp {
			t.Fatalf("role arg = %v, want %q", setCfg.Arguments[0], DBRoleApp)
		}
		if setCfg.Arguments[1] != userID.String() || setCfg.Arguments[2] != propID.String() || setCfg.Arguments[3] != tenantID.String() || setCfg.Arguments[4] != "owner" {
			t.Fatalf("unexpected app scope args: %v", setCfg.Arguments)
		}
	})

	for _, nonAppRole := range []string{DBRoleWorker, DBRoleMaint, DBRolePlatformOps} {
		t.Run("non_app_role_clears_request_scope_GUCs_"+nonAppRole, func(t *testing.T) {
			br := &scopedFakeBatchResults{}
			sender := &scopedFakeBatchSender{result: br}
			db := newRoleScopedDBWithSender(&pgxpool.Pool{}, sender, nonAppRole)

			if _, err := db.Exec(scopedCtx, "SELECT 1"); err != nil {
				t.Fatalf("Exec failed: %v", err)
			}
			setCfg := sender.batches[0].QueuedQueries[1]
			if setCfg.Arguments[0] != nonAppRole {
				t.Fatalf("role arg = %v, want %q", setCfg.Arguments[0], nonAppRole)
			}
			for i := 1; i <= 4; i++ {
				if setCfg.Arguments[i] != "" {
					t.Fatalf("expected cleared GUC arg[%d] for %s, got %q", i, nonAppRole, setCfg.Arguments[i])
				}
			}
		})
	}
}

func TestRoleScopedDB_FailurePathsCloseBatchAndReturnErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("set_config denied")

	t.Run("exec_set_config_failure_returns_error_and_closes_batch", func(t *testing.T) {
		br := &scopedFakeBatchResults{execErrs: []error{nil, boom}}
		sender := &scopedFakeBatchSender{result: br}
		db := newRoleScopedDBWithSender(&pgxpool.Pool{}, sender, DBRoleMaint)

		_, err := db.Exec(ctx, "DELETE FROM outbox_events")
		if !errors.Is(err, boom) {
			t.Fatalf("expected %v, got %v", boom, err)
		}
		if br.closeCalled != 1 {
			t.Fatalf("expected Close called once, got %d", br.closeCalled)
		}
		// Must stop at set_config (2 Exec calls: BEGIN, set_config) and never read app query result.
		if br.execCalls != 2 {
			t.Fatalf("expected 2 Exec calls (BEGIN + set_config), got %d", br.execCalls)
		}
	})

	t.Run("query_commit_failure_surfaces_on_rows_Err", func(t *testing.T) {
		commitBoom := errors.New("commit failed")
		br := &scopedFakeBatchResults{
			execErrs:  []error{nil, nil, commitBoom},
			queryRows: &scopedFakeRows{},
		}
		sender := &scopedFakeBatchSender{result: br}
		db := newRoleScopedDBWithSender(&pgxpool.Pool{}, sender, DBRoleWorker)

		rows, err := db.Query(ctx, "SELECT 1")
		if err != nil {
			t.Fatalf("Query unexpected error: %v", err)
		}
		rows.Close()
		if !errors.Is(rows.Err(), commitBoom) {
			t.Fatalf("expected rows.Err() = %v, got %v", commitBoom, rows.Err())
		}
		if br.closeCalled != 1 {
			t.Fatalf("expected Close called once, got %d", br.closeCalled)
		}
	})

	t.Run("query_row_set_config_failure_skips_app_row_and_closes_batch", func(t *testing.T) {
		row := &scopedFakeRow{}
		br := &scopedFakeBatchResults{
			execErrs: []error{nil, boom},
			row:      row,
		}
		sender := &scopedFakeBatchSender{result: br}
		db := newRoleScopedDBWithSender(&pgxpool.Pool{}, sender, DBRolePlatformOps)

		var out int
		err := db.QueryRow(ctx, "SELECT 1").Scan(&out)
		if !errors.Is(err, boom) {
			t.Fatalf("expected %v, got %v", boom, err)
		}
		if row.called != 0 {
			t.Fatalf("expected application row Scan not to run after set_config error, got %d", row.called)
		}
		if br.closeCalled != 1 {
			t.Fatalf("expected Close called once, got %d", br.closeCalled)
		}
	})
}
