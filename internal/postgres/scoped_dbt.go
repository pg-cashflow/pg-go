package postgres

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// ScopedDB wraps *pgxpool.Pool and sets pgapp_app plus app.current_* GUCs before executing queries.
// It delegates to RoleScopedDB pinned to DBRoleApp so it is safe under PgBouncer transaction pooling
// and fails closed if an active context transaction has missing or mismatched role metadata.
type ScopedDB struct {
	pool *pgxpool.Pool
}

// NewScopedDB constructs a property-scoped DB handle wrapping a pool pinned to pgapp_app.
func NewScopedDB(pool *pgxpool.Pool) *ScopedDB {
	return &ScopedDB{pool: pool}
}

func (s *ScopedDB) roleScoped() *RoleScopedDB {
	var sender batchSender
	if s.pool != nil {
		sender = s.pool
	}
	return newRoleScopedDBWithSender(s.pool, sender, DBRoleApp)
}

// Pool returns the underlying *pgxpool.Pool for transaction management.
func (s *ScopedDB) Pool() *pgxpool.Pool {
	return s.pool
}

// Role returns the enforced ADR-040 role (DBRoleApp).
func (s *ScopedDB) Role() string {
	return DBRoleApp
}

// scopeGUCs returns transaction-local PostgreSQL GUC strings for user, property, tenant, and role scope.
func scopeGUCs(ctx context.Context) (userGUC, propGUC, tenantGUC, roleGUC string) {
	if userID, ok := requestscope.UserIDFromContext(ctx); ok && userID != uuid.Nil {
		userGUC = userID.String()
	}
	if propID, ok := requestscope.PropertyIDFromContext(ctx); ok && propID != uuid.Nil {
		propGUC = propID.String()
	}
	if tenantID, ok := requestscope.TenantIDFromContext(ctx); ok && tenantID != uuid.Nil {
		tenantGUC = tenantID.String()
	}
	if role, ok := requestscope.RoleFromContext(ctx); ok {
		roleGUC = role
	}
	return userGUC, propGUC, tenantGUC, roleGUC
}

// Exec executes a statement under pgapp_app and transaction-local request scope GUCs.
func (s *ScopedDB) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	return s.roleScoped().Exec(ctx, sql, arguments...)
}

// Query executes a query returning rows under pgapp_app and transaction-local request scope GUCs.
func (s *ScopedDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return s.roleScoped().Query(ctx, sql, args...)
}

// QueryRow executes a single-row query under pgapp_app and transaction-local request scope GUCs.
func (s *ScopedDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return s.roleScoped().QueryRow(ctx, sql, args...)
}
