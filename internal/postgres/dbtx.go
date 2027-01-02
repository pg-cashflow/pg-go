package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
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
//      if existingTx, ok := TxFromContext(ctx); ok {
//          return op(r.WithTx(existingTx))
//      }
//      if tx, ok := r.db.(pgx.Tx); ok {
//          return op(r.WithTx(tx))
//      }
//      if pool := PoolFromDB(r.db); pool != nil {
//          return WithinTx(ctx, pool, func(tx pgx.Tx) error { return op(r.WithTx(tx)) })
//      }
//      return errors.New("database handle does not support transactions")
//      NEVER provide an unguarded fallback that silently executes multi-statement writes without a transaction.

// DBTX is satisfied by *pgxpool.Pool and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type txContextKey struct{}
type txRoleContextKey struct{}
type postCommitContextKey struct{}

const (
	// DBRoleApp is the least-privileged application runtime database role.
	DBRoleApp = "pgapp_app"
	// DBRoleWorker is the bounded background-worker database role.
	DBRoleWorker = "pgapp_worker"
	// DBRoleMaint is the maintenance/bootstrap database role.
	DBRoleMaint = "pgapp_maint"
	// DBRolePlatformOps is the isolated platform operations database role.
	DBRolePlatformOps = "pgapp_platform_ops"

	dbRoleApp         = DBRoleApp
	dbRoleWorker      = DBRoleWorker
	dbRoleMaint       = DBRoleMaint
	dbRolePlatformOps = DBRolePlatformOps

	setAllScopeGUCsSQL = "SELECT set_config('role', $1, true), set_config('app.current_user_id', $2, true), set_config('app.current_property_id', $3, true), set_config('app.current_tenant_id', $4, true), set_config('app.current_role', $5, true)"
)

type txRoleScope struct {
	role       string
	userID     string
	propertyID string
	tenantID   string
	appRole    string
}

type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

func isNilBeginner(b txBeginner) bool {
	if b == nil {
		return true
	}
	if p, ok := b.(*pgxpool.Pool); ok {
		return p == nil
	}
	return false
}

// TxRoleFromContext returns the active transaction's verified database role if recorded.
func TxRoleFromContext(ctx context.Context) (string, bool) {
	role, ok := ctx.Value(txRoleContextKey{}).(string)
	return role, ok && role != ""
}

// ContextWithTxRole records the verified database role associated with a context transaction.
func ContextWithTxRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, txRoleContextKey{}, role)
}

func verifyTxCurrentRole(ctx context.Context, tx pgx.Tx, expectedRole, auditLabel string) error {
	var currentRole string
	if err := tx.QueryRow(ctx, "SELECT current_user").Scan(&currentRole); err != nil {
		return fmt.Errorf("verify current_user for %s (%s): %w", expectedRole, auditLabel, err)
	}
	if currentRole != expectedRole {
		return fmt.Errorf("transaction role verification failed (%s): current_user=%q, want %q", auditLabel, currentRole, expectedRole)
	}
	return nil
}

func applyAndVerifyTxRole(ctx context.Context, tx pgx.Tx, scope txRoleScope, auditLabel string) error {
	if _, err := tx.Exec(ctx, setAllScopeGUCsSQL, scope.role, scope.userID, scope.propertyID, scope.tenantID, scope.appRole); err != nil {
		return fmt.Errorf("set local scope for %s (%s): %w", scope.role, auditLabel, err)
	}
	return verifyTxCurrentRole(ctx, tx, scope.role, auditLabel)
}

func checkNestedTxRole(ctx context.Context, requiredRole, auditLabel string) error {
	activeRole, ok := TxRoleFromContext(ctx)
	if !ok {
		return fmt.Errorf("postgres: nested transaction missing role metadata (%s): requested=%q", auditLabel, requiredRole)
	}
	if activeRole != requiredRole {
		return fmt.Errorf("postgres: nested transaction role mismatch (%s): active=%q, requested=%q", auditLabel, activeRole, requiredRole)
	}
	return nil
}

// ErrPropertyScopeMismatch is returned when a DBRoleApp context already carries
// a property scope that differs from an explicit authorized propertyID argument.
var ErrPropertyScopeMismatch = errors.New("postgres: property scope mismatch")

// ErrPropertyScopeMissing is returned when a DBRoleApp transaction requires a
// property scope but neither ctx nor an explicit propertyID supplies one.
var ErrPropertyScopeMissing = errors.New("postgres: property scope required")

