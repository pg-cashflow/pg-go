package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type batchSender interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

type roleScopedErrRow struct {
	err error
}

func (r roleScopedErrRow) Scan(_ ...any) error {
	return r.err
}

func isAllowedDBRole(role string) bool {
	switch role {
	case DBRoleApp, DBRoleWorker, DBRoleMaint, DBRolePlatformOps:
		return true
	default:
		return false
	}
}

// RoleScopedDB wraps *pgxpool.Pool and executes every single-statement operation inside a
// pipelined BEGIN + SET LOCAL ROLE <role> + app.current_* GUCs + statement + COMMIT transaction.
// It is PgBouncer transaction-pool safe and fails closed when an active context transaction is
// missing role metadata or carries a different database role.
type RoleScopedDB struct {
	pool   *pgxpool.Pool
	sender batchSender
	role   string
}

// NewRoleScopedDB constructs a RoleScopedDB pinned to one of the four allowed ADR-040
// privilege roles (pgapp_app, pgapp_worker, pgapp_maint, pgapp_platform_ops).
func NewRoleScopedDB(pool *pgxpool.Pool, role string) (*RoleScopedDB, error) {
	if pool == nil {
		return nil, errors.New("role_scoped_db: pool must not be nil")
	}
	if !isAllowedDBRole(role) {
		return nil, fmt.Errorf("role_scoped_db: invalid database role %q", role)
	}
	return &RoleScopedDB{
		pool:   pool,
		sender: pool,
		role:   role,
	}, nil
}

func newRoleScopedDBWithSender(pool *pgxpool.Pool, sender batchSender, role string) *RoleScopedDB {
	return &RoleScopedDB{
		pool:   pool,
		sender: sender,
		role:   role,
	}
}

// Pool returns the underlying *pgxpool.Pool for transaction management.
func (s *RoleScopedDB) Pool() *pgxpool.Pool {
	return s.pool
}

// Role returns the validated ADR-040 privilege role enforced by this wrapper.
func (s *RoleScopedDB) Role() string {
	return s.role
}

func (s *RoleScopedDB) checkActiveTxRole(ctx context.Context) (pgx.Tx, error) {
	tx, ok := TxFromContext(ctx)
	if !ok {
		return nil, nil
	}
	activeRole, hasRole := TxRoleFromContext(ctx)
	if !hasRole {
		return nil, fmt.Errorf("role_scoped_db: active transaction is missing role metadata (expected %q)", s.role)
	}
	if activeRole != s.role {
		return nil, fmt.Errorf("role_scoped_db: active transaction role mismatch: got %q, want %q", activeRole, s.role)
	}
	return tx, nil
}

func (s *RoleScopedDB) roleScopeArgs(ctx context.Context) (userGUC, propGUC, tenantGUC, roleGUC string) {
	if s.role == DBRoleApp {
		return scopeGUCs(ctx)
	}
	// Non-app roles must never inherit request-scoped HTTP GUCs on pooled connections.
	return "", "", "", ""
}

func (s *RoleScopedDB) buildBatch(ctx context.Context, sql string, args ...any) *pgx.Batch {
	userGUC, propGUC, tenantGUC, roleGUC := s.roleScopeArgs(ctx)
	batch := &pgx.Batch{}
	batch.Queue("BEGIN")
	batch.Queue(setAllScopeGUCsSQL, s.role, userGUC, propGUC, tenantGUC, roleGUC)
	batch.Queue(sql, args...)
	batch.Queue("COMMIT")
	return batch
}

// Exec executes a statement under the wrapper's validated transaction-local role.
func (s *RoleScopedDB) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	tx, err := s.checkActiveTxRole(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if tx != nil {
		return tx.Exec(ctx, sql, arguments...)
	}
	if s.sender == nil {
		return pgconn.CommandTag{}, errors.New("role_scoped_db: pool must not be nil")
	}

	br := s.sender.SendBatch(ctx, s.buildBatch(ctx, sql, arguments...))
	defer br.Close()

	if _, err := br.Exec(); err != nil {
		return pgconn.CommandTag{}, fmt.Errorf("scoped exec begin: %w", err)
	}
	if _, err := br.Exec(); err != nil {
		return pgconn.CommandTag{}, fmt.Errorf("scoped exec set_config: %w", err)
	}
	tag, err := br.Exec()
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if _, err := br.Exec(); err != nil {
		return pgconn.CommandTag{}, fmt.Errorf("scoped exec commit: %w", err)
	}
	return tag, nil
}

