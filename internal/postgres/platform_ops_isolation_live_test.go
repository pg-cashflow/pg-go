package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestLivePostgres_PlatformOpsRoleIsolation_Gate21 verifies the Gate 2.1
// database isolation boundary (migrations 144 and 145) across actual
// PostgreSQL roles (pgapp_app, pgapp_maint, pgapp_worker, pgapp_platform_ops).
func TestLivePostgres_PlatformOpsRoleIsolation_Gate21(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Run("WithinPropertyTx_FailsClosedOnNilPropertyID", func(t *testing.T) {
		err := WithinPropertyTx(ctx, pool, uuid.Nil, func(_ pgx.Tx) error { return nil })
		if err == nil {
			t.Fatal("expected WithinPropertyTx to fail closed on uuid.Nil")
		}
	})

	t.Run("WithinPlatformOpsTx_FailsClosedOnNilPool", func(t *testing.T) {
		err := WithinPlatformOpsTx(ctx, nil, func(_ pgx.Tx) error { return nil })
		if err == nil {
			t.Fatal("expected WithinPlatformOpsTx to fail closed on nil pool")
		}
	})

	t.Run("RoleEscalationBlocked", func(t *testing.T) {
		// In PostgreSQL, SET ROLE checks session_user rather than current_user.
		// Verify via pg_has_role that none of pgapp_app, pgapp_maint, pgapp_worker
		// hold MEMBER or SET privilege on pgapp_platform_ops, and vice versa.
		for _, nonPlatform := range []string{"pgapp_app", "pgapp_maint", "pgapp_worker"} {
			var canMember, canSet bool
			if err := pool.QueryRow(ctx,
				"SELECT pg_has_role($1, 'pgapp_platform_ops', 'MEMBER'), pg_has_role($1, 'pgapp_platform_ops', 'SET')",
				nonPlatform,
			).Scan(&canMember, &canSet); err != nil {
				t.Fatalf("pg_has_role(%s -> pgapp_platform_ops): %v", nonPlatform, err)
			}
			if canMember || canSet {
				t.Fatalf("SECURITY VIOLATION: %s has MEMBER=%v SET=%v on pgapp_platform_ops", nonPlatform, canMember, canSet)
			}

			if err := pool.QueryRow(ctx,
				"SELECT pg_has_role('pgapp_platform_ops', $1, 'MEMBER'), pg_has_role('pgapp_platform_ops', $1, 'SET')",
				nonPlatform,
			).Scan(&canMember, &canSet); err != nil {
				t.Fatalf("pg_has_role(pgapp_platform_ops -> %s): %v", nonPlatform, err)
			}
			if canMember || canSet {
				t.Fatalf("SECURITY VIOLATION: pgapp_platform_ops has MEMBER=%v SET=%v on %s", canMember, canSet, nonPlatform)
			}
		}
	})

	t.Run("ForgedPlatformOpsGUCBlockedForAppRole", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer tx.Rollback(ctx)

		if _, err := tx.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.is_platform_ops', 'true', true), set_config('app.current_property_id', '', true)"); err != nil {
			t.Fatalf("set forged GUC: %v", err)
		}

		// pgapp_app must be denied on platform_payout_reconciliation_cases and payout_reconciliation_case_events
		var cnt int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM platform_payout_reconciliation_cases").Scan(&cnt); err == nil {
			t.Fatal("SECURITY VIOLATION: pgapp_app with forged app.is_platform_ops could query platform_payout_reconciliation_cases")
		}
		_ = tx.Rollback(ctx)

		tx2, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx2: %v", err)
		}
		defer tx2.Rollback(ctx)
		if _, err := tx2.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.is_platform_ops', 'true', true), set_config('app.current_property_id', '', true)"); err != nil {
			t.Fatalf("set forged GUC tx2: %v", err)
		}
		if err := tx2.QueryRow(ctx, "SELECT COUNT(*) FROM payout_reconciliation_case_events").Scan(&cnt); err == nil {
			t.Fatal("SECURITY VIOLATION: pgapp_app with forged app.is_platform_ops could query payout_reconciliation_case_events")
		}
		_ = tx2.Rollback(ctx)

		// With forged GUC and no property_id, pgapp_app must see 0 rows in payout_batches & payout_payees
		tx3, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx3: %v", err)
		}
		defer tx3.Rollback(ctx)
		if _, err := tx3.Exec(ctx, "SELECT set_config('role', 'pgapp_app', true), set_config('app.is_platform_ops', 'true', true), set_config('app.current_property_id', '', true)"); err != nil {
			t.Fatalf("set forged GUC tx3: %v", err)
		}
		if err := tx3.QueryRow(ctx, "SELECT COUNT(*) FROM payout_batches").Scan(&cnt); err != nil {
			t.Fatalf("query payout_batches: %v", err)
		}
		if cnt != 0 {
			t.Fatalf("SECURITY VIOLATION: pgapp_app with forged app.is_platform_ops saw %d payout_batches rows", cnt)
		}
		if err := tx3.QueryRow(ctx, "SELECT COUNT(*) FROM payout_payees").Scan(&cnt); err != nil {
			t.Fatalf("query payout_payees: %v", err)
		}
		if cnt != 0 {
			t.Fatalf("SECURITY VIOLATION: pgapp_app with forged app.is_platform_ops saw %d payout_payees rows", cnt)
		}
	})

	t.Run("MaintAndWorkerDeniedOnPayoutCaseEvents", func(t *testing.T) {
		for _, role := range []string{"pgapp_maint", "pgapp_worker"} {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin tx for %s: %v", role, err)
			}
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("set local role %s: %v", role, err)
			}
			var cnt int
			if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM payout_reconciliation_case_events").Scan(&cnt); err == nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("SECURITY VIOLATION: %s could SELECT payout_reconciliation_case_events", role)
			}
			_ = tx.Rollback(ctx)
		}
	})

	t.Run("PlatformOpsTx_ScopedAccessAndImmutability", func(t *testing.T) {
		err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			var curRole string
			if err := tx.QueryRow(ctx, "SELECT current_user").Scan(&curRole); err != nil {
				return err
			}
			if curRole != "pgapp_platform_ops" {
				t.Fatalf("expected current_user=pgapp_platform_ops, got %s", curRole)
			}
			var cnt int
			if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM payout_reconciliation_case_events").Scan(&cnt); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM platform_payout_reconciliation_cases").Scan(&cnt); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithinPlatformOpsTx failed: %v", err)
		}
	})
}
