package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

var migration189OperationalTables = []string{
	"events",
	"dues",
	"tenants",
	"gateway_settlements",
	"gateway_refunds",
	"payment_reports",
}

func TestMigration189_RemainingMaintRLSPolicies_LivePG(t *testing.T) {
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	cfg := testutil.LoadTestConfig(t, dbURL, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v)", err)
	}
	defer pool.Close()

	var pgVersion string
	if err := pool.QueryRow(ctx, `SHOW server_version`).Scan(&pgVersion); err != nil {
		t.Fatalf("SHOW server_version: %v", err)
	}
	t.Logf("live test target PostgreSQL version: %s", pgVersion)

	t.Run("pg_policies_use_nullif_for_all_six_maint_policies", func(t *testing.T) {
		for _, tbl := range migration189OperationalTables {
			polName := tbl + "_maint"
			var cmd, qual, withCheck string
			var roles []string
			err := pool.QueryRow(ctx, `
				SELECT cmd, roles, COALESCE(qual, ''), COALESCE(with_check, '')
				FROM pg_policies
				WHERE schemaname = 'public' AND tablename = $1 AND policyname = $2
			`, tbl, polName).Scan(&cmd, &roles, &qual, &withCheck)
			if err != nil {
				t.Fatalf("lookup policy %s on %s: %v", polName, tbl, err)
			}
			if cmd != "ALL" {
				t.Fatalf("%s.%s cmd=%q, want ALL", tbl, polName, cmd)
			}
			if len(roles) != 2 {
				t.Fatalf("%s.%s roles=%v, want [pgapp_maint pgapp_worker]", tbl, polName, roles)
			}
			for _, expr := range []struct {
				label string
				sql   string
			}{
				{"USING", qual},
				{"WITH CHECK", withCheck},
			} {
				if !strings.Contains(expr.sql, "app.current_property_id") {
					t.Fatalf("%s.%s %s missing app.current_property_id: %s", tbl, polName, expr.label, expr.sql)
				}
				// PostgreSQL decompiles NULLIF(current_setting('app.current_property_id', true), '')::uuid
				// with NULLIF wrapping current_setting. An unguarded "= current_setting(" or
				// "(current_setting(" right before "::uuid" indicates the Migration 069 bug.
				stripped := strings.ReplaceAll(expr.sql, " ", "")
				if strings.Contains(stripped, "=current_setting('app.current_property_id'::text,true)::uuid") ||
					strings.Contains(stripped, "=(current_setting('app.current_property_id'::text,true))::uuid") {
					t.Fatalf("%s.%s %s still has unguarded empty-string UUID cast: %s", tbl, polName, expr.label, expr.sql)
				}
				if !strings.Contains(strings.ToUpper(stripped), "NULLIF(CURRENT_SETTING('APP.CURRENT_PROPERTY_ID'::TEXT,TRUE),''::TEXT)::UUID") {
					t.Fatalf("%s.%s %s missing NULLIF(..., '')::uuid cast: %s", tbl, polName, expr.label, expr.sql)
				}
			}
		}
	})

	t.Run("runtime_guc_matrix_maint_and_worker", func(t *testing.T) {
		propA := uuid.New()
		propB := uuid.New()
		base := time.Now().UnixNano() % 100000000
		for _, p := range []struct {
			id    uuid.UUID
			label string
			off   int64
		}{
			{propA, "M189A", 0},
			{propB, "M189B", 1},
		} {
			if _, err := pool.Exec(ctx, `
				INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
				VALUES ($1, $2, '189 Rd', $3, 'm189@upi', 'M189 Owner', 'm189@test.com', $4)
			`, p.id, p.label, fmt.Sprintf("+919%09d", base+p.off), "M"+uuid.NewString()[:6]); err != nil {
				t.Fatalf("seed property %s: %v", p.label, err)
			}
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanCancel()
			_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id IN ($1, $2)`, propA, propB)
		})

		for _, role := range []string{DBRoleMaint, DBRoleWorker} {
			t.Run(role, func(t *testing.T) {
				for _, tbl := range migration189OperationalTables {
					// 1. Unset -> succeeds (unscoped)
					tx, err := pool.Begin(ctx)
					if err != nil {
						t.Fatalf("begin unset (%s/%s): %v", role, tbl, err)
					}
					if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL ROLE %s`, role)); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("set role %s: %v", role, err)
					}
					if _, err := tx.Exec(ctx, `RESET app.current_property_id`); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("reset guc: %v", err)
					}
					var n int
					if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, tbl)).Scan(&n); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("unset SELECT %s as %s failed: %v", tbl, role, err)
					}
					_ = tx.Rollback(ctx)

					// 2. Empty '' -> succeeds (unscoped, no 22P02)
					tx, err = pool.Begin(ctx)
					if err != nil {
						t.Fatalf("begin empty (%s/%s): %v", role, tbl, err)
					}
					if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL ROLE %s`, role)); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("set role %s: %v", role, err)
					}
					if _, err := tx.Exec(ctx, `SELECT set_config('app.current_property_id', '', true)`); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("set empty guc: %v", err)
					}
					if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, tbl)).Scan(&n); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("empty '' SELECT %s as %s failed: %v", tbl, role, err)
					}
					_ = tx.Rollback(ctx)

					// 3. Valid UUID propA -> scoped strictly to propA (0 rows for propB)
					tx, err = pool.Begin(ctx)
					if err != nil {
						t.Fatalf("begin scoped (%s/%s): %v", role, tbl, err)
					}
					if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL ROLE %s`, role)); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("set role %s: %v", role, err)
					}
					if _, err := tx.Exec(ctx, `SELECT set_config('app.current_property_id', $1, true)`, propA.String()); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("set propA guc: %v", err)
					}
					if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE property_id = $1`, tbl), propB).Scan(&n); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("scoped SELECT %s as %s failed: %v", tbl, role, err)
					}
					if n != 0 {
						_ = tx.Rollback(ctx)
						t.Fatalf("scoped SELECT %s as %s leaked %d rows from propB", tbl, role, n)
					}
					_ = tx.Rollback(ctx)

					// 4. Malformed non-empty value -> fails closed with SQLSTATE 22P02
					tx, err = pool.Begin(ctx)
					if err != nil {
						t.Fatalf("begin malformed (%s/%s): %v", role, tbl, err)
					}
					if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL ROLE %s`, role)); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("set role %s: %v", role, err)
					}
					if _, err := tx.Exec(ctx, `SELECT set_config('app.current_property_id', 'not-a-uuid', true)`); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("set malformed guc: %v", err)
					}
					var errDummy int
					err = tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, tbl)).Scan(&errDummy)
					_ = tx.Rollback(ctx)
					var pgErr *pgconn.PgError
					if err == nil {
						t.Fatalf("malformed GUC on %s as %s MUST fail closed, got nil error", tbl, role)
					}
					if !errors.As(err, &pgErr) || pgErr.Code != "22P02" {
						t.Fatalf("malformed GUC on %s as %s expected SQLSTATE 22P02, got %v", tbl, role, err)
					}
				}
			})
		}
	})
}