// Query executes a query returning rows under the wrapper's validated transaction-local role.
func (s *RoleScopedDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx, err := s.checkActiveTxRole(ctx)
	if err != nil {
		return nil, err
	}
	if tx != nil {
		return tx.Query(ctx, sql, args...)
	}
	if s.sender == nil {
		return nil, errors.New("role_scoped_db: pool must not be nil")
	}

	br := s.sender.SendBatch(ctx, s.buildBatch(ctx, sql, args...))
	if _, err := br.Exec(); err != nil {
		_ = br.Close()
		return nil, fmt.Errorf("scoped query begin: %w", err)
	}
	if _, err := br.Exec(); err != nil {
		_ = br.Close()
		return nil, fmt.Errorf("scoped query set_config: %w", err)
	}
	rows, err := br.Query()
	if err != nil {
		_ = br.Close()
		return nil, err
	}
	return &batchedScopedRows{rows: rows, br: br}, nil
}

// QueryRow executes a single-row query under the wrapper's validated transaction-local role.
func (s *RoleScopedDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	tx, err := s.checkActiveTxRole(ctx)
	if err != nil {
		return roleScopedErrRow{err: err}
	}
	if tx != nil {
		return tx.QueryRow(ctx, sql, args...)
	}
	if s.sender == nil {
		return roleScopedErrRow{err: errors.New("role_scoped_db: pool must not be nil")}
	}

	br := s.sender.SendBatch(ctx, s.buildBatch(ctx, sql, args...))
	return &batchedScopedRow{br: br}
}

type batchedScopedRows struct {
	rows      pgx.Rows
	br        pgx.BatchResults
	closed    bool
	commitErr error
}

func (r *batchedScopedRows) Close() {
	if r.closed {
		return
	}
	r.closed = true
	r.rows.Close()
	if r.br != nil {
		if _, err := r.br.Exec(); err != nil && r.commitErr == nil {
			r.commitErr = err
		}
		if err := r.br.Close(); err != nil && r.commitErr == nil {
			r.commitErr = err
		}
	}
}

func (r *batchedScopedRows) Err() error {
	if err := r.rows.Err(); err != nil {
		return err
	}
	return r.commitErr
}

func (r *batchedScopedRows) CommandTag() pgconn.CommandTag                { return r.rows.CommandTag() }
func (r *batchedScopedRows) FieldDescriptions() []pgconn.FieldDescription { return r.rows.FieldDescriptions() }
func (r *batchedScopedRows) Next() bool                                   { return r.rows.Next() }
func (r *batchedScopedRows) Scan(dest ...any) error                       { return r.rows.Scan(dest...) }
func (r *batchedScopedRows) Values() ([]any, error)                       { return r.rows.Values() }
func (r *batchedScopedRows) RawValues() [][]byte                          { return r.rows.RawValues() }
func (r *batchedScopedRows) Conn() *pgx.Conn                              { return r.rows.Conn() }

type batchedScopedRow struct {
	br pgx.BatchResults
}

func (r *batchedScopedRow) Scan(dest ...any) error {
	defer r.br.Close()
	if _, err := r.br.Exec(); err != nil {
		return fmt.Errorf("scoped query begin: %w", err)
	}
	if _, err := r.br.Exec(); err != nil {
		return fmt.Errorf("scoped query set_config: %w", err)
	}
	row := r.br.QueryRow()
	scanErr := row.Scan(dest...)
	if _, err := r.br.Exec(); err != nil && scanErr == nil {
		return fmt.Errorf("scoped query commit: %w", err)
	}
	return scanErr
}
