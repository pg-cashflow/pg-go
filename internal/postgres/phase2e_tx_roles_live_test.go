package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestLivePhase2E_TxHelpersAndMetadataIntegrity verifies real PostgreSQL 17 SET LOCAL ROLE,
// current_user, five-GUC deterministic clearing across pool reuse, and spoofed context metadata
// rejection against an isolated pg_test database.
//
// Requires TEST_DATABASE_URL (never falls back to DATABASE_URL).
func TestLivePhase2E_TxHelpersAndMetadataIntegrity(t *testing.T) {
	dsn := testutil.RequireDB(t)
	ctx := context.Background()
	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test pool: %v", err)
	}
	defer pool.Close()

	t.Run("WithinTx establishes pgapp_app and populates all 5 GUCs", func(t *testing.T) {
		uid := uuid.New()
		pid := uuid.New()
		tid := uuid.New()
		scoped := requestscope.WithRole(
			requestscope.WithTenantID(
				requestscope.WithPropertyID(
					requestscope.WithUserID(ctx, uid),
					pid,
				),
				tid,
			),
			"tenant",
		)
		err := WithinTx(scoped, pool, func(tx pgx.Tx) error {
			var curRole, gUser, gProp, gTenant, gRole string
			if err := tx.QueryRow(ctx, `
				SELECT current_user,
				       COALESCE(current_setting('app.current_user_id', true), ''),
				       COALESCE(current_setting('app.current_property_id', true), ''),
				       COALESCE(current_setting('app.current_tenant_id', true), ''),
				       COALESCE(current_setting('app.current_role', true), '')
			`).Scan(&curRole, &gUser, &gProp, &gTenant, &gRole); err != nil {
				return err
			}
			if curRole != DBRoleApp {
				t.Fatalf("expected current_user=%q, got %q", DBRoleApp, curRole)
			}
			if gUser != uid.String() || gProp != pid.String() || gTenant != tid.String() || gRole != "tenant" {
				t.Fatalf("unexpected GUCs: user=%q prop=%q tenant=%q role=%q", gUser, gProp, gTenant, gRole)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithinTx failed: %v", err)
		}
	})

	t.Run("WithinPropertyTx clears user/tenant/appRole and sets property_id", func(t *testing.T) {
		pid := uuid.New()
		dirtyCtx := requestscope.WithRole(requestscope.WithTenantID(ctx, uuid.New()), "tenant")
		err := WithinPropertyTx(dirtyCtx, pool, pid, func(tx pgx.Tx) error {
			var curRole, gUser, gProp, gTenant, gRole string
			if err := tx.QueryRow(ctx, `
				SELECT current_user,
				       COALESCE(current_setting('app.current_user_id', true), ''),
				       COALESCE(current_setting('app.current_property_id', true), ''),
				       COALESCE(current_setting('app.current_tenant_id', true), ''),
				       COALESCE(current_setting('app.current_role', true), '')
			`).Scan(&curRole, &gUser, &gProp, &gTenant, &gRole); err != nil {
				return err
			}
			if curRole != DBRoleApp || gProp != pid.String() || gUser != "" || gTenant != "" || gRole != "" {
				t.Fatalf("stale GUC or wrong role: cur=%q user=%q prop=%q tenant=%q role=%q", curRole, gUser, gProp, gTenant, gRole)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithinPropertyTx failed: %v", err)
		}
	})

	t.Run("WithinPlatformOpsTx enforces pgapp_platform_ops and clears app GUCs", func(t *testing.T) {
		err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			var curRole, gProp string
			if err := tx.QueryRow(ctx, `
				SELECT current_user, COALESCE(current_setting('app.current_property_id', true), '')
			`).Scan(&curRole, &gProp); err != nil {
				return err
			}
			if curRole != DBRolePlatformOps || gProp != "" {
				t.Fatalf("unexpected platform_ops state: cur=%q prop=%q", curRole, gProp)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithinPlatformOpsTx failed: %v", err)
		}
	})

	t.Run("WithinWorkerTx establishes pgapp_worker and clears all 4 app GUCs", func(t *testing.T) {
		dirtyCtx := requestscope.WithRole(requestscope.WithTenantID(requestscope.WithPropertyID(ctx, uuid.New()), uuid.New()), "tenant")
		err := WithinWorkerTx(dirtyCtx, pool, "phase2e_worker_check", func(tx pgx.Tx) error {
			var curRole, gUser, gProp, gTenant, gRole string
			if err := tx.QueryRow(ctx, `
				SELECT current_user,
				       COALESCE(current_setting('app.current_user_id', true), ''),
				       COALESCE(current_setting('app.current_property_id', true), ''),
				       COALESCE(current_setting('app.current_tenant_id', true), ''),
				       COALESCE(current_setting('app.current_role', true), '')
			`).Scan(&curRole, &gUser, &gProp, &gTenant, &gRole); err != nil {
				return err
			}
			if curRole != DBRoleWorker || gUser != "" || gProp != "" || gTenant != "" || gRole != "" {
				t.Fatalf("unexpected worker state: cur=%q user=%q prop=%q tenant=%q role=%q", curRole, gUser, gProp, gTenant, gRole)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithinWorkerTx failed: %v", err)
		}
	})

	t.Run("WithinMaintTx establishes pgapp_maint and clears all 4 app GUCs", func(t *testing.T) {
		dirtyCtx := requestscope.WithRole(requestscope.WithTenantID(requestscope.WithPropertyID(ctx, uuid.New()), uuid.New()), "owner")
		err := WithinMaintTx(dirtyCtx, pool, "phase2e_maint_check", func(tx pgx.Tx) error {
			var curRole, gUser, gProp, gTenant, gRole string
			if err := tx.QueryRow(ctx, `
				SELECT current_user,
				       COALESCE(current_setting('app.current_user_id', true), ''),
				       COALESCE(current_setting('app.current_property_id', true), ''),
				       COALESCE(current_setting('app.current_tenant_id', true), ''),
				       COALESCE(current_setting('app.current_role', true), '')
			`).Scan(&curRole, &gUser, &gProp, &gTenant, &gRole); err != nil {
				return err
			}
			if curRole != DBRoleMaint || gUser != "" || gProp != "" || gTenant != "" || gRole != "" {
				t.Fatalf("unexpected maint state: cur=%q user=%q prop=%q tenant=%q role=%q", curRole, gUser, gProp, gTenant, gRole)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithinMaintTx failed: %v", err)
		}
	})

	t.Run("platform_refund_repo role transitions enforce verified current_user and 5 GUCs", func(t *testing.T) {
		pid := uuid.New()
		err := WithinPlatformOpsTx(ctx, pool, func(tx pgx.Tx) error {
			if err := setStrictPropertyScopeTx(ctx, tx, pid); err != nil {
				return err
			}
			if err := verifyTxCurrentRole(ctx, tx, DBRoleApp, "platform_refund_inner_app"); err != nil {
				return err
			}
			if err := setPlatformOpsCommandScopeTx(ctx, tx); err != nil {
				return err
			}
			return verifyTxCurrentRole(ctx, tx, DBRolePlatformOps, "platform_refund_restore_ops")
		})
		if err != nil {
			t.Fatalf("platform_refund role transition check failed: %v", err)
		}
	})

	t.Run("spoofed ContextWithTxRole cannot mask real PostgreSQL current_user", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		var actualRole string
		if err := tx.QueryRow(ctx, "SELECT current_user").Scan(&actualRole); err != nil {
			t.Fatalf("query current_user: %v", err)
		}
		if actualRole == DBRoleApp {
			t.Skip("test pool login role is already pgapp_app; run with elevated pg_test pool to assert spoof rejection")
		}

		spoofedCtx := ContextWithTxRole(ContextWithTx(ctx, tx), DBRoleApp)
		called := false
		err = WithinTx(spoofedCtx, pool, func(pgx.Tx) error {
			called = true
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "role verification failed") {
			t.Fatalf("expected live role verification failure for spoofed metadata, got: %v", err)
		}
		if called {
			t.Fatal("callback must NOT run when real PostgreSQL current_user mismatches spoofed tag")
		}
	})
}
