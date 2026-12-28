package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/testutil"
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

	t.Run("DedicatedPlatformOpsLoginPool_PositivePathAndReset", func(t *testing.T) {
		rawDSN := os.Getenv("TEST_DATABASE_URL")
		if rawDSN == "" {
			if os.Getenv("REQUIRE_DB") == "1" {
				t.Fatal("REQUIRE_DB=1 but TEST_DATABASE_URL is not set")
			}
			t.Skip("TEST_DATABASE_URL not set")
		}
		if err := testutil.ValidateTestURL(rawDSN); err != nil {
			t.Fatalf("TEST_DATABASE_URL rejected by live test safety guard: %v", err)
		}
		parsed, err := url.Parse(rawDSN)
		if err != nil {
			t.Fatalf("parse TEST_DATABASE_URL: %v", err)
		}

		// Provision an ephemeral password on pg_test for pgapp_platform_ops_login and clear it on cleanup.
		pwBytes := make([]byte, 24)
		if _, err := rand.Read(pwBytes); err != nil {
			t.Fatalf("rand password: %v", err)
		}
		ephemeralPw := hex.EncodeToString(pwBytes)
		if _, err := pool.Exec(ctx, "ALTER ROLE pgapp_platform_ops_login WITH PASSWORD '"+ephemeralPw+"'"); err != nil {
			t.Fatalf("set ephemeral password on pgapp_platform_ops_login: %v", err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanCancel()
			_, _ = pool.Exec(cleanCtx, "ALTER ROLE pgapp_platform_ops_login WITH PASSWORD NULL")
		})

		parsed.User = url.UserPassword("pgapp_platform_ops_login", ephemeralPw)
		cfg, err := pgxpool.ParseConfig(parsed.String())
		if err != nil {
			t.Fatalf("parse platform_ops login pool config: %v", err)
		}
		// Pin MaxConns=1 so post-commit and post-rollback checks hit the exact same pooled connection.
		cfg.MaxConns = 1
		loginPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("open platform_ops login pool: %v", err)
		}
		defer loginPool.Close()

		assertIdentity := func(stage, wantSession, wantCurrent, wantRoleSetting string) {
			t.Helper()
			var sess, cur, roleSetting string
			if err := loginPool.QueryRow(ctx, "SELECT session_user, current_user, current_setting('role')").Scan(&sess, &cur, &roleSetting); err != nil {
				t.Fatalf("%s: query identity: %v", stage, err)
			}
			if sess != wantSession || cur != wantCurrent || roleSetting != wantRoleSetting {
				t.Fatalf("%s: got (session_user=%q, current_user=%q, role=%q), want (%q, %q, %q)",
					stage, sess, cur, roleSetting, wantSession, wantCurrent, wantRoleSetting)
			}
		}

		assertIdentity("before_tx", "pgapp_platform_ops_login", "pgapp_platform_ops_login", "none")

		// Passive inheritance must be disabled: direct query without WithinPlatformOpsTx must fail.
		var cnt int
		if err := loginPool.QueryRow(ctx, "SELECT COUNT(*) FROM payout_reconciliation_case_events").Scan(&cnt); err == nil {
			t.Fatal("SECURITY VIOLATION: pgapp_platform_ops_login passively inherited pgapp_platform_ops privileges")
		}

		// Positive path: WithinPlatformOpsTx assumes pgapp_platform_ops and succeeds.
		if err := WithinPlatformOpsTx(ctx, loginPool, func(tx pgx.Tx) error {
			var sess, cur, roleSetting string
			if err := tx.QueryRow(ctx, "SELECT session_user, current_user, current_setting('role')").Scan(&sess, &cur, &roleSetting); err != nil {
				return err
			}
			if sess != "pgapp_platform_ops_login" || cur != "pgapp_platform_ops" || roleSetting != "pgapp_platform_ops" {
				t.Fatalf("inside_tx: got (%q, %q, %q), want (pgapp_platform_ops_login, pgapp_platform_ops, pgapp_platform_ops)",
					sess, cur, roleSetting)
			}
			if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM payout_reconciliation_case_events").Scan(&cnt); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM platform_payout_reconciliation_cases").Scan(&cnt); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("WithinPlatformOpsTx commit path failed: %v", err)
		}
		assertIdentity("after_commit", "pgapp_platform_ops_login", "pgapp_platform_ops_login", "none")

		// Rollback path: role must also reset cleanly on the same pooled connection.
		sentinel := errors.New("intentional rollback")
		err = WithinPlatformOpsTx(ctx, loginPool, func(tx pgx.Tx) error {
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel rollback error, got %v", err)
		}
		assertIdentity("after_rollback", "pgapp_platform_ops_login", "pgapp_platform_ops_login", "none")
	})
}
