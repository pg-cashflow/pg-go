package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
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

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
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
		wantRoles := []string{DBRoleMaint, DBRoleWorker}
		sort.Strings(wantRoles)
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
			gotRoles := append([]string(nil), roles...)
			sort.Strings(gotRoles)
			if len(gotRoles) != 2 || gotRoles[0] != wantRoles[0] || gotRoles[1] != wantRoles[1] {
				t.Fatalf("%s.%s roles=%v, want %v", tbl, polName, gotRoles, wantRoles)
			}
			for _, expr := range []struct {
				label string
				sql   string
			}{
				{"USING", qual},
				{"WITH CHECK", withCheck},
			} {
				upper := strings.ToUpper(strings.ReplaceAll(expr.sql, " ", ""))
				if !strings.Contains(upper, "APP.CURRENT_PROPERTY_ID") {
					t.Fatalf("%s.%s %s missing app.current_property_id: %s", tbl, polName, expr.label, expr.sql)
				}
				if strings.Contains(upper, "=CURRENT_SETTING('APP.CURRENT_PROPERTY_ID'::TEXT,TRUE)::UUID") ||
					strings.Contains(upper, "=(CURRENT_SETTING('APP.CURRENT_PROPERTY_ID'::TEXT,TRUE))::UUID") {
					t.Fatalf("%s.%s %s still has unguarded empty-string UUID cast: %s", tbl, polName, expr.label, expr.sql)
				}
				if !strings.Contains(upper, "(NULLIF(CURRENT_SETTING('APP.CURRENT_PROPERTY_ID'::TEXT,TRUE),''::TEXT))::UUID") &&
					!strings.Contains(upper, "NULLIF(CURRENT_SETTING('APP.CURRENT_PROPERTY_ID'::TEXT,TRUE),''::TEXT)::UUID") {
					t.Fatalf("%s.%s %s missing NULLIF(..., '')::uuid cast: %s", tbl, polName, expr.label, expr.sql)
				}
			}
		}

		// Confirm non-maint policies (*_app / *_platform_ops) remain present on these tables.
		var otherPolicyCount int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_policies
			WHERE schemaname = 'public'
			  AND tablename = ANY($1)
			  AND policyname NOT LIKE '%_maint'
		`, migration189OperationalTables).Scan(&otherPolicyCount); err != nil {
			t.Fatalf("count non-maint policies: %v", err)
		}
		if otherPolicyCount == 0 {
			t.Fatalf("expected existing non-maint policies to remain intact, found 0")
		}
	})

	t.Run("runtime_guc_matrix_maint_and_worker", func(t *testing.T) {
		propA, propB := uuid.New(), uuid.New()
		tenantA, tenantB := uuid.New(), uuid.New()
		dueA, dueB := uuid.New(), uuid.New()
		payA, payB := uuid.New(), uuid.New()
		userA, userB := uuid.New(), uuid.New()
		repA, repB := uuid.New(), uuid.New()
		rfA, rfB := uuid.New(), uuid.New()
		settleA, settleB := uuid.New(), uuid.New()
		base := time.Now().UnixNano() % 100000000

		type fixture struct {
			label   string
			propID  uuid.UUID
			tenant  uuid.UUID
			due     uuid.UUID
			payment uuid.UUID
			user    uuid.UUID
			report  uuid.UUID
			refund  uuid.UUID
			settle  uuid.UUID
			off     int64
		}
		fixtures := []fixture{
			{"M189A", propA, tenantA, dueA, payA, userA, repA, rfA, settleA, 0},
			{"M189B", propB, tenantB, dueB, payB, userB, repB, rfB, settleB, 10},
		}

		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cleanCancel()
			_, _ = pool.Exec(cleanCtx, `DELETE FROM gateway_settlements WHERE id IN ($1, $2)`, settleA, settleB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM gateway_refunds WHERE id IN ($1, $2)`, rfA, rfB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_allocations WHERE payment_id IN ($1, $2)`, payA, payB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payments WHERE id IN ($1, $2)`, payA, payB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_reports WHERE id IN ($1, $2)`, repA, repB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM events WHERE property_id IN ($1, $2)`, propA, propB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id IN ($1, $2)`, dueA, dueB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id IN ($1, $2)`, tenantA, tenantB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id IN ($1, $2)`, userA, userB)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id IN ($1, $2)`, propA, propB)
		})

		for _, f := range fixtures {
			if _, err := pool.Exec(ctx, `
				INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
				VALUES ($1, $2, '189 Rd', $3, 'm189@upi', 'M189 Owner', 'm189@test.com', $4)
			`, f.propID, f.label, fmt.Sprintf("+919%09d", base+f.off), "M"+uuid.NewString()[:6]); err != nil {
				t.Fatalf("seed property %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO users (id, phone, role, property_id)
				VALUES ($1, $2, 'owner', $3)
			`, f.user, fmt.Sprintf("+917%09d", base+f.off), f.propID); err != nil {
				t.Fatalf("seed user %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
				VALUES ($1, $2, $3, $4, 100000, 'active')
			`, f.tenant, f.propID, f.label+" Tenant", fmt.Sprintf("+918%09d", base+f.off)); err != nil {
				t.Fatalf("seed tenant %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
				VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')
			`, f.due, f.propID, f.tenant, "M"+f.due.String()[:6]); err != nil {
				t.Fatalf("seed due %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO events (property_id, tenant_id, due_id, event_type, occurred_at, payload)
				VALUES ($1, $2, $3, 'm189_test', NOW(), '{}'::jsonb)
			`, f.propID, f.tenant, f.due); err != nil {
				t.Fatalf("seed event %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO payment_reports (id, due_id, tenant_id, property_id, upi_txn_id, amount, status, reported_by)
				VALUES ($1, $2, $3, $4, $5, 100000, 'pending_review', $6)
			`, f.report, f.due, f.tenant, f.propID, "M189UPI"+f.report.String()[:8], f.user); err != nil {
				t.Fatalf("seed payment_report %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO payments (id, property_id, tenant_id, due_id, amount, provider, cf_payment_id, provider_payment_id, matched_by, recorded_by, matched_at, provider_payment_at, is_unapplied)
				VALUES ($1, $2, $3, NULL, 100000, 'cashfree', $4, $4, 'manual', $5, NOW(), NOW(), true)
			`, f.payment, f.propID, f.tenant, "M189CF"+f.payment.String()[:8], f.user); err != nil {
				t.Fatalf("seed payment %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO gateway_refunds (id, payment_id, property_id, provider, amount_paise, status, reason, source, initiated_by)
				VALUES ($1, $2, $3, 'cashfree', 50000, 'initiated', 'm189 test', 'owner', $4)
			`, f.refund, f.payment, f.propID, f.user); err != nil {
				t.Fatalf("seed gateway_refund %s: %v", f.label, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO gateway_settlements (id, property_id, cf_settlement_id, payment_id, gross_amount_paise, net_amount_paise, settlement_status)
				VALUES ($1, $2, $3, $4, 100000, 100000, 'SUCCESS')
			`, f.settle, f.propID, "M189SET"+f.settle.String()[:8], f.payment); err != nil {
				t.Fatalf("seed gateway_settlement %s: %v", f.label, err)
			}
		}

		withCheckInsert := map[string]struct {
			sql  string
			args []any
		}{
			"events": {
				sql:  `INSERT INTO events (property_id, event_type, occurred_at) VALUES ($1, 'm189_wc', NOW())`,
				args: []any{propB},
			},
			"dues": {
				sql:  `INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status) VALUES ($1, $2, $3, $4, 'rent', 1000, 1000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')`,
				args: []any{uuid.New(), propB, tenantB, "WC" + uuid.NewString()[:5]},
			},
			"tenants": {
				sql:  `INSERT INTO tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, 'WC', $3, 1000, 'active')`,
				args: []any{uuid.New(), propB, fmt.Sprintf("+916%09d", base+99)},
			},
			"gateway_settlements": {
				sql:  `INSERT INTO gateway_settlements (id, property_id, cf_settlement_id, gross_amount_paise, net_amount_paise, settlement_status) VALUES ($1, $2, $3, 1000, 1000, 'SUCCESS')`,
				args: []any{uuid.New(), propB, "WCSET" + uuid.NewString()[:6]},
			},
			"gateway_refunds": {
				sql:  `INSERT INTO gateway_refunds (id, payment_id, property_id, provider, amount_paise, status, reason, source, initiated_by) VALUES ($1, $2, $3, 'cashfree', 1000, 'initiated', 'wc', 'owner', $4)`,
				args: []any{uuid.New(), payB, propB, userB},
			},
			"payment_reports": {
				sql:  `INSERT INTO payment_reports (id, due_id, tenant_id, property_id, upi_txn_id, amount, status, reported_by) VALUES ($1, $2, $3, $4, $5, 1000, 'pending_review', $6)`,
				args: []any{uuid.New(), dueB, tenantB, propB, "WCUPI" + uuid.NewString()[:6], userB},
			},
		}

		for _, role := range []string{DBRoleMaint, DBRoleWorker} {
			t.Run(role, func(t *testing.T) {
				for _, tbl := range migration189OperationalTables {
					// 1. Unset -> NULL verified, sees both propA and propB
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
					var isUnset bool
					if err := tx.QueryRow(ctx, `SELECT NULLIF(current_setting('app.current_property_id', true), '') IS NULL`).Scan(&isUnset); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("check unset guc is NULL/empty: %v", err)
					}
					if !isUnset {
						_ = tx.Rollback(ctx)
						t.Fatalf("expected app.current_property_id to be NULL or empty after RESET")
					}
					var countBoth int
					if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE property_id IN ($1, $2)`, tbl), propA, propB).Scan(&countBoth); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("unset SELECT %s as %s failed: %v", tbl, role, err)
					}
					_ = tx.Rollback(ctx)
					if countBoth != 2 {
						t.Fatalf("unset SELECT %s as %s saw %d rows, want 2 (propA + propB)", tbl, role, countBoth)
					}

					// 2. Empty '' -> sees both propA and propB (no 22P02)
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
					if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE property_id IN ($1, $2)`, tbl), propA, propB).Scan(&countBoth); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("empty '' SELECT %s as %s failed: %v", tbl, role, err)
					}
					_ = tx.Rollback(ctx)
					if countBoth != 2 {
						t.Fatalf("empty '' SELECT %s as %s saw %d rows, want 2 (propA + propB)", tbl, role, countBoth)
					}

					// 3. Valid UUID propA -> sees propA (1), hides propB (0), rejects propB INSERT (42501)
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
					var countA, countB int
					if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE property_id = $1`, tbl), propA).Scan(&countA); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("scoped SELECT propA %s as %s failed: %v", tbl, role, err)
					}
					if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE property_id = $1`, tbl), propB).Scan(&countB); err != nil {
						_ = tx.Rollback(ctx)
						t.Fatalf("scoped SELECT propB %s as %s failed: %v", tbl, role, err)
					}
					if countA != 1 || countB != 0 {
						_ = tx.Rollback(ctx)
						t.Fatalf("scoped SELECT %s as %s got propA=%d propB=%d, want 1 and 0", tbl, role, countA, countB)
					}
					wc := withCheckInsert[tbl]
					_, wcErr := tx.Exec(ctx, wc.sql, wc.args...)
					_ = tx.Rollback(ctx)
					var wcPgErr *pgconn.PgError
					if wcErr == nil {
						t.Fatalf("WITH CHECK on %s as %s MUST reject cross-property INSERT, got nil error", tbl, role)
					}
					if !errors.As(wcErr, &wcPgErr) || wcPgErr.Code != "42501" {
						t.Fatalf("WITH CHECK on %s as %s expected SQLSTATE 42501, got %v", tbl, role, wcErr)
					}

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