// resolveAppPropertyScope enforces fail-closed property scope rules for DBRoleApp
// transactions. Non-app roles (DBRoleMaint, DBRoleWorker, DBRolePlatformOps) pass
// through unchanged because their transactions explicitly clear app.current_* GUCs
// and assume their dedicated role.
//
// For DBRoleApp (txRole == "" or DBRoleApp):
//   - ctx missing, explicit non-nil    -> backfill via requestscope.WithPropertyID
//   - ctx present == explicit non-nil  -> preserve existing ctx
//   - ctx present != explicit non-nil  -> reject with ErrPropertyScopeMismatch
//   - ctx missing, explicit uuid.Nil   -> reject with ErrPropertyScopeMissing
//   - ctx present, explicit uuid.Nil   -> preserve existing ctx
func resolveAppPropertyScope(ctx context.Context, txRole string, propertyID uuid.UUID) (context.Context, error) {
	if txRole != "" && txRole != DBRoleApp {
		return ctx, nil
	}
	ctxPropID, hasCtxProp := requestscope.PropertyIDFromContext(ctx)
	if hasCtxProp && ctxPropID != uuid.Nil {
		if propertyID != uuid.Nil && ctxPropID != propertyID {
			return ctx, fmt.Errorf("%w: context=%s, explicit=%s", ErrPropertyScopeMismatch, ctxPropID, propertyID)
		}
		return ctx, nil
	}
	if propertyID == uuid.Nil {
		return ctx, ErrPropertyScopeMissing
	}
	return requestscope.WithPropertyID(ctx, propertyID), nil
}

// withinConfiguredTx dispatches to the explicit transaction helper matching txRole.
// An empty txRole defaults to the least-privileged DBRoleApp (fail-closed default);
// any unknown role string fails closed with an explicit error.
func withinConfiguredTx(ctx context.Context, pool *pgxpool.Pool, txRole, auditLabel string, fn func(tx pgx.Tx) error) error {
	switch txRole {
	case "", DBRoleApp:
		return WithinTx(ctx, pool, fn)
	case DBRoleWorker:
		return WithinWorkerTx(ctx, pool, auditLabel, fn)
	case DBRoleMaint:
		return WithinMaintTx(ctx, pool, auditLabel, fn)
	case DBRolePlatformOps:
		return WithinPlatformOpsTx(ctx, pool, fn)
	default:
		return fmt.Errorf("postgres: invalid configured tx role %q (%s)", txRole, auditLabel)
	}
}

func withinRoleTx(ctx context.Context, beginner txBeginner, scope txRoleScope, auditLabel string, useQueue bool, fn func(tx pgx.Tx) error) error {
	if existingTx, ok := TxFromContext(ctx); ok {
		if err := checkNestedTxRole(ctx, scope.role, auditLabel); err != nil {
			return err
		}
		if err := verifyTxCurrentRole(ctx, existingTx, scope.role, auditLabel); err != nil {
			return err
		}
		return fn(existingTx)
	}
	if isNilBeginner(beginner) {
		return fmt.Errorf("postgres: pool is nil for %s transaction (%s)", scope.role, auditLabel)
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin %s tx (%s): %w", scope.role, auditLabel, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := applyAndVerifyTxRole(ctx, tx, scope, auditLabel); err != nil {
		return err
	}

	if !useQueue {
		if err := fn(tx); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit %s tx (%s): %w", scope.role, auditLabel, err)
		}
		return nil
	}

	q := &PostCommitQueue{}
	wrappedTx := &postCommitTx{Tx: tx, queue: q}
	if err := fn(wrappedTx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit %s tx (%s): %w", scope.role, auditLabel, err)
	}
	q.Run()
	return nil
}

// PostCommitQueue collects post-commit callbacks for an outermost transaction and
// executes each at most once after the PostgreSQL commit succeeds.
type PostCommitQueue struct {
	mu  sync.Mutex
	fns []func()
	ran bool
}

// Add appends fn to the queue if non-nil and not yet executed.
func (q *PostCommitQueue) Add(fn func()) {
	if q == nil || fn == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ran {
		return
	}
	q.fns = append(q.fns, fn)
}

