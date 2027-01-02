package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func defaultPoolOptions(appName string) PoolOptions {
	maxConns := 25
	if s := os.Getenv("DATABASE_MAX_CONNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			maxConns = n
		}
	}
	minConns := maxConns / 5
	if minConns < 2 {
		minConns = 2
	}
	if s := os.Getenv("DATABASE_MIN_CONNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			minConns = n
		}
	}
	maxLifetime := time.Hour
	if s := os.Getenv("DATABASE_MAX_CONN_LIFETIME"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			maxLifetime = d
		}
	}
	maxIdle := 15 * time.Minute
	if s := os.Getenv("DATABASE_MAX_CONN_IDLE_TIME"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			maxIdle = d
		}
	}
	connectTimeout := 10 * time.Second
	if s := os.Getenv("DATABASE_CONNECT_TIMEOUT"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			connectTimeout = d
		}
	}
	tcpKeepAlive := 30 * time.Second
	if s := os.Getenv("DATABASE_TCP_KEEPALIVE"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			tcpKeepAlive = d
		}
	}
	pgbouncer := false
	if s := strings.ToLower(os.Getenv("DATABASE_PGBOUNCER")); s == "1" || s == "true" || s == "yes" {
		pgbouncer = true
	}

	slowQueryThreshold := 100 * time.Millisecond
	if s := os.Getenv("DATABASE_SLOW_QUERY_THRESHOLD"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			slowQueryThreshold = d
		}
	}

	statementTimeout := 30 * time.Second
	if s := os.Getenv("DATABASE_STATEMENT_TIMEOUT"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			statementTimeout = d
		}
	}
	idleInTxTimeout := 60 * time.Second
	if s := os.Getenv("DATABASE_IDLE_IN_TRANSACTION_TIMEOUT"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			idleInTxTimeout = d
		}
	}
	lockTimeout := 10 * time.Second
	if s := os.Getenv("DATABASE_LOCK_TIMEOUT"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			lockTimeout = d
		}
	}

	return PoolOptions{
		MaxConns:                 maxConns,
		MinConns:                 minConns,
		MaxConnLifetime:          maxLifetime,
		MaxConnIdleTime:          maxIdle,
		HealthCheckPeriod:        1 * time.Minute,
		ConnectTimeout:           connectTimeout,
		TCPKeepAlive:             tcpKeepAlive,
		PgBouncer:                pgbouncer,
		AppName:                  appName,
		StatementTimeout:         statementTimeout,
		IdleInTransactionTimeout: idleInTxTimeout,
		LockTimeout:              lockTimeout,
		Tracer:                   NewQueryPerfTracer(slowQueryThreshold, nil),
	}
}

func NewPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	return NewPoolWithIdentity(ctx, databaseURL, nil)
}

// NewPoolWithIdentity creates a connection pool and composes Level B identity verification
// onto AfterConnect when expected is non-nil.
func NewPoolWithIdentity(ctx context.Context, databaseURL string, expected *ExpectedDBIdentity) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}

	opt := defaultPoolOptions("pg-go-main")
	// If URL points to standard PgBouncer port 6432, auto-enable PgBouncer mode
	if cfg.ConnConfig.Port == 6432 {
		opt.PgBouncer = true
	}
	ConfigurePoolConfig(cfg, opt)
	AttachIdentityGuard(cfg, expected)

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return pool, nil
}

// NewSearchPool creates a dedicated small connection pool (default 10 connections; per-request fan-out is capped at 4) specifically
// for Search V2 queries, isolating search traffic from money paths (webhooks, ledger, payouts).
func NewSearchPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	return NewSearchPoolWithIdentity(ctx, databaseURL, nil)
}

// NewSearchPoolWithIdentity creates a dedicated search connection pool and composes Level B
// identity verification onto AfterConnect when expected is non-nil.
func NewSearchPoolWithIdentity(ctx context.Context, databaseURL string, expected *ExpectedDBIdentity) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url for search pool: %w", err)
	}

	opt := defaultPoolOptions("pg-go-search")
	maxConns := 10
	if s := os.Getenv("SEARCH_DATABASE_MAX_CONNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			maxConns = n
		}
	}
	opt.MaxConns = maxConns
	minConns := 2
	if s := os.Getenv("SEARCH_DATABASE_MIN_CONNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			minConns = n
		}
	}
	opt.MinConns = minConns
	opt.MaxConnLifetime = 30 * time.Minute
	opt.MaxConnIdleTime = 5 * time.Minute

	if cfg.ConnConfig.Port == 6432 {
		opt.PgBouncer = true
	}
	ConfigurePoolConfig(cfg, opt)
	AttachIdentityGuard(cfg, expected)

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect search pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping search pool: %w", err)
	}
	return pool, nil
}

