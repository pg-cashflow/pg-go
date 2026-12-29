package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestPhase2A_F_P2_02_03_MigrationSafetyLinterRegex(t *testing.T) {
	if !sessionLockTimeoutRegex.MatchString(stripSQLComments("SET lock_timeout = '5s';")) {
		t.Fatal("expected session-level SET lock_timeout to be rejected")
	}
	if !sessionLockTimeoutRegex.MatchString(stripSQLComments("SET SESSION lock_timeout = '5s';")) {
		t.Fatal("expected SET SESSION lock_timeout to be rejected")
	}
	if sessionLockTimeoutRegex.MatchString(stripSQLComments("SET LOCAL lock_timeout = '5s';")) {
		t.Fatal("expected SET LOCAL lock_timeout to be allowed")
	}
	if sessionLockTimeoutRegex.MatchString(stripSQLComments("-- SET lock_timeout = '5s';\nSET LOCAL lock_timeout = '5s';")) {
		t.Fatal("expected commented SET lock_timeout to be ignored")
	}

	if !hasNonConcurrentCreateIndex(stripSQLComments("CREATE INDEX idx_foo ON bar (col);")) {
		t.Fatal("expected bare CREATE INDEX to be rejected")
	}
	if !hasNonConcurrentCreateIndex(stripSQLComments("CREATE UNIQUE INDEX IF NOT EXISTS idx_foo ON bar (col);")) {
		t.Fatal("expected bare CREATE UNIQUE INDEX to be rejected")
	}
	if hasNonConcurrentCreateIndex(stripSQLComments("CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foo ON bar (col);")) {
		t.Fatal("expected CREATE INDEX CONCURRENTLY to be allowed")
	}
}

func TestPhase2A_F_P2_01_Migration194_ImmutableAuditGrants_LivePG17(t *testing.T) {
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v), skipping live test", err)
	}
	defer pool.Close()

	tables := []string{"public.financial_corrections", "public.ledger_control_overrides"}
	principals := []string{"public", DBRoleApp, DBRoleWorker, DBRolePlatformOps, DBRoleMaint}
	deniedPrivs := []string{"UPDATE", "DELETE", "TRUNCATE"}

	// 1. Verify effective privileges (direct + inherited via role membership) via has_table_privilege.
	t.Run("effective_privileges_denied_for_all_five_principals", func(t *testing.T) {
		for _, tbl := range tables {
			for _, role := range principals {
				for _, priv := range deniedPrivs {
					var hasPriv bool
					err := pool.QueryRow(ctx, `SELECT has_table_privilege($1, $2, $3)`, role, tbl, priv).Scan(&hasPriv)
					if err != nil {
						t.Fatalf("has_table_privilege(%s, %s, %s): %v", role, tbl, priv, err)
					}
					if hasPriv {
						t.Fatalf("F-P2-01 violation: principal %q still has %s privilege on %s", role, priv, tbl)
					}
				}
			}
		}
	})

	// 2. Verify actual UPDATE and DELETE statements fail with SQLSTATE 42501 for all 4 database roles,
	//    while legitimate ReopenTieOut audit insertion still succeeds.
	t.Run("runtime_dml_denied_and_reopen_audit_preserved", func(t *testing.T) {
		propID := uuid.New()
		ownerID := uuid.New()
		invCode := "M194" + propID.String()[:5]
		ownerPhone := "+9196" + fmt.Sprintf("%08d", time.Now().UnixNano()%100000000)

		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, 'M194 Test PG', '194 Audit St', $2, 'm194@upi', 'M194 Owner', 'm194@test.com', $3)
		`, propID, ownerPhone, invCode); err != nil {
			t.Fatalf("seed property: %v", err)
		}
		t.Cleanup(func() {
			bg := context.Background()
			_, _ = pool.Exec(bg, `DELETE FROM ledger_control_overrides WHERE property_id = $1`, propID)
			_, _ = pool.Exec(bg, `DELETE FROM period_tie_outs WHERE property_id = $1`, propID)
			_, _ = pool.Exec(bg, `DELETE FROM users WHERE property_id = $1`, propID)
			_, _ = pool.Exec(bg, `DELETE FROM properties WHERE id = $1`, propID)
		})

		if _, err := pool.Exec(ctx, `
			INSERT INTO period_tie_outs (id, property_id, period_month, status, closed_at)
			VALUES ($1, $2, '2026-07', 'closed', NOW())
		`, uuid.New(), propID); err != nil {
			t.Fatalf("seed closed tie-out: %v", err)
		}

		// Legitimate ReopenTieOut (INSERT into ledger_control_overrides via pgapp_maint) must still succeed!
		finRepo := NewFinanceRepo(pool).WithMaintPool(pool)
		if err := finRepo.ReopenTieOut(ctx, propID, "2026-07", "owner:"+ownerID.String(), "migration 194 verification"); err != nil {
			t.Fatalf("legitimate ReopenTieOut failed after Migration 194: %v", err)
		}

		// Every role must be denied UPDATE and DELETE on both immutable audit tables.
		for _, role := range []string{DBRoleApp, DBRoleWorker, DBRolePlatformOps, DBRoleMaint} {
			for _, tbl := range tables {
				for _, op := range []struct {
					name string
					sql  string
				}{
					{"UPDATE", fmt.Sprintf("UPDATE %s SET property_id = property_id WHERE false", tbl)},
					{"DELETE", fmt.Sprintf("DELETE FROM %s WHERE false", tbl)},
				} {
					tx, err := pool.Begin(ctx)
					if err != nil {
						t.Fatalf("begin tx: %v", err)
					}
					if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL ROLE %s", role)); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
					}
					_, execErr := tx.Exec(ctx, op.sql)
					_ = tx.Rollback(ctx)
					var pgErr *pgconn.PgError
					if execErr == nil || !errors.As(execErr, &pgErr) || pgErr.Code != "42501" {
						t.Fatalf("expected SQLSTATE 42501 for %s %s on %s, got %v", role, op.name, tbl, execErr)
					}
				}
			}
		}
	})
}