// Run executes all queued callbacks once in FIFO order, recovering any panic so
// subsequent callbacks still run.
func (q *PostCommitQueue) Run() {
	if q == nil {
		return
	}
	q.mu.Lock()
	if q.ran {
		q.mu.Unlock()
		return
	}
	q.ran = true
	fns := q.fns
	q.fns = nil
	q.mu.Unlock()

	for _, fn := range fns {
		RunPostCommitSafe(fn)
	}
}

// RunPostCommitSafe executes a single post-commit callback with panic recovery.
func RunPostCommitSafe(fn func()) {
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("CRITICAL: postgres.post_commit_callback_panic", "panic", r)
		}
	}()
	fn()
}

type postCommitTx struct {
	pgx.Tx
	queue *PostCommitQueue
}

func (t *postCommitTx) PostCommitQueue() *PostCommitQueue {
	return t.queue
}

// PostCommitQueueFromContext returns the transaction-scoped PostCommitQueue if present.
func PostCommitQueueFromContext(ctx context.Context) *PostCommitQueue {
	q, _ := ctx.Value(postCommitContextKey{}).(*PostCommitQueue)
	return q
}

// AddPostCommit registers fn with the active outermost transaction's PostCommitQueue
// (via ctx or tx). Returns true if deferred to an outer transaction owner, or false
// if no PostCommitQueue is attached (caller must return fn to its caller).
func AddPostCommit(ctx context.Context, tx pgx.Tx, fn func()) bool {
	if fn == nil {
		return true
	}
	if q := PostCommitQueueFromContext(ctx); q != nil {
		q.Add(fn)
		return true
	}
	if p, ok := tx.(interface{ PostCommitQueue() *PostCommitQueue }); ok {
		if q := p.PostCommitQueue(); q != nil {
			q.Add(fn)
			return true
		}
	}
	return false
}

// ContextWithTx stores a pgx.Tx in the context for propagation into downstream transactions.
// If tx carries a PostCommitQueue from an enclosing WithinTx and ctx does not yet have one,
// the queue is also attached to ctx so nested operations defer callbacks to the outer commit.
func ContextWithTx(ctx context.Context, tx pgx.Tx) context.Context {
	ctx = context.WithValue(ctx, txContextKey{}, tx)
	if PostCommitQueueFromContext(ctx) == nil {
		if p, ok := tx.(interface{ PostCommitQueue() *PostCommitQueue }); ok {
			if q := p.PostCommitQueue(); q != nil {
				ctx = context.WithValue(ctx, postCommitContextKey{}, q)
			}
		}
	}
	return ctx
}

// TxFromContext retrieves an active pgx.Tx from the context if present.
func TxFromContext(ctx context.Context) (pgx.Tx, bool) {
	tx, ok := ctx.Value(txContextKey{}).(pgx.Tx)
	return tx, ok && tx != nil
}

// DetachedPostCommitContext returns a non-canceled copy of ctx with active transaction,
// transaction-role, and post-commit queue handles cleared so post-commit callbacks open
// fresh transactions instead of reusing an already-committed pgx.Tx.
func DetachedPostCommitContext(ctx context.Context) context.Context {
	detached := context.WithoutCancel(ctx)
	detached = context.WithValue(detached, txContextKey{}, nil)
	detached = context.WithValue(detached, txRoleContextKey{}, "")
	detached = context.WithValue(detached, postCommitContextKey{}, nil)
	return detached
}

// WithinTx runs fn inside an application transaction strictly scoped to pgapp_app.
// Deterministically initializes all five transaction-local GUCs (role + 4 app.current_* keys)
// and verifies SELECT current_user = 'pgapp_app'. Rejects incompatible nested transaction roles.
// Post-commit callbacks registered via AddPostCommit run only after the outermost commit succeeds.
func WithinTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	userGuc, propGuc, tenantGuc, roleGuc := scopeGUCs(ctx)
	scope := txRoleScope{
		role:       dbRoleApp,
		userID:     userGuc,
		propertyID: propGuc,
		tenantID:   tenantGuc,
		appRole:    roleGuc,
	}
	return withinRoleTx(ctx, pool, scope, "app", true, fn)
}