// Migrate applies pending *.sql files from dir in lexical order with default (safe) options.
// Ordinary application startup calls Migrate(), which never mutates cluster-wide LOGIN flags.
func Migrate(ctx context.Context, pool *pgxpool.Pool, dir string) error {
	return MigrateWithOptions(ctx, pool, dir, MigrateOptions{})
}

// MigrateWithOptions applies pending *.sql files from dir in lexical order.
// Serializes concurrent migrations across processes or concurrent test packages
// using transaction-scoped advisory locks (0x50474D4947524154 / 'PGMIGRAT'),
// ensuring full compatibility with both direct connections and PgBouncer transaction-mode pooling.
func MigrateWithOptions(ctx context.Context, pool *pgxpool.Pool, dir string, opts MigrateOptions) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire conn for migration: %w", err)
	}
	defer conn.Release()

	// 64-bit advisory lock key allocated to pg-go schema migrations: ASCII 'PGMIGRAT' (0x50474D4947524154).
	const migrationLockID int64 = 0x50474D4947524154 // 'PGMIGRAT'

	_, err = conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`)
	if err != nil {
		return err
	}
	// checksum records the SHA-256 of each migration file as it was applied, so an edit to an
	// already-applied migration is detected instead of being silently ignored.
	if _, err := conn.Exec(ctx, `ALTER TABLE schema_migrations ADD COLUMN IF NOT EXISTS checksum TEXT`); err != nil {
		return fmt.Errorf("add schema_migrations.checksum: %w", err)
	}

	// Record durable fresh-install marker strictly when schema_migrations is empty so
	// partial fresh installs can safely retry while existing upgrades cannot opt in (ADR-040).
	if err := ensureBootstrapMarkerTable(ctx, conn, migrationLockID); err != nil {
		return err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	// Preload already-applied migration versions and checksums in a single round-trip
	// so idempotent re-runs (including remote Neon test suites) skip already-verified files
	// without per-file transaction/advisory-lock round-trips.
	applied := make(map[string]*string, len(files))
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("list applied migrations: %w", err)
	}
	for rows.Next() {
		var ver string
		var sum *string
		if err := rows.Scan(&ver, &sum); err != nil {
			rows.Close()
			return fmt.Errorf("scan applied migration: %w", err)
		}
		applied[ver] = sum
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate applied migrations: %w", err)
	}
	rows.Close()

	for _, name := range files {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Clean(name))) // #nosec G304
		if err != nil {
			return err
		}

		checksum, lfChecksum, crlfChecksum := migrationChecksums(body)

		if appliedChecksum, ok := applied[name]; ok && appliedChecksum != nil {
			if !matchesMigrationChecksum(*appliedChecksum, checksum, lfChecksum, crlfChecksum) {
				return fmt.Errorf("migration %s was modified after it was applied (applied checksum %s, file checksum %s): never edit an applied migration, add a new one", name, *appliedChecksum, lfChecksum)
			}
			continue
		}

		if isNoTransactionMigration(string(body)) {
			if err := applyNoTransactionMigration(ctx, pool, conn, migrationLockID, name, string(body), checksum, lfChecksum, crlfChecksum); err != nil {
				return err
			}
			continue
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}

		// Transaction-level advisory lock guarantees serialized execution across concurrent workers
		// even when connected through PgBouncer in transaction-pooling mode.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("acquire migration tx advisory lock for %s: %w", name, err)
		}

		// Check existence inside the locked transaction to prevent TOCTOU races between concurrent runners
		var appliedChecksum *string
		err = tx.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version=$1`, name).Scan(&appliedChecksum)
		switch {
		case err == nil:
			// Already applied. Verify the file has not been edited since.
			if appliedChecksum == nil {
				// Applied before checksums existed: record the current content (trust on first use).
				if _, err := tx.Exec(ctx, `UPDATE schema_migrations SET checksum=$2 WHERE version=$1 AND checksum IS NULL`, name, lfChecksum); err != nil {
					_ = tx.Rollback(ctx)
					return fmt.Errorf("record checksum for %s: %w", name, err)
				}
				if err := tx.Commit(ctx); err != nil {
					return err
				}
				continue
			}
			if !matchesMigrationChecksum(*appliedChecksum, checksum, lfChecksum, crlfChecksum) {
				_ = tx.Rollback(ctx)
				return fmt.Errorf("migration %s was modified after it was applied (applied checksum %s, file checksum %s): never edit an applied migration, add a new one", name, *appliedChecksum, lfChecksum)
			}
			_ = tx.Rollback(ctx)
			continue
		case errors.Is(err, pgx.ErrNoRows):
			// Not applied yet: fall through and apply it.
		default:
			_ = tx.Rollback(ctx)
			return err
		}

		if err := validateMigrationTransactionBoundaries(name, string(body)); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if name == migration201Version {
			if err := runPre201FreshInstallBootstrapTx(ctx, tx, opts); err != nil {
				_ = tx.Rollback(ctx)
				return err
			}
		}
		execSQL := stripGrandfatheredTopLevelTx(name, string(body))
		if _, err := tx.Exec(ctx, execSQL); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version, checksum) VALUES($1, $2)`, name, lfChecksum); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

var (
	// legacyNestedTxMigrations are already-applied migrations that included top-level BEGIN/COMMIT
	// before transaction-boundary linting was enforced. They must remain immutable on disk.
	legacyNestedTxMigrations = map[string]bool{
		"143_platform_refund_requeue_limit_and_payout_case_events.sql": true,
	}
	topLevelTxStmtRe = regexp.MustCompile(`(?im)(^|;)\s*(BEGIN(\s+TRANSACTION|\s+WORK)?|START\s+TRANSACTION|COMMIT(\s+TRANSACTION|\s+WORK)?|ROLLBACK(\s+TRANSACTION|\s+WORK)?)\s*;`)
	dollarTagRe      = regexp.MustCompile(`^\$[A-Za-z0-9_]*\$`)
)

// stripSQLNonTopLevel replaces SQL line comments (--), block comments (/* */),
// single-quoted strings ('...'), and dollar-quoted blocks ($$...$$ or $tag$...$tag$)
// with spaces so top-level transaction control statements can be detected accurately.
func stripSQLNonTopLevel(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	i := 0
	n := len(sql)
	for i < n {
		// Line comment
		if i+1 < n && sql[i] == '-' && sql[i+1] == '-' {
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment
		if i+1 < n && sql[i] == '/' && sql[i+1] == '*' {
			i += 2
			for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			b.WriteByte(' ')
			continue
		}
		// Single-quoted string
		if sql[i] == '\'' {
			i++
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteByte(' ')
			continue
		}
		// Dollar-quoted block ($$...$$ or $tag$...$tag$)
		if sql[i] == '$' {
			if tag := dollarTagRe.FindString(sql[i:]); tag != "" {
				i += len(tag)
				if end := strings.Index(sql[i:], tag); end >= 0 {
					i += end + len(tag)
				} else {
					i = n
				}
				b.WriteByte(' ')
				continue
			}
		}
		b.WriteByte(sql[i])
		i++
	}
	return b.String()
}

// validateMigrationTransactionBoundaries rejects top-level BEGIN/COMMIT/ROLLBACK/START TRANSACTION
// commands in migration files (other than grandfathered legacy migrations) because Migrate() already
// wraps each migration in an advisory-locked transaction.
func validateMigrationTransactionBoundaries(name, sql string) error {
	if legacyNestedTxMigrations[name] {
		return nil
	}
	topLevel := stripSQLNonTopLevel(sql)
	if m := topLevelTxStmtRe.FindString(topLevel); m != "" {
		return fmt.Errorf("migration %s contains forbidden top-level transaction control (%q); Migrate() manages the transaction boundary", name, strings.TrimSpace(m))
	}
	return nil
}

// stripGrandfatheredTopLevelTx removes top-level BEGIN;/COMMIT; from grandfathered migration 143
// at execution time so it runs atomically inside Migrate()'s outer advisory-locked transaction
// without modifying the migration file or its checksum on disk.
func stripGrandfatheredTopLevelTx(name, sql string) string {
	if !legacyNestedTxMigrations[name] {
		return sql
	}
	lineTxRe := regexp.MustCompile(`(?im)^\s*(BEGIN|COMMIT)\s*;\s*$`)
	return lineTxRe.ReplaceAllString(sql, "")
}

// isNoTransactionMigration reports whether the leading comment header of a
// migration file opts out of Migrate()'s outer transaction wrapper (required by
// PostgreSQL for DDL such as CREATE INDEX CONCURRENTLY).
func isNoTransactionMigration(sql string) bool {
	for _, line := range strings.Split(sql, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "--") {
			return false
		}
		comment := strings.TrimSpace(strings.TrimPrefix(trimmed, "--"))
		if strings.EqualFold(comment, "migrate:no-transaction") {
			return true
		}
	}
	return false
}

// validateSingleStatementNoTxMigration rejects multi-statement SQL in
// -- migrate:no-transaction files because PostgreSQL wraps multi-statement
// Simple Query strings in an implicit transaction block, breaking DDL such as
// CREATE INDEX CONCURRENTLY (SQLSTATE 25001).
func validateSingleStatementNoTxMigration(name, sql string) error {
	topLevel := stripSQLNonTopLevel(sql)
	parts := strings.Split(topLevel, ";")
	nonEmpty := 0
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			nonEmpty++
		}
	}
	if nonEmpty > 1 {
		return fmt.Errorf("migration %s uses -- migrate:no-transaction but contains %d SQL statements; split into one statement per non-transactional migration file", name, nonEmpty)
	}
	return nil
}

// applyNoTransactionMigration executes an opt-in non-transactional migration
// (e.g. CREATE INDEX CONCURRENTLY) under a session-level advisory lock.
// Fails closed on pooled connections (PgBouncer / Neon -pooler.) where session
// advisory locks are unsafe under transaction pooling.
func migrationChecksums(body []byte) (raw, lf, crlf string) {
	rawSum := sha256.Sum256(body)
	lfBytes := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	lfSum := sha256.Sum256(lfBytes)
	crlfBytes := bytes.ReplaceAll(lfBytes, []byte("\n"), []byte("\r\n"))
	crlfSum := sha256.Sum256(crlfBytes)
	return hex.EncodeToString(rawSum[:]), hex.EncodeToString(lfSum[:]), hex.EncodeToString(crlfSum[:])
}

func matchesMigrationChecksum(applied, raw, lf, crlf string) bool {
	return applied == raw || applied == lf || applied == crlf
}

func applyNoTransactionMigration(ctx context.Context, pool *pgxpool.Pool, conn *pgxpool.Conn, migrationLockID int64, name, body, checksum, lfChecksum, crlfChecksum string) error {
	if pool != nil && (isPooledConnConfig(pool.Config()) || (pool.Config() != nil && pool.Config().ConnConfig != nil && pool.Config().ConnConfig.DefaultQueryExecMode == pgx.QueryExecModeSimpleProtocol)) {
		return fmt.Errorf("migration %s uses -- migrate:no-transaction which requires a direct (unpooled) PostgreSQL connection; run with DATABASE_URL_UNPOOLED / DIRECT_URL instead of a pooled PgBouncer/Neon endpoint", name)
	}
	if err := validateSingleStatementNoTxMigration(name, body); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
		return fmt.Errorf("acquire migration session advisory lock for %s: %w", name, err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, migrationLockID); err != nil {
			// Discard the connection so a still-locked session is never returned to the pool.
			_ = conn.Conn().Close(unlockCtx)
		}
	}()

	var appliedChecksum *string
	err := conn.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version=$1`, name).Scan(&appliedChecksum)
	switch {
	case err == nil:
		if appliedChecksum == nil {
			if _, err := conn.Exec(ctx, `UPDATE schema_migrations SET checksum=$2 WHERE version=$1 AND checksum IS NULL`, name, lfChecksum); err != nil {
				return fmt.Errorf("record checksum for %s: %w", name, err)
			}
			return nil
		}
		if !matchesMigrationChecksum(*appliedChecksum, checksum, lfChecksum, crlfChecksum) {
			return fmt.Errorf("migration %s was modified after it was applied (applied checksum %s, file checksum %s): never edit an applied migration, add a new one", name, *appliedChecksum, lfChecksum)
		}
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		// Not applied yet: fall through.
	default:
		return err
	}

	if err := validateMigrationTransactionBoundaries(name, body); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, body); err != nil {
		return fmt.Errorf("apply %s: %w", name, err)
	}
	recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRecord()
	if _, err := conn.Exec(recordCtx, `INSERT INTO schema_migrations(version, checksum) VALUES($1, $2)`, name, lfChecksum); err != nil {
		return err
	}
	return nil
}
