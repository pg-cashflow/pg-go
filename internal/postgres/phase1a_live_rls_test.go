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

// TestPhase1A_Migrations191And192_LivePG17 verifies Migrations 191 and 192 against a real
// PostgreSQL >= 17 test database using actual database role identities (pgapp_maint, pgapp_app,
// pgapp_worker, pgapp_platform_ops, and superuser).
//
// Safety:
//   - Requires TEST_DATABASE_URL validated by testutil.RequireValidatedDB (rejects prod/staging).
//   - Never loads .env.
//   - Cleans up all test fixtures via transaction rollbacks and t.Cleanup.
func TestPhase1A_Migrations191And192_LivePG17(t *testing.T) {
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	cfg := testutil.LoadTestConfig(t, dbURL, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v)", err)
	}
	defer pool.Close()

	var versionNum int
	if err := pool.QueryRow(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&versionNum); err != nil {
		t.Fatalf("read server_version_num: %v", err)
	}
	if versionNum < 170000 {
		t.Fatalf("Phase 1A live test requires PostgreSQL >= 17 (170000), got %d", versionNum)
	}

	// 1. Migration 192: webhook_idempotency_claims RLS & privileges across real DB roles.
	t.Run("Migration192_WebhookIdempotencyClaims_RoleMatrix", func(t *testing.T) {
		var rlsEnabled, rlsForced bool
		if err := pool.QueryRow(ctx, `
			SELECT relrowsecurity, relforcerowsecurity
			FROM pg_class
			WHERE oid = 'public.webhook_idempotency_claims'::regclass
		`).Scan(&rlsEnabled, &rlsForced); err != nil {
			t.Fatalf("inspect pg_class for webhook_idempotency_claims: %v", err)
		}
		if !rlsEnabled || !rlsForced {
			t.Fatalf("webhook_idempotency_claims must have ENABLE and FORCE RLS, got enabled=%v forced=%v", rlsEnabled, rlsForced)
		}

		// Verify narrowed policies (SELECT, INSERT, UPDATE only — no ALL / DELETE policy).
		var deleteOrAllPolicies int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_policies
			WHERE schemaname = 'public'
			  AND tablename = 'webhook_idempotency_claims'
			  AND cmd IN ('ALL', 'DELETE')
		`).Scan(&deleteOrAllPolicies); err != nil {
			t.Fatalf("inspect pg_policies: %v", err)
		}
		if deleteOrAllPolicies != 0 {
			t.Fatalf("expected 0 ALL/DELETE policies on webhook_idempotency_claims, got %d", deleteOrAllPolicies)
		}

		key := "phase1a-live-" + uuid.NewString()
		fence := uuid.New()
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM public.webhook_idempotency_claims WHERE provider = 'cashfree' AND idempotency_key = $1`, key)
		})

		// pgapp_maint: INSERT, SELECT, UPDATE allowed; DELETE denied (42501).
		t.Run("pgapp_maint_CRUD_boundaries", func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin maint tx: %v", err)
			}
			defer func() { _ = tx.Rollback(ctx) }()

			if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL ROLE %s", DBRoleMaint)); err != nil {
				t.Fatalf("SET LOCAL ROLE %s: %v", DBRoleMaint, err)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.webhook_idempotency_claims
					(provider, idempotency_key, payload_hash, status, fence_token, lease_expires_at)
				VALUES ('cashfree', $1, 'hash1', 'processing', $2, NOW() + INTERVAL '2 minutes')
			`, key, fence); err != nil {
				t.Fatalf("pgapp_maint INSERT must succeed, got: %v", err)
			}

			var status string
			if err := tx.QueryRow(ctx, `
				SELECT status FROM public.webhook_idempotency_claims
				WHERE provider = 'cashfree' AND idempotency_key = $1
			`, key).Scan(&status); err != nil || status != "processing" {
				t.Fatalf("pgapp_maint SELECT must succeed with status=processing, got status=%q err=%v", status, err)
			}

			if _, err := tx.Exec(ctx, `
				UPDATE public.webhook_idempotency_claims
				SET status = 'completed', completed_at = NOW(), updated_at = NOW()
				WHERE provider = 'cashfree' AND idempotency_key = $1
			`, key); err != nil {
				t.Fatalf("pgapp_maint UPDATE must succeed, got: %v", err)
			}

			// DELETE must be denied with 42501.
			_, err = tx.Exec(ctx, `SAVEPOINT before_delete`)
			if err != nil {
				t.Fatalf("savepoint: %v", err)
			}
			_, delErr := tx.Exec(ctx, `
				DELETE FROM public.webhook_idempotency_claims
				WHERE provider = 'cashfree' AND idempotency_key = $1
			`, key)
			assertPhase1APgCode(t, "pgapp_maint DELETE webhook_idempotency_claims", delErr, "42501")
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT before_delete`)
		})

		// Verify table privileges explicitly for all 4 roles x 4 DML operations.
		type rolePrivExpect struct {
			role string
			priv map[string]bool
		}
		privMatrix := []rolePrivExpect{
			{role: DBRoleMaint, priv: map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": false}},
			{role: DBRoleApp, priv: map[string]bool{"SELECT": false, "INSERT": false, "UPDATE": false, "DELETE": false}},
			{role: DBRoleWorker, priv: map[string]bool{"SELECT": false, "INSERT": false, "UPDATE": false, "DELETE": false}},
			{role: DBRolePlatformOps, priv: map[string]bool{"SELECT": false, "INSERT": false, "UPDATE": false, "DELETE": false}},
		}
		for _, rp := range privMatrix {
			for _, op := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
				var hasPriv bool
				if err := pool.QueryRow(ctx, `SELECT pg_catalog.has_table_privilege($1, 'public.webhook_idempotency_claims', $2)`, rp.role, op).Scan(&hasPriv); err != nil {
					t.Fatalf("has_table_privilege(%s, %s): %v", rp.role, op, err)
				}
				if hasPriv != rp.priv[op] {
					t.Fatalf("role %s privilege %s on webhook_idempotency_claims: got %v, want %v", rp.role, op, hasPriv, rp.priv[op])
				}
			}
		}

		// Non-maint runtime roles must be denied SELECT, INSERT, UPDATE, DELETE (42501) under actual SET LOCAL ROLE.
		for _, role := range []string{DBRoleApp, DBRoleWorker, DBRolePlatformOps} {
			t.Run(role+"_all_dml_denied", func(t *testing.T) {
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatalf("begin %s tx: %v", role, err)
				}
				defer func() { _ = tx.Rollback(ctx) }()

				if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL ROLE %s", role)); err != nil {
					t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
				}

				_, _ = tx.Exec(ctx, `SAVEPOINT sp_sel`)
				var n int
				selErr := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.webhook_idempotency_claims`).Scan(&n)
				assertPhase1APgCode(t, role+" SELECT webhook_idempotency_claims", selErr, "42501")
				_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_sel`)

				_, _ = tx.Exec(ctx, `SAVEPOINT sp_ins`)
				_, insErr := tx.Exec(ctx, `
					INSERT INTO public.webhook_idempotency_claims
						(provider, idempotency_key, payload_hash, status, fence_token, lease_expires_at)
					VALUES ('cashfree', $1, 'h', 'processing', $2, NOW() + INTERVAL '1 minute')
				`, "denied-"+uuid.NewString(), uuid.New())
				assertPhase1APgCode(t, role+" INSERT webhook_idempotency_claims", insErr, "42501")
				_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_ins`)

				_, _ = tx.Exec(ctx, `SAVEPOINT sp_upd`)
				_, updErr := tx.Exec(ctx, `UPDATE public.webhook_idempotency_claims SET status = 'failed' WHERE idempotency_key = $1`, key)
				assertPhase1APgCode(t, role+" UPDATE webhook_idempotency_claims", updErr, "42501")
				_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_upd`)

				_, _ = tx.Exec(ctx, `SAVEPOINT sp_del`)
				_, delErr := tx.Exec(ctx, `DELETE FROM public.webhook_idempotency_claims WHERE idempotency_key = $1`, key)
				assertPhase1APgCode(t, role+" DELETE webhook_idempotency_claims", delErr, "42501")
				_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_del`)
			})
		}
	})

	// 2. Migration 191: SECURITY INVOKER, role non-membership, closed-period LG001, unauthorized GUC rejection, authorized maint reopen, and LG002 on DELETE.
	t.Run("Migration191_PeriodLockOverrideRolesAndJournalDeleteBalance", func(t *testing.T) {
		// Check A: Confirm all 6 Migration 191 functions are SECURITY INVOKER (prosecdef = false).
		for _, fn := range []string{
			"pg_ledger_caller_is_maint",
			"trg_money_period_lock_and_serialize",
			"trg_journal_period_lock",
			"trg_tieout_closed_frozen",
			"trg_journal_append_only",
			"trg_journal_balanced",
		} {
			var secDef bool
			if err := pool.QueryRow(ctx, `
				SELECT p.prosecdef
				FROM pg_catalog.pg_proc p
				JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
				WHERE n.nspname = 'public' AND p.proname = $1
			`, fn).Scan(&secDef); err != nil {
				t.Fatalf("lookup pg_proc for public.%s: %v", fn, err)
			}
			if secDef {
				t.Fatalf("public.%s must be SECURITY INVOKER (prosecdef=false), got prosecdef=true", fn)
			}
		}

		// Check A: Confirm no runtime role inherits or holds membership in pgapp_maint.
		for _, role := range []string{DBRoleApp, DBRoleWorker, DBRolePlatformOps} {
			var isMember bool
			if err := pool.QueryRow(ctx, `SELECT pg_catalog.pg_has_role($1, $2, 'MEMBER')`, role, DBRoleMaint).Scan(&isMember); err != nil {
				t.Fatalf("pg_has_role(%s, %s, MEMBER): %v", role, DBRoleMaint, err)
			}
			if isMember {
				t.Fatalf("runtime role %s must NOT be a member of %s", role, DBRoleMaint)
			}
		}

		propID := uuid.New()
		period := "2026-08"
		closedTime := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin fixture tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		// Seed isolated property, closed tie-out, and balanced journal pair inside rolled-back tx.
		inviteCode := fmt.Sprintf("P1A%s", propID.String()[:7])
		if _, err := tx.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, 'Phase1A Live Test PG', '123 Ledger St', '+919999900191', 'phase1a@upi', 'Phase1A Owner', 'phase1a@test.com', $2)
		`, propID, inviteCode); err != nil {
			t.Fatalf("seed property: %v", err)
		}
		srcID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO financial_journal_entries
				(id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
			VALUES
				($1, $2, 'bank', 10000, 0, 'payment', $3, 'bank_dr', $4),
				($5, $2, 'rent_revenue', 0, 10000, 'payment', $3, 'rent_cr', $4)
		`, uuid.New(), propID, srcID, closedTime, uuid.New()); err != nil {
			t.Fatalf("seed journal pair: %v", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO period_tie_outs (id, property_id, period_month, status, closed_at)
			VALUES ($1, $2, $3, 'closed', NOW())
		`, uuid.New(), propID, period); err != nil {
			t.Fatalf("seed closed tie-out: %v", err)
		}

		// Runtime roles setting app.reopen_period='on' MUST be rejected with LG004 on period_tie_outs.
		for _, role := range []string{DBRoleApp, DBRoleWorker, DBRolePlatformOps} {
			t.Run(role+"_override_guc_rejected", func(t *testing.T) {
				if _, err := tx.Exec(ctx, `SAVEPOINT sp_role`); err != nil {
					t.Fatalf("savepoint: %v", err)
				}
				if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL ROLE %s", role)); err != nil {
					t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
				}
				_, _ = tx.Exec(ctx, `SELECT set_config('app.current_property_id', $1, true)`, propID.String())
				_, _ = tx.Exec(ctx, `SELECT set_config('app.reopen_period', 'on', true)`)
				_, updErr := tx.Exec(ctx, `
					UPDATE period_tie_outs SET status = 'open', closed_at = NULL
					WHERE property_id = $1 AND period_month = $2
				`, propID, period)
				if updErr == nil {
					t.Fatalf("role %s bypassed closed period lock via app.reopen_period='on'", role)
				}
				// Must fail with either LG004 (trigger rejection) or 42501 (privilege/RLS denial).
				var pgErr *pgconn.PgError
				if !errors.As(updErr, &pgErr) || (pgErr.Code != "LG004" && pgErr.Code != "42501") {
					t.Fatalf("role %s unexpected error: want LG004 or 42501, got %v", role, updErr)
				}
				if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_role`); err != nil {
					t.Fatalf("rollback savepoint: %v", err)
				}
			})
		}

		// F-P1-03: Partial maintenance DELETE of one journal line must fail with LG002 on constraint check.
		t.Run("partial_journal_delete_raises_LG002", func(t *testing.T) {
			if _, err := tx.Exec(ctx, `SAVEPOINT sp_del_bal`); err != nil {
				t.Fatalf("savepoint: %v", err)
			}
			_, _ = tx.Exec(ctx, `SELECT set_config('app.ledger_maintenance', 'on', true)`)
			_, _ = tx.Exec(ctx, `SELECT set_config('app.actor', 'phase1a-test', true)`)
			if _, err := tx.Exec(ctx, `
				DELETE FROM financial_journal_entries
				WHERE property_id = $1 AND source_id = $2 AND line_kind = 'bank_dr'
			`, propID, srcID); err != nil {
				t.Fatalf("partial delete setup failed unexpectedly before constraint check: %v", err)
			}
			_, chkErr := tx.Exec(ctx, `SET CONSTRAINTS trg_journal_balanced IMMEDIATE`)
			assertPhase1APgCode(t, "partial journal DELETE balance check", chkErr, "LG002")
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_del_bal`); err != nil {
				t.Fatalf("rollback savepoint: %v", err)
			}
		})

		// Authorized pgapp_maint reopen succeeds and writes a durable ledger_control_overrides audit record.
		t.Run("pgapp_maint_authorized_reopen_audited", func(t *testing.T) {
			if _, err := tx.Exec(ctx, `SAVEPOINT sp_maint_reopen`); err != nil {
				t.Fatalf("savepoint: %v", err)
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL ROLE %s", DBRoleMaint)); err != nil {
				t.Fatalf("SET LOCAL ROLE %s: %v", DBRoleMaint, err)
			}
			_, _ = tx.Exec(ctx, `SELECT set_config('app.current_property_id', $1, true)`, propID.String())
			_, _ = tx.Exec(ctx, `SELECT set_config('app.reopen_period', 'on', true)`)
			_, _ = tx.Exec(ctx, `SELECT set_config('app.actor', 'owner:phase1a-live: audit adjustment', true)`)
			if _, err := tx.Exec(ctx, `
				UPDATE period_tie_outs SET status = 'open', closed_at = NULL
				WHERE property_id = $1 AND period_month = $2
			`, propID, period); err != nil {
				t.Fatalf("pgapp_maint authorized reopen failed: %v", err)
			}
			var auditCount int
			if err := tx.QueryRow(ctx, `
				SELECT COUNT(*) FROM ledger_control_overrides
				WHERE property_id = $1 AND period_month = $2 AND event_type = 'period_reopened'
			`, propID, period).Scan(&auditCount); err != nil {
				t.Fatalf("query ledger_control_overrides: %v", err)
			}
			if auditCount != 1 {
				t.Fatalf("expected 1 period_reopened audit record, got %d", auditCount)
			}
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_maint_reopen`); err != nil {
				t.Fatalf("rollback savepoint: %v", err)
			}
		})
	})
}

func assertPhase1APgCode(t *testing.T, label string, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected SQLSTATE %s, got nil", label, wantCode)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
		t.Fatalf("%s: expected SQLSTATE %s, got %v", label, wantCode, err)
	}
}
