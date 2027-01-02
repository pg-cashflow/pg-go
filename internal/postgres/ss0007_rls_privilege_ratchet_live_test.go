package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func openSS0007LivePool(t *testing.T, timeout time.Duration) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v)", err)
		return nil
	}
	t.Cleanup(func() {
		pool.Close()
	})
	if err := testutil.ValidateLiveTestPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

func assertSS0007PgCode(t *testing.T, label string, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected SQLSTATE %s, got nil", label, wantCode)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
		t.Fatalf("%s: expected SQLSTATE %s, got %v", label, wantCode, err)
	}
}

func TestSS0007_JournalAndOutboxPolicyAndPrivilegeMatrix(t *testing.T) {
	pool := openSS0007LivePool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Run("rls_enabled_forced_and_command_specific_policies", func(t *testing.T) {
		for _, tbl := range []string{"financial_journal_entries", "outbox_events"} {
			var enabled, forced bool
			if err := pool.QueryRow(ctx, `
				SELECT c.relrowsecurity, c.relforcerowsecurity
				FROM pg_catalog.pg_class c
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'public' AND c.relname = $1
			`, tbl).Scan(&enabled, &forced); err != nil {
				t.Fatalf("inspect pg_class for public.%s: %v", tbl, err)
			}
			if !enabled || !forced {
				t.Fatalf("public.%s must have ENABLE and FORCE ROW LEVEL SECURITY (enabled=%v forced=%v)", tbl, enabled, forced)
			}
		}

		// Before-fix RED assertion on 6f8f7fe: financial_journal_entries must have zero
		// FOR ALL / FOR UPDATE / FOR DELETE policies (only command-specific SELECT & INSERT).
		rows, err := pool.Query(ctx, `
			SELECT policyname, cmd, roles::text[]
			FROM pg_catalog.pg_policies
			WHERE schemaname = 'public'
			  AND tablename = 'financial_journal_entries'
			ORDER BY policyname
		`)
		if err != nil {
			t.Fatalf("query pg_policies for financial_journal_entries: %v", err)
		}
		defer rows.Close()

		var policyCount int
		var badPolicies []string
		for rows.Next() {
			var name, cmd string
			var roles []string
			if err := rows.Scan(&name, &cmd, &roles); err != nil {
				t.Fatalf("scan pg_policies row: %v", err)
			}
			policyCount++
			if cmd == "ALL" || cmd == "UPDATE" || cmd == "DELETE" {
				badPolicies = append(badPolicies, fmt.Sprintf("%s(cmd=%s,roles=%v)", name, cmd, roles))
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate pg_policies: %v", err)
		}
		if policyCount == 0 {
			t.Fatal("expected command-specific RLS policies on public.financial_journal_entries, found 0")
		}
		if len(badPolicies) > 0 {
			t.Fatalf("public.financial_journal_entries retains forbidden ALL/UPDATE/DELETE policies: %v", badPolicies)
		}

		// outbox_events: pgapp_app must have zero ALL/UPDATE/DELETE policies.
		var outboxBadAppPolicies int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_catalog.pg_policies
			WHERE schemaname = 'public'
			  AND tablename = 'outbox_events'
			  AND 'pgapp_app' = ANY(roles)
			  AND cmd IN ('ALL', 'UPDATE', 'DELETE')
		`).Scan(&outboxBadAppPolicies); err != nil {
			t.Fatalf("query pg_policies for outbox_events: %v", err)
		}
		if outboxBadAppPolicies != 0 {
			t.Fatalf("expected 0 ALL/UPDATE/DELETE policies for pgapp_app on public.outbox_events, got %d", outboxBadAppPolicies)
		}
	})

	t.Run("privilege_matrix_all_5_principals", func(t *testing.T) {
		principals := []string{
			"public",
			postgres.DBRoleApp,
			postgres.DBRoleWorker,
			postgres.DBRoleMaint,
			postgres.DBRolePlatformOps,
		}
		tableOps := []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"}

		appendOnlyExpected := map[string]map[string]bool{
			"public":                   {"SELECT": false, "INSERT": false, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRolePlatformOps: {"SELECT": false, "INSERT": false, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRoleApp:         {"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRoleWorker:      {"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRoleMaint:       {"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
		}

		outboxExpected := map[string]map[string]bool{
			"public":                   {"SELECT": false, "INSERT": false, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRolePlatformOps: {"SELECT": false, "INSERT": false, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRoleApp:         {"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRoleWorker:      {"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": false, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
			postgres.DBRoleMaint:       {"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true, "TRUNCATE": false, "REFERENCES": false, "TRIGGER": false},
		}

		tableSpecs := []struct {
			table    string
			expected map[string]map[string]bool
		}{
			{table: "public.financial_journal_entries", expected: appendOnlyExpected},
			{table: "public.capital_transactions", expected: appendOnlyExpected},
			{table: "public.expense_payments", expected: appendOnlyExpected},
			{table: "public.payout_records", expected: appendOnlyExpected},
			{table: "public.payout_record_items", expected: appendOnlyExpected},
			{table: "public.outbox_events", expected: outboxExpected},
		}

		for _, spec := range tableSpecs {
			for _, role := range principals {
				for _, op := range tableOps {
					want := spec.expected[role][op]
					var got bool
					if err := pool.QueryRow(ctx, `SELECT pg_catalog.has_table_privilege($1, $2, $3)`, role, spec.table, op).Scan(&got); err != nil {
						t.Fatalf("has_table_privilege(%s, %s, %s): %v", role, spec.table, op, err)
					}
					if got != want {
						t.Errorf("has_table_privilege(%s, %s, %s) = %v, want %v", role, spec.table, op, got, want)
					}
				}
			}
		}

		seqExpected := map[string]map[string]bool{
			"public":                   {"USAGE": false, "SELECT": false, "UPDATE": false},
			postgres.DBRolePlatformOps: {"USAGE": false, "SELECT": false, "UPDATE": false},
			postgres.DBRoleApp:         {"USAGE": true, "SELECT": false, "UPDATE": false},
			postgres.DBRoleWorker:      {"USAGE": true, "SELECT": true, "UPDATE": true},
			postgres.DBRoleMaint:       {"USAGE": true, "SELECT": true, "UPDATE": true},
		}
		for _, role := range principals {
			for _, op := range []string{"USAGE", "SELECT", "UPDATE"} {
				want := seqExpected[role][op]
				var got bool
				if err := pool.QueryRow(ctx, `SELECT pg_catalog.has_sequence_privilege($1, 'public.outbox_events_id_seq', $2)`, role, op).Scan(&got); err != nil {
					t.Fatalf("has_sequence_privilege(%s, outbox_events_id_seq, %s): %v", role, op, err)
				}
				if got != want {
					t.Errorf("has_sequence_privilege(%s, public.outbox_events_id_seq, %s) = %v, want %v", role, op, got, want)
				}
			}
		}
	})

	t.Run("sql_role_probes_and_legitimate_operations", func(t *testing.T) {
		propA := uuid.New()
		propB := uuid.New()
		srcA := uuid.New()
		occurredAt := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin probe tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		// Seed isolated properties, balanced journal entry, and outbox row inside the rolled-back tx.
		for idx, pid := range []uuid.UUID{propA, propB} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
				VALUES ($1, $2, '1 SS0007 St', $3, 'ss0007@upi', 'SS0007 Owner', $4, $5)
			`, pid, fmt.Sprintf("SS0007 Prop %d", idx), fmt.Sprintf("+9198765%05d", idx+1), fmt.Sprintf("ss0007-%d@test.com", idx), fmt.Sprintf("SS7%d%s", idx, pid.String()[:4])); err != nil {
				t.Fatalf("seed property %d: %v", idx, err)
			}
		}

		journalDrID := uuid.New()
		journalCrID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO financial_journal_entries
				(id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
			VALUES
				($1, $2, 'bank', 10000, 0, 'payment', $3, 'bank_dr', $4),
				($5, $2, 'rent_revenue', 0, 10000, 'payment', $3, 'rent_cr', $4)
		`, journalDrID, propA, srcA, occurredAt, journalCrID); err != nil {
			t.Fatalf("seed financial_journal_entries: %v", err)
		}

		var seededOutboxID int64
		if err := tx.QueryRow(ctx, `
			INSERT INTO outbox_events (event_type, property_id, actor_role, payload)
			VALUES ('payment.disputed', $1, 'owner', '{}'::jsonb)
			RETURNING id
		`, propA).Scan(&seededOutboxID); err != nil {
			t.Fatalf("seed outbox_events: %v", err)
		}

		runInSavepoint := func(name string, fn func()) {
			t.Helper()
			if _, err := tx.Exec(ctx, "SAVEPOINT "+name); err != nil {
				t.Fatalf("SAVEPOINT %s: %v", name, err)
			}
			defer func() {
				if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+name); err != nil {
					t.Fatalf("ROLLBACK TO SAVEPOINT %s: %v", name, err)
				}
			}()
			fn()
		}

		setRoleAndProp := func(role string, propScope string, maint bool) {
			t.Helper()
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
				t.Fatalf("SET LOCAL ROLE %s: %v", role, err)
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", propScope); err != nil {
				t.Fatalf("set app.current_property_id: %v", err)
			}
			if maint {
				if _, err := tx.Exec(ctx, "SELECT set_config('app.ledger_maintenance', 'on', true)"); err != nil {
					t.Fatalf("set app.ledger_maintenance: %v", err)
				}
			}
		}

		// 1. pgapp_app on financial_journal_entries
		t.Run("pgapp_app_journal_boundaries_and_scoped_ops", func(t *testing.T) {
			runInSavepoint("sp_app_j_unscoped_sel", func() {
				setRoleAndProp(postgres.DBRoleApp, "", false)
				var cnt int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM financial_journal_entries WHERE property_id = $1`, propA).Scan(&cnt); err != nil {
					t.Fatalf("unscoped SELECT failed unexpectedly: %v", err)
				}
				if cnt != 0 {
					t.Fatalf("expected 0 rows on unscoped pgapp_app SELECT, got %d", cnt)
				}
			})

			runInSavepoint("sp_app_j_cross_sel", func() {
				setRoleAndProp(postgres.DBRoleApp, propB.String(), false)
				var cnt int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM financial_journal_entries WHERE property_id = $1`, propA).Scan(&cnt); err != nil {
					t.Fatalf("cross-property SELECT failed unexpectedly: %v", err)
				}
				if cnt != 0 {
					t.Fatalf("expected 0 rows on cross-property pgapp_app SELECT, got %d", cnt)
				}
			})

			runInSavepoint("sp_app_j_unscoped_ins", func() {
				setRoleAndProp(postgres.DBRoleApp, "", false)
				_, err := tx.Exec(ctx, `
					INSERT INTO financial_journal_entries
						(id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
					VALUES ($1, $2, 'bank', 5000, 0, 'payment', $3, 'bank_dr', $4)
				`, uuid.New(), propA, uuid.New(), occurredAt)
				assertSS0007PgCode(t, "pgapp_app unscoped INSERT journal", err, "42501")
			})

			runInSavepoint("sp_app_j_cross_ins", func() {
				setRoleAndProp(postgres.DBRoleApp, propB.String(), false)
				_, err := tx.Exec(ctx, `
					INSERT INTO financial_journal_entries
						(id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
					VALUES ($1, $2, 'bank', 5000, 0, 'payment', $3, 'bank_dr', $4)
				`, uuid.New(), propA, uuid.New(), occurredAt)
				assertSS0007PgCode(t, "pgapp_app cross-property INSERT journal", err, "42501")
			})

			runInSavepoint("sp_app_j_upd_denied", func() {
				setRoleAndProp(postgres.DBRoleApp, propA.String(), false)
				_, err := tx.Exec(ctx, `UPDATE financial_journal_entries SET line_kind = 'tampered' WHERE id = $1`, journalDrID)
				assertSS0007PgCode(t, "pgapp_app scoped UPDATE journal", err, "42501")
			})

			runInSavepoint("sp_app_j_del_denied", func() {
				setRoleAndProp(postgres.DBRoleApp, propA.String(), false)
				_, err := tx.Exec(ctx, `DELETE FROM financial_journal_entries WHERE id = $1`, journalDrID)
				assertSS0007PgCode(t, "pgapp_app scoped DELETE journal", err, "42501")
			})

			runInSavepoint("sp_app_j_scoped_ins_sel_ok", func() {
				setRoleAndProp(postgres.DBRoleApp, propA.String(), false)
				newSrc := uuid.New()
				if _, err := tx.Exec(ctx, `
					INSERT INTO financial_journal_entries
						(id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
					VALUES
						($1, $2, 'bank', 7500, 0, 'payment', $3, 'bank_dr', $4),
						($5, $2, 'rent_revenue', 0, 7500, 'payment', $3, 'rent_cr', $4)
				`, uuid.New(), propA, newSrc, occurredAt, uuid.New()); err != nil {
					t.Fatalf("pgapp_app scoped balanced INSERT failed: %v", err)
				}
				var cnt int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM financial_journal_entries WHERE property_id = $1 AND source_id = $2`, propA, newSrc).Scan(&cnt); err != nil {
					t.Fatalf("pgapp_app scoped SELECT failed: %v", err)
				}
				if cnt != 2 {
					t.Fatalf("expected 2 scoped journal rows, got %d", cnt)
				}
			})
		})

		// 2. pgapp_app on outbox_events
		t.Run("pgapp_app_outbox_boundaries_and_scoped_ops", func(t *testing.T) {
			runInSavepoint("sp_app_o_unscoped_sel", func() {
				setRoleAndProp(postgres.DBRoleApp, "", false)
				var cnt int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE id = $1`, seededOutboxID).Scan(&cnt); err != nil {
					t.Fatalf("unscoped outbox SELECT failed: %v", err)
				}
				if cnt != 0 {
					t.Fatalf("expected 0 rows on unscoped pgapp_app outbox SELECT, got %d", cnt)
				}
			})

			runInSavepoint("sp_app_o_cross_sel", func() {
				setRoleAndProp(postgres.DBRoleApp, propB.String(), false)
				var cnt int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE id = $1`, seededOutboxID).Scan(&cnt); err != nil {
					t.Fatalf("cross-property outbox SELECT failed: %v", err)
				}
				if cnt != 0 {
					t.Fatalf("expected 0 rows on cross-property pgapp_app outbox SELECT, got %d", cnt)
				}
			})

			runInSavepoint("sp_app_o_unscoped_ins", func() {
				setRoleAndProp(postgres.DBRoleApp, "", false)
				_, err := tx.Exec(ctx, `
					INSERT INTO outbox_events (event_type, property_id, actor_role, payload)
					VALUES ('payment.disputed', $1, 'owner', '{}'::jsonb)
				`, propA)
				assertSS0007PgCode(t, "pgapp_app unscoped INSERT outbox", err, "42501")
			})

			runInSavepoint("sp_app_o_cross_ins", func() {
				setRoleAndProp(postgres.DBRoleApp, propB.String(), false)
				_, err := tx.Exec(ctx, `
					INSERT INTO outbox_events (event_type, property_id, actor_role, payload)
					VALUES ('payment.disputed', $1, 'owner', '{}'::jsonb)
				`, propA)
				assertSS0007PgCode(t, "pgapp_app cross-property INSERT outbox", err, "42501")
			})

			runInSavepoint("sp_app_o_upd_denied", func() {
				setRoleAndProp(postgres.DBRoleApp, propA.String(), false)
				_, err := tx.Exec(ctx, `UPDATE outbox_events SET dispatched_at = NOW() WHERE id = $1`, seededOutboxID)
				assertSS0007PgCode(t, "pgapp_app scoped UPDATE outbox", err, "42501")
			})

			runInSavepoint("sp_app_o_del_denied", func() {
				setRoleAndProp(postgres.DBRoleApp, propA.String(), false)
				_, err := tx.Exec(ctx, `DELETE FROM outbox_events WHERE id = $1`, seededOutboxID)
				assertSS0007PgCode(t, "pgapp_app scoped DELETE outbox", err, "42501")
			})

			runInSavepoint("sp_app_o_scoped_ins_sel_ok", func() {
				setRoleAndProp(postgres.DBRoleApp, propA.String(), false)
				var insertedID int64
				if err := tx.QueryRow(ctx, `
					INSERT INTO outbox_events (event_type, property_id, actor_role, payload)
					VALUES ('payment.disputed', $1, 'owner', '{"ok":true}'::jsonb)
					RETURNING id
				`, propA).Scan(&insertedID); err != nil {
					t.Fatalf("pgapp_app scoped INSERT RETURNING id on outbox failed: %v", err)
				}
				if insertedID <= 0 {
					t.Fatalf("expected positive outbox id, got %d", insertedID)
				}
				var gotType string
				if err := tx.QueryRow(ctx, `SELECT event_type FROM outbox_events WHERE id = $1`, insertedID).Scan(&gotType); err != nil {
					t.Fatalf("pgapp_app scoped SELECT on outbox failed: %v", err)
				}
				if gotType != "payment.disputed" {
					t.Fatalf("got event_type=%q, want payment.disputed", gotType)
				}
			})
		})

		// 3. pgapp_worker and pgapp_maint on financial_journal_entries
		for _, role := range []string{postgres.DBRoleWorker, postgres.DBRoleMaint} {
			role := role
			t.Run(role+"_journal_boundaries", func(t *testing.T) {
				runInSavepoint("sp_"+role+"_j_unscoped_sel", func() {
					setRoleAndProp(role, "", false)
					var cnt int
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM financial_journal_entries WHERE property_id = $1`, propA).Scan(&cnt); err != nil {
						t.Fatalf("%s unscoped SELECT journal failed: %v", role, err)
					}
					if cnt != 0 {
						t.Fatalf("expected 0 rows on unscoped %s SELECT journal, got %d", role, cnt)
					}
				})

				runInSavepoint("sp_"+role+"_j_unscoped_ins", func() {
					setRoleAndProp(role, "", false)
					_, err := tx.Exec(ctx, `
						INSERT INTO financial_journal_entries
							(id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
						VALUES ($1, $2, 'bank', 5000, 0, 'payment', $3, 'bank_dr', $4)
					`, uuid.New(), propA, uuid.New(), occurredAt)
					assertSS0007PgCode(t, role+" unscoped INSERT journal", err, "42501")
				})

				runInSavepoint("sp_"+role+"_j_upd_denied", func() {
					setRoleAndProp(role, propA.String(), true)
					_, err := tx.Exec(ctx, `UPDATE financial_journal_entries SET line_kind = 'tampered' WHERE id = $1`, journalDrID)
					assertSS0007PgCode(t, role+" scoped+maint UPDATE journal", err, "42501")
				})

				runInSavepoint("sp_"+role+"_j_del_denied", func() {
					setRoleAndProp(role, propA.String(), true)
					_, err := tx.Exec(ctx, `DELETE FROM financial_journal_entries WHERE id = $1`, journalDrID)
					assertSS0007PgCode(t, role+" scoped+maint DELETE journal", err, "42501")
				})
			})
		}

		// 4. pgapp_platform_ops denied SELECT/INSERT/UPDATE/DELETE on both tables
		t.Run("pgapp_platform_ops_denied_all_dml", func(t *testing.T) {
			runInSavepoint("sp_pops_j_sel", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				var cnt int
				err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM financial_journal_entries`).Scan(&cnt)
				assertSS0007PgCode(t, "pgapp_platform_ops SELECT journal", err, "42501")
			})
			runInSavepoint("sp_pops_j_ins", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				_, err := tx.Exec(ctx, `
					INSERT INTO financial_journal_entries
						(id, property_id, account_code, debit_paise, credit_paise, source_type, source_id, line_kind, occurred_at)
					VALUES ($1, $2, 'bank', 5000, 0, 'payment', $3, 'bank_dr', $4)
				`, uuid.New(), propA, uuid.New(), occurredAt)
				assertSS0007PgCode(t, "pgapp_platform_ops INSERT journal", err, "42501")
			})
			runInSavepoint("sp_pops_j_upd", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				_, err := tx.Exec(ctx, `UPDATE financial_journal_entries SET line_kind = 'x' WHERE id = $1`, journalDrID)
				assertSS0007PgCode(t, "pgapp_platform_ops UPDATE journal", err, "42501")
			})
			runInSavepoint("sp_pops_j_del", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				_, err := tx.Exec(ctx, `DELETE FROM financial_journal_entries WHERE id = $1`, journalDrID)
				assertSS0007PgCode(t, "pgapp_platform_ops DELETE journal", err, "42501")
			})

			runInSavepoint("sp_pops_o_sel", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				var cnt int
				err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events`).Scan(&cnt)
				assertSS0007PgCode(t, "pgapp_platform_ops SELECT outbox", err, "42501")
			})
			runInSavepoint("sp_pops_o_ins", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				_, err := tx.Exec(ctx, `
					INSERT INTO outbox_events (event_type, property_id, actor_role, payload)
					VALUES ('payment.disputed', $1, 'owner', '{}'::jsonb)
				`, propA)
				assertSS0007PgCode(t, "pgapp_platform_ops INSERT outbox", err, "42501")
			})
			runInSavepoint("sp_pops_o_upd", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				_, err := tx.Exec(ctx, `UPDATE outbox_events SET dispatched_at = NOW() WHERE id = $1`, seededOutboxID)
				assertSS0007PgCode(t, "pgapp_platform_ops UPDATE outbox", err, "42501")
			})
			runInSavepoint("sp_pops_o_del", func() {
				setRoleAndProp(postgres.DBRolePlatformOps, "", false)
				_, err := tx.Exec(ctx, `DELETE FROM outbox_events WHERE id = $1`, seededOutboxID)
				assertSS0007PgCode(t, "pgapp_platform_ops DELETE outbox", err, "42501")
			})
		})
	})

	t.Run("OutboxRepo_worker_and_maint_full_lifecycle", func(t *testing.T) {
		propID := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, 'SS0007 Outbox Prop', '2 Outbox Ave', $2, 'outbox7@upi', 'Outbox Owner', $3, $4)
		`, propID, fmt.Sprintf("+919877%06d", time.Now().UnixNano()%1000000), fmt.Sprintf("ob7-%s@test.com", propID.String()[:6]), "OB"+propID.String()[:6]); err != nil {
			t.Fatalf("seed property: %v", err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cleanCancel()
			_ = postgres.WithinMaintTx(cleanCtx, pool, "ss0007_outbox_cleanup", func(tx pgx.Tx) error {
				_, _ = tx.Exec(cleanCtx, `DELETE FROM outbox_events WHERE property_id = $1`, propID)
				return nil
			})
			_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
		})

		runRoleLifecycle := func(t *testing.T, role string, withRoleTx func(fn func(pgx.Tx) error) error) {
			t.Helper()

			// Step 1: pgapp_app scoped INSERT ... RETURNING id via OutboxRepo.InsertOutboxEventTx
			scopedCtx := requestscope.WithPropertyID(ctx, propID)
			evt := &domain.OutboxEvent{
				EventType:  string(domain.EvtPaymentDisputed),
				PropertyID: propID,
				ActorRole:  string(domain.RoleOwner),
				Payload:    json.RawMessage(`{"lifecycle":"` + role + `"}`),
			}
			if err := postgres.WithinTx(scopedCtx, pool, func(tx pgx.Tx) error {
				return postgres.NewOutboxRepo(tx).InsertOutboxEventTx(scopedCtx, tx, evt)
			}); err != nil {
				t.Fatalf("pgapp_app InsertOutboxEventTx: %v", err)
			}
			if evt.ID <= 0 {
				t.Fatalf("expected positive outbox event id, got %d", evt.ID)
			}

			// Step 2: FetchCandidateIDs + LockAndFetchEventTx + RecordEventFailureTx (SELECT + UPDATE)
			if err := withRoleTx(func(tx pgx.Tx) error {
				repo := postgres.NewOutboxRepo(tx)
				ids, err := repo.FetchCandidateIDs(ctx, 1000)
				if err != nil {
					return fmt.Errorf("FetchCandidateIDs: %w", err)
				}
				found := false
				for _, id := range ids {
					if id == evt.ID {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("FetchCandidateIDs did not return seeded event id=%d", evt.ID)
				}
				locked, err := repo.LockAndFetchEventTx(ctx, tx, evt.ID)
				if err != nil {
					return fmt.Errorf("LockAndFetchEventTx (failure pass): %w", err)
				}
				if locked == nil || locked.ID != evt.ID {
					return fmt.Errorf("LockAndFetchEventTx returned %+v, want id=%d", locked, evt.ID)
				}
				return repo.RecordEventFailureTx(ctx, tx, evt.ID, 1, `{"err":"retryable"}`, time.Now().UTC().Add(-1*time.Minute), false)
			}); err != nil {
				t.Fatalf("%s failure-recording lifecycle failed: %v", role, err)
			}

			// Step 3: LockAndFetchEventTx + MarkDispatchedTx (SELECT + UPDATE)
			if err := withRoleTx(func(tx pgx.Tx) error {
				repo := postgres.NewOutboxRepo(tx)
				locked, err := repo.LockAndFetchEventTx(ctx, tx, evt.ID)
				if err != nil {
					return fmt.Errorf("LockAndFetchEventTx (dispatch pass): %w", err)
				}
				if locked == nil || locked.AttemptCount != 1 {
					return fmt.Errorf("expected locked event with attempt_count=1, got %+v", locked)
				}
				return repo.MarkDispatchedTx(ctx, tx, evt.ID)
			}); err != nil {
				t.Fatalf("%s dispatch lifecycle failed: %v", role, err)
			}

			// Step 4: Backdate dispatched_at and verify CleanupEvents (DELETE):
			// allowed for pgapp_maint, strictly denied (SQLSTATE 42501) for pgapp_worker.
			err := withRoleTx(func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `UPDATE outbox_events SET dispatched_at = now() - interval '60 days' WHERE id = $1`, evt.ID); err != nil {
					return fmt.Errorf("backdate dispatched_at: %w", err)
				}
				deleted, err := postgres.NewOutboxRepo(tx).CleanupEvents(ctx, 30*24*time.Hour, 90*24*time.Hour)
				if err != nil {
					if role == postgres.DBRoleWorker {
						return err
					}
					return fmt.Errorf("CleanupEvents: %w", err)
				}
				if role == postgres.DBRoleWorker {
					return fmt.Errorf("expected SQLSTATE 42501 for pgapp_worker CleanupEvents, got deleted=%d err=nil", deleted)
				}
				if deleted < 1 {
					return fmt.Errorf("CleanupEvents deleted %d rows, want >= 1", deleted)
				}
				var remaining int
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM outbox_events WHERE id = $1`, evt.ID).Scan(&remaining); err != nil {
					return fmt.Errorf("verify deleted row: %w", err)
				}
				if remaining != 0 {
					return fmt.Errorf("outbox row %d still exists after CleanupEvents", evt.ID)
				}
				return nil
			})
			if role == postgres.DBRoleWorker {
				assertSS0007PgCode(t, "pgapp_worker CleanupEvents DELETE denied", err, "42501")
			} else if err != nil {
				t.Fatalf("%s cleanup lifecycle failed: %v", role, err)
			}
		}

		t.Run("pgapp_worker", func(t *testing.T) {
			runRoleLifecycle(t, postgres.DBRoleWorker, func(fn func(pgx.Tx) error) error {
				return postgres.WithinWorkerTx(ctx, pool, "ss0007_outbox_worker", fn)
			})
		})

		t.Run("pgapp_maint", func(t *testing.T) {
			runRoleLifecycle(t, postgres.DBRoleMaint, func(fn func(pgx.Tx) error) error {
				return postgres.WithinMaintTx(ctx, pool, "ss0007_outbox_maint", fn)
			})
		})
	})
}

func TestSS0007_InsertJournal_UnscopedCallerAndMirrorPayment(t *testing.T) {
	pool := openSS0007LivePool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propID := uuid.New()
	otherPropID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	paymentID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'SS0007 Mirror Prop', '9 Mirror Rd', $2, 'mirror7@upi', 'Mirror Owner', $3, $4)
	`, propID, fmt.Sprintf("+91976%07d", base%10000000), fmt.Sprintf("mr7-%s@test.com", propID.String()[:6]), "MR"+propID.String()[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'SS0007 Mirror Tenant', $3, 150000, 5, 'active')
	`, tenantID, propID, fmt.Sprintf("+91876%07d", (base+1)%10000000)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, due_code, property_id, tenant_id, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 150000, 150000, '2026-11-01', '2026-11-30', '2026-11-05', 'paid')
	`, dueID, "M7"+dueID.String()[:6], propID, tenantID); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		if tx, err := pool.Begin(cleanCtx); err == nil {
			_, _ = tx.Exec(cleanCtx, `SET LOCAL app.ledger_maintenance = 'on'`)
			_, _ = tx.Exec(cleanCtx, `DELETE FROM financial_journal_entries WHERE property_id = $1`, propID)
			_ = tx.Commit(cleanCtx)
		}
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	finRepo := postgres.NewFinanceRepo(pool, postgres.NewScopedDB(pool))
	finSvc := finance.NewService(finRepo, nil)

	// Unscoped ctx (omits requestscope.PropertyID) with valid lines[0].PropertyID:
	// MUST FAIL on 6f8f7fe with SQLSTATE 42501; MUST PASS after FinanceRepo.InsertJournal fix.
	t.Run("InsertJournal_unscoped_ctx_with_valid_line_property", func(t *testing.T) {
		srcID := uuid.New()
		lines := []domain.JournalLine{
			{
				ID:          uuid.New(),
				PropertyID:  propID,
				AccountCode: domain.AcctBank,
				DebitPaise:  120000,
				SourceType:  "manual_test",
				SourceID:    srcID,
				LineKind:    "bank_dr",
				OccurredAt:  now,
			},
			{
				ID:          uuid.New(),
				PropertyID:  propID,
				AccountCode: domain.AcctRentRevenue,
				CreditPaise: 120000,
				SourceType:  "manual_test",
				SourceID:    srcID,
				LineKind:    "rent_cr",
				OccurredAt:  now,
			},
		}
		if err := finRepo.InsertJournal(ctx, lines); err != nil {
			t.Fatalf("FinanceRepo.InsertJournal with unscoped ctx failed: %v", err)
		}

		// Verify rows are readable via scopedDB under pgapp_app RLS.
		scopedCtx := requestscope.WithPropertyID(ctx, propID)
		gotLines, err := finRepo.ListJournal(scopedCtx, propID, time.Time{}, time.Time{}, "")
		if err != nil {
			t.Fatalf("ListJournal after InsertJournal: %v", err)
		}
		var found int
		for _, l := range gotLines {
			if l.SourceID == srcID {
				found++
			}
		}
		if found != 2 {
			t.Fatalf("expected 2 committed journal lines for source %s, got %d", srcID, found)
		}
	})

	// Unscoped ctx calling finance.Service.MirrorPayment with valid due.PropertyID:
	// MUST FAIL on 6f8f7fe with SQLSTATE 42501; MUST PASS after FinanceRepo.InsertJournal fix.
	t.Run("MirrorPayment_unscoped_ctx_with_valid_due_property", func(t *testing.T) {
		payObj := &domain.Payment{
			ID:         paymentID,
			PropertyID: &propID,
			DueID:      dueID,
			TenantID:   tenantID,
			Amount:     150000,
			MatchedBy:  domain.MatchedByCashfree,
			MatchedAt:  now,
		}
		dueObj := &domain.Due{
			ID:         dueID,
			PropertyID: propID,
			TenantID:   tenantID,
			Kind:       domain.DueKindRent,
			Amount:     150000,
			Status:     domain.DueStatusPaid,
		}
		if err := finSvc.MirrorPayment(ctx, payObj, dueObj); err != nil {
			t.Fatalf("finance.Service.MirrorPayment with unscoped ctx failed: %v", err)
		}

		scopedCtx := requestscope.WithPropertyID(ctx, propID)
		gotLines, err := finRepo.ListJournal(scopedCtx, propID, time.Time{}, time.Time{}, "")
		if err != nil {
			t.Fatalf("ListJournal after MirrorPayment: %v", err)
		}
		var drSum, crSum int64
		var count int
		for _, l := range gotLines {
			if l.SourceID == paymentID && l.SourceType == "payment" {
				count++
				drSum += l.DebitPaise
				crSum += l.CreditPaise
			}
		}
		if count != 2 || drSum != 150000 || crSum != 150000 {
			t.Fatalf("unexpected MirrorPayment journal state: count=%d dr=%d cr=%d", count, drSum, crSum)
		}
	})

	// Mismatched ctx vs lines[0].PropertyID must fail closed with ErrPropertyScopeMismatch.
	t.Run("InsertJournal_mismatched_ctx_fails_closed", func(t *testing.T) {
		mismatchedCtx := requestscope.WithPropertyID(ctx, otherPropID)
		srcID := uuid.New()
		err := finRepo.InsertJournal(mismatchedCtx, []domain.JournalLine{
			{ID: uuid.New(), PropertyID: propID, AccountCode: domain.AcctBank, DebitPaise: 1000, SourceType: "manual_test", SourceID: srcID, LineKind: "dr", OccurredAt: now},
			{ID: uuid.New(), PropertyID: propID, AccountCode: domain.AcctRentRevenue, CreditPaise: 1000, SourceType: "manual_test", SourceID: srcID, LineKind: "cr", OccurredAt: now},
		})
		if !errors.Is(err, postgres.ErrPropertyScopeMismatch) {
			t.Fatalf("got err=%v, want ErrPropertyScopeMismatch", err)
		}
	})
}