// WithinWorkerTx runs fn inside a background-worker transaction strictly scoped to pgapp_worker.
// workerName is strictly audit metadata and never grants database privileges.
// Clears all four app.current_* GUCs so pooled connections never inherit stale HTTP scope,
// verifies SELECT current_user = 'pgapp_worker', and rejects incompatible nested roles.
func WithinWorkerTx(ctx context.Context, pool *pgxpool.Pool, workerName string, fn func(tx pgx.Tx) error) error {
	if workerName == "" {
		workerName = "unnamed_worker"
	}
	scope := txRoleScope{role: dbRoleWorker}
	return withinRoleTx(ctx, pool, scope, "worker:"+workerName, true, fn)
}

// WithinMaintTx runs fn inside a maintenance/bootstrap transaction strictly scoped to pgapp_maint.
// purpose is strictly audit metadata and never grants database privileges.
// Clears all four app.current_* GUCs, verifies SELECT current_user = 'pgapp_maint',
// and rejects incompatible nested transaction roles.
func WithinMaintTx(ctx context.Context, pool *pgxpool.Pool, purpose string, fn func(tx pgx.Tx) error) error {
	if purpose == "" {
		purpose = "unnamed_maint"
	}
	scope := txRoleScope{role: dbRoleMaint}
	return withinRoleTx(ctx, pool, scope, "maint:"+purpose, true, fn)
}

// WithinPropertyTx runs fn inside a transaction strictly scoped to propertyID as pgapp_app.
// Deterministically resets all five transaction-local GUCs (clearing user/tenant/app role)
// and verifies SELECT current_user = 'pgapp_app'. Fails closed if pool is nil or propertyID is uuid.Nil.
func WithinPropertyTx(ctx context.Context, pool *pgxpool.Pool, propID uuid.UUID, fn func(tx pgx.Tx) error) error {
	if propID == uuid.Nil {
		return errors.New("postgres: property_id must not be nil for property-scoped transaction")
	}
	scope := txRoleScope{
		role:       dbRoleApp,
		propertyID: propID.String(),
	}
	return withinRoleTx(ctx, pool, scope, "property", false, fn)
}

// WithinPlatformOpsTx runs fn inside a transaction scoped to the isolated pgapp_platform_ops role.
// Deterministically clears all four app.current_* GUCs, verifies current_user = 'pgapp_platform_ops',
// and fails closed if pool is nil, role assignment fails, nested role mismatches, or verification fails.
func WithinPlatformOpsTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	scope := txRoleScope{role: dbRolePlatformOps}
	return withinRoleTx(ctx, pool, scope, "platform_ops", false, fn)
}

// PoolFromDB extracts the underlying *pgxpool.Pool if the handle is or wraps a pool.
func PoolFromDB(db DBTX) *pgxpool.Pool {
	if pool, ok := db.(*pgxpool.Pool); ok {
		return pool
	}
	if scoped, ok := db.(*ScopedDB); ok {
		return scoped.Pool()
	}
	if roleScoped, ok := db.(*RoleScopedDB); ok {
		return roleScoped.Pool()
	}
	if provider, ok := db.(interface{ Pool() *pgxpool.Pool }); ok {
		return provider.Pool()
	}
	return nil
}

// DBRoleFromDB extracts the configured ADR-040 database role if the handle carries one.
func DBRoleFromDB(db DBTX) (string, bool) {
	if roleScoped, ok := db.(*RoleScopedDB); ok && roleScoped != nil {
		return roleScoped.Role(), true
	}
	if scoped, ok := db.(*ScopedDB); ok && scoped != nil {
		return scoped.Role(), true
	}
	if provider, ok := db.(interface{ Role() string }); ok {
		if role := provider.Role(); isAllowedDBRole(role) {
			return role, true
		}
	}
	return "", false
}

// ExecuteInTx executes fn within an atomic application transaction (pgapp_app).
// If an active transaction exists in ctx, it verifies role metadata and current_user = 'pgapp_app'
// before reusing it. If db is already a pgx.Tx, fn is executed directly.
// If db is or wraps *pgxpool.Pool, it opens a transaction via WithinTx.
// Otherwise, it returns an explicit error to prevent unguarded non-transactional execution.
func ExecuteInTx(ctx context.Context, db DBTX, fn func(tx pgx.Tx) error) error {
	if existingTx, ok := TxFromContext(ctx); ok {
		if err := checkNestedTxRole(ctx, dbRoleApp, "execute_in_tx"); err != nil {
			return err
		}
		if err := verifyTxCurrentRole(ctx, existingTx, dbRoleApp, "execute_in_tx"); err != nil {
			return err
		}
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
