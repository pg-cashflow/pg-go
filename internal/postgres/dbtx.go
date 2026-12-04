package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ARCHITECTURAL CONVENTION: DBTX vs. Pool-Only vs. Dual-Mode Repositories
//
// Repositories in this package adhere to three verified transactional models:
//
// 1. Single-Query / Delegated Repositories (DBTX):
//    - Examples: DueRepo, TenantRepo, OutboxRepo.
//    - Constructor: NewXYZRepo(db DBTX).
//    - Verified invariant: Methods execute at most one mutating statement (Exec/QueryRow).
//      They do NOT manage transactions internally; atomicity across multiple operations
//      is the sole responsibility of the caller (e.g., via postgres.WithinTx or an outer pgx.Tx).
//
// 2. Pool-Only Repositories (Compile-time Atomicity):
//    - Example: FinanceRepo.
//    - Constructor: NewFinanceRepo(pool *pgxpool.Pool).
//    - Invariant: When a repository never participates in an outer transaction, it accepts
//      ONLY *pgxpool.Pool at the constructor boundary. Multi-statement methods (InsertJournal,
//      SaveUnifiedSettings, EnsureDefaults) execute directly inside WithinTx(ctx, r.pool, ...).
//      This guarantees compile-time safety and prevents silent non-transactional degradation.
//
// 3. Dual-Mode Repositories (Pool or Transactional Context):
//    - Examples: PaymentIntentRepo, PaymentRepo.
//    - Constructor: NewXYZRepo(db DBTX) + WithTx(tx pgx.Tx).
//    - Invariant: When multi-write methods (e.g., PaymentIntentRepo.CreateWithDues,
//      PaymentRepo.Create) can be invoked standalone from a service OR inside an existing
//      caller transaction, they MUST explicitly handle both modes safely:
//          if pool, ok := r.db.(*pgxpool.Pool); ok {
//              return WithinTx(ctx, pool, func(tx pgx.Tx) error { return op(r.WithTx(tx)) })
//          }
//          return op(r) // executes on outer caller's tx; atomicity guaranteed by caller
//      NEVER provide an unguarded fallback that silently executes multi-statement writes without a transaction.

// DBTX is satisfied by *pgxpool.Pool and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type txContextKey struct{}

// ContextWithTx stores a pgx.Tx in the context for propagation into downstream transactions.
func ContextWithTx(ctx context.Context, tx pgx.Tx) context.Context {
	return context.WithValue(ctx, txContextKey{}, tx)
}

// TxFromContext retrieves an active pgx.Tx from the context if present.
func TxFromContext(ctx context.Context) (pgx.Tx, bool) {
	tx, ok := ctx.Value(txContextKey{}).(pgx.Tx)
	return tx, ok
}

// WithinTx runs fn inside a transaction. Commits on nil error; rolls back otherwise.
// If the context already carries an active pgx.Tx via ContextWithTx, fn is executed directly
// within that existing transaction to guarantee cross-service atomicity without duplicate connections.
func WithinTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	if existingTx, ok := TxFromContext(ctx); ok {
		return fn(existingTx)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	userGuc, propGuc, tenantGuc, roleGuc := scopeGUCs(ctx)
	if userGuc != "" || propGuc != "" || tenantGuc != "" || roleGuc != "" {
		if _, err := tx.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.current_user_id', $1, true), set_config('app.current_property_id', $2, true), set_config('app.current_tenant_id', $3, true), set_config('app.current_role', $4, true)", userGuc, propGuc, tenantGuc, roleGuc); err != nil {
			return fmt.Errorf("set local request scope: %w", err)
		}
	}

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

// WithinPropertyTx runs fn inside a transaction strictly scoped to propertyID as pgapp_app.
// Fails closed if pool is nil or propertyID is uuid.Nil.
func WithinPropertyTx(ctx context.Context, pool *pgxpool.Pool, propID uuid.UUID, fn func(tx pgx.Tx) error) error {
	if pool == nil {
		return errors.New("postgres: pool is nil for property-scoped transaction")
	}
	if propID == uuid.Nil {
		return errors.New("postgres: property_id must not be nil for property-scoped transaction")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin property tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.current_user_id', '', true), set_config('app.current_property_id', $1, true)", propID.String()); err != nil {
		return fmt.Errorf("set property scope: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit property tx: %w", err)
	}
	return nil
}

// WithinPlatformOpsTx runs fn inside a transaction scoped to the isolated pgapp_platform_ops role.
// Clears app.current_property_id, verifies current_user = 'pgapp_platform_ops', and fails closed
// if pool is nil, role assignment fails, or current_user verification fails.
func WithinPlatformOpsTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	if pool == nil {
		return errors.New("postgres: pool is nil for platform-ops transaction")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin platform ops tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT set_config('role', 'pgapp_platform_ops', true), set_config('app.current_user_id', '', true), set_config('app.current_property_id', '', true)"); err != nil {
		return fmt.Errorf("set platform_ops role: %w", err)
	}
	var currentRole string
	if err := tx.QueryRow(ctx, "SELECT current_user").Scan(&currentRole); err != nil {
		return fmt.Errorf("verify platform_ops current_user: %w", err)
	}
	if currentRole != "pgapp_platform_ops" {
		return fmt.Errorf("platform_ops role verification failed: current_user=%q, want pgapp_platform_ops", currentRole)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit platform ops tx: %w", err)
	}
	return nil
}

// PoolFromDB extracts the underlying *pgxpool.Pool if the handle is or wraps a pool.
func PoolFromDB(db DBTX) *pgxpool.Pool {
	if pool, ok := db.(*pgxpool.Pool); ok {
		return pool
	}
	if scoped, ok := db.(*ScopedDB); ok {
		return scoped.Pool()
	}
	if provider, ok := db.(interface{ Pool() *pgxpool.Pool }); ok {
		return provider.Pool()
	}
	return nil
}

// ExecuteInTx executes fn within an atomic transaction.
// If an active transaction exists in ctx, fn is executed directly.
// If db is already a pgx.Tx, fn is executed directly.
// If db is or wraps *pgxpool.Pool, it opens a transaction via WithinTx.
// Otherwise, it returns an explicit error to prevent unguarded non-transactional execution.
func ExecuteInTx(ctx context.Context, db DBTX, fn func(tx pgx.Tx) error) error {
	if existingTx, ok := TxFromContext(ctx); ok {
		return fn(existingTx)
	}
	if tx, ok := db.(pgx.Tx); ok {
		return fn(tx)
	}
	if pool := PoolFromDB(db); pool != nil {
		return WithinTx(ctx, pool, fn)
	}
	return errors.New("dbtx: cannot execute multi-statement operation: db handle is not transaction-capable")
}
