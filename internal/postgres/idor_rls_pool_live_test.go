package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLivePhase5_RLSPoolReuseAndConcurrency verifies Phase 5 acceptance gates:
//   - FORCE ROW LEVEL SECURITY on core property/financial/identity tables.
//   - Non-superuser role (pgapp_app) cross-property and cross-tenant isolation.
//   - Missing scope fails closed (0 rows).
//   - Scope resets cleanly after BOTH commit and rollback on a reused pooled connection.
//   - Concurrent transactions for different properties on a constrained pool never leak scope.
func TestLivePhase5_RLSPoolReuseAndConcurrency(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Verify FORCE RLS on all core property-scoped & financial tables present in schema.
	expectedTables := []string{
		"tenants",
		"dues",
		"payments",
		"expenses",
		"manager_capabilities",
		"kyc_verification",
		"gateway_refunds",
		"refund_approval_requests",
		"slot_invites",
		"inspections",
		"hazards",
	}
	for _, tbl := range expectedTables {
		var rlsEnabled, forceRLS bool
		err := pool.QueryRow(ctx, `
			SELECT c.relrowsecurity, c.relforcerowsecurity
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1`, tbl,
		).Scan(&rlsEnabled, &forceRLS)
		if err != nil {
			t.Logf("note: skipping FORCE RLS check for absent table %s: %v", tbl, err)
			continue
		}
		if !rlsEnabled || !forceRLS {
			t.Fatalf("table %s must have RLS and FORCE RLS enabled (rls=%v force=%v)", tbl, rlsEnabled, forceRLS)
		}
	}

	// Fail fast if migrated pgapp_app role is missing or unsettable; strictly read-only on pg_roles.
	var rolSuper, rolBypassRLS, canSet bool
	if err := pool.QueryRow(ctx, `
		SELECT rolsuper, rolbypassrls, pg_has_role(current_user, 'pgapp_app', 'SET')
		FROM pg_roles WHERE rolname = 'pgapp_app'
	`).Scan(&rolSuper, &rolBypassRLS, &canSet); err != nil {
		t.Fatalf("required migrated role pgapp_app missing (run migrations first): %v", err)
	}
	if rolSuper || rolBypassRLS {
		t.Fatalf("role pgapp_app must be NOSUPERUSER NOBYPASSRLS (rolsuper=%v, rolbypassrls=%v)", rolSuper, rolBypassRLS)
	}
	if !canSet {
		t.Fatalf("current_user cannot SET ROLE pgapp_app; check test connection privileges")
	}

	// Seed Property A & Property B with distinct tenants, dues, and payments.
	propA := uuid.New()
	propB := uuid.New()
	tenantA := uuid.New()
	tenantB := uuid.New()
	dueA := uuid.New()
	dueB := uuid.New()
	payA := uuid.New()
	payB := uuid.New()
	ownerA := uuid.New()
	ownerB := uuid.New()
	now := time.Now().UTC()

	seed := time.Now().UnixNano() % 100000000
	ownerAPhone := fmt.Sprintf("+919%08d1", seed)
	ownerBPhone := fmt.Sprintf("+919%08d2", seed)
	tenantAPhone := fmt.Sprintf("+918%08d3", seed)
	tenantBPhone := fmt.Sprintf("+918%08d4", seed)

	err := WithinMaintTx(ctx, pool, "idor_rls_pool_seed", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL app.ledger_maintenance = 'on'"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1,'RLS Pool A','1 A Rd',$5,'rpa@upi','Owner A','ra@test.local',$3),
			       ($2,'RLS Pool B','2 B Rd',$6,'rpb@upi','Owner B','rb@test.local',$4)`,
			propA, propB, "RA"+uuid.NewString()[:6], "RB"+uuid.NewString()[:6], ownerAPhone, ownerBPhone); err != nil {
			return err
		}
		for _, u := range []struct {
			id    uuid.UUID
			phone string
			prop  uuid.UUID
		}{
			{ownerA, ownerAPhone, propA},
			{ownerB, ownerBPhone, propB},
		} {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", u.prop.String()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO users (id, phone, role, property_id)
				VALUES ($1,$2,'owner',$3)`,
				u.id, u.phone, u.prop); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', '', true)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
			VALUES ($1,$3,'Tenant A',$5,10000,5,'active'),
			       ($2,$4,'Tenant B',$6,12000,5,'active')`,
			tenantA, tenantB, propA, propB, tenantAPhone, tenantBPhone); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO dues (id, property_id, tenant_id, due_code, kind, status, amount, original_amount, period_start, period_end, due_date)
			VALUES ($1,$3,$5,$7,'rent','paid',10000,10000,$9,$10,$10),
			       ($2,$4,$6,$8,'rent','paid',12000,12000,$9,$10,$10)`,
			dueA, dueB, propA, propB, tenantA, tenantB,
			"DA"+uuid.NewString()[:6], "DB"+uuid.NewString()[:6],
			now.AddDate(0, -1, 0), now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO payments (id, property_id, due_id, tenant_id, amount, provider, provider_payment_id, cf_payment_id, matched_by, recorded_by, matched_at, provider_payment_at, is_unapplied, created_at)
			VALUES ($1,$3,$5,$7,10000,'cashfree',$9,$9,'cashfree',$11,NOW(),NOW(),false,NOW()),
			       ($2,$4,$6,$8,12000,'cashfree',$10,$10,'cashfree',$12,NOW(),NOW(),false,NOW())`,
			payA, payB, propA, propB, dueA, dueB, tenantA, tenantB,
			"CPA"+uuid.NewString()[:8], "CPB"+uuid.NewString()[:8], ownerA, ownerB)
		return err
	})
	if err != nil {
		t.Fatalf("seed phase 5 fixtures: %v", err)
	}
	t.Cleanup(func() {
		bg, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		for _, q := range []string{
			"DELETE FROM payment_allocations WHERE payment_id IN (SELECT id FROM payments WHERE property_id IN ($1, $2))",
			"DELETE FROM payments WHERE property_id IN ($1, $2)",
			"DELETE FROM dues WHERE property_id IN ($1, $2)",
		} {
			_ = WithinMaintTx(bg, pool, "idor_rls_pool_cleanup", func(tx pgx.Tx) error {
				_, _ = tx.Exec(bg, "SET LOCAL app.ledger_maintenance = 'on'")
				_, err := tx.Exec(bg, q, propA, propB)
				return err
			})
		}
		for _, pid := range []uuid.UUID{propA, propB} {
			_ = WithinMaintTx(bg, pool, "idor_rls_pool_cleanup_users", func(tx pgx.Tx) error {
				_, _ = tx.Exec(bg, "SET LOCAL app.ledger_maintenance = 'on'")
				_, _ = tx.Exec(bg, "SELECT set_config('app.current_property_id', $1, true)", pid.String())
				_, err := tx.Exec(bg, "DELETE FROM users WHERE property_id = $1", pid)
				return err
			})
		}
		for _, q := range []string{
			"DELETE FROM tenants WHERE property_id IN ($1, $2)",
			"DELETE FROM properties WHERE id IN ($1, $2)",
		} {
			_ = WithinMaintTx(bg, pool, "idor_rls_pool_cleanup", func(tx pgx.Tx) error {
				_, _ = tx.Exec(bg, "SET LOCAL app.ledger_maintenance = 'on'")
				_, err := tx.Exec(bg, q, propA, propB)
				return err
			})
		}
	})

	// 2. Single-connection pool reuse test: commit & rollback MUST reset GUC scope completely.
	t.Run("connection pool reuse resets scope after commit and rollback", func(t *testing.T) {
		cfg := pool.Config().Copy()
		cfg.MaxConns = 1
		singlePool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("create single-conn pool: %v", err)
		}
		defer singlePool.Close()

		// Step A: Scoped transaction for Property A commits.
		if err := WithinTx(ctx, singlePool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", propA.String()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('app.current_role', 'owner', true)"); err != nil {
				return err
			}
			var cnt int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE id = $1`, payA).Scan(&cnt); err != nil {
				return err
			}
			if cnt != 1 {
				return fmt.Errorf("expected payA visible in scope A, got %d", cnt)
			}
			return nil
		}); err != nil {
			t.Fatalf("scoped commit A failed: %v", err)
		}

		// Step B: Unscoped query on the EXACT same pooled connection must have empty scope and see 0 rows.
		if err := WithinTx(ctx, singlePool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
				return err
			}
			var leakedProp, leakedRole string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(current_setting('app.current_property_id', true), ''), COALESCE(current_setting('app.current_role', true), '')`).Scan(&leakedProp, &leakedRole); err != nil {
				return err
			}
			if leakedProp != "" || leakedRole != "" {
				return fmt.Errorf("scope leaked after commit: property=%q role=%q", leakedProp, leakedRole)
			}
			var cnt int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE id IN ($1, $2)`, payA, payB).Scan(&cnt); err != nil {
				return err
			}
			if cnt != 0 {
				return fmt.Errorf("unscoped query after commit returned %d payments, want 0", cnt)
			}
			return nil
		}); err != nil {
			t.Fatalf("post-commit isolation check failed: %v", err)
		}

		// Step C: Scoped transaction for Property B rolls back intentionally.
		_ = WithinTx(ctx, singlePool, func(tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, "SET LOCAL ROLE pgapp_app")
			_, _ = tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", propB.String())
			_, _ = tx.Exec(ctx, "SELECT set_config('app.current_role', 'owner', true)")
			return fmt.Errorf("forced rollback")
		})

		// Step D: Reused connection after rollback MUST have empty scope and fail closed.
		if err := WithinTx(ctx, singlePool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
				return err
			}
			var leakedProp string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(current_setting('app.current_property_id', true), '')`).Scan(&leakedProp); err != nil {
				return err
			}
			if leakedProp != "" {
				return fmt.Errorf("scope leaked after rollback: property=%q", leakedProp)
			}
			var cnt int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE id IN ($1, $2)`, payA, payB).Scan(&cnt); err != nil {
				return err
			}
			if cnt != 0 {
				return fmt.Errorf("unscoped query after rollback returned %d payments, want 0", cnt)
			}
			return nil
		}); err != nil {
			t.Fatalf("post-rollback isolation check failed: %v", err)
		}
	})

	// 3. Cross-tenant & cross-property write isolation on payments and dues.
	t.Run("cross-property payment and due writes affect zero rows under pgapp_app", func(t *testing.T) {
		if err := WithinTx(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", propA.String()); err != nil {
				return err
			}
			var foreignPayCnt int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE id = $1`, payB).Scan(&foreignPayCnt); err != nil {
				return err
			}
			if foreignPayCnt != 0 {
				return fmt.Errorf("foreign payment visible under scope A: count=%d", foreignPayCnt)
			}
			tag, err := tx.Exec(ctx, `UPDATE dues SET status = 'waived' WHERE id = $1`, dueB)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 0 {
				return fmt.Errorf("cross-property due UPDATE affected %d rows, want 0", tag.RowsAffected())
			}
			return nil
		}); err != nil {
			t.Fatalf("cross-property financial isolation failed: %v", err)
		}
	})

	// 4. Concurrent multi-identity isolation on a small shared pool (MaxConns=2).
	t.Run("concurrent different-property transactions never cross scopes", func(t *testing.T) {
		cfg := pool.Config().Copy()
		cfg.MaxConns = 2
		sharedPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("create shared pool: %v", err)
		}
		defer sharedPool.Close()

		const workers = 6
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ownProp, ownPay, foreignPay := propA, payA, payB
				if idx%2 == 1 {
					ownProp, ownPay, foreignPay = propB, payB, payA
				}
				err := WithinTx(ctx, sharedPool, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", ownProp.String()); err != nil {
						return err
					}
					var ownCnt, foreignCnt int
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE id = $1`, ownPay).Scan(&ownCnt); err != nil {
						return err
					}
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE id = $1`, foreignPay).Scan(&foreignCnt); err != nil {
						return err
					}
					if ownCnt != 1 || foreignCnt != 0 {
						return fmt.Errorf("worker %d scope breach: own=%d foreign=%d", idx, ownCnt, foreignCnt)
					}
					return nil
				})
				if err != nil {
					errCh <- err
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent RLS error: %v", err)
		}
	})
}
