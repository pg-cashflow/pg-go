package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestLiveIDOR_RLSIsolationAndForceRLS verifies AUTH-02 at the PostgreSQL layer:
//   - Core property-scoped tables have FORCE ROW LEVEL SECURITY enabled.
//   - Under non-superuser role pgapp_app, Property A cannot read or mutate Property B rows
//     and Property B cannot read or mutate Property A rows.
//   - Unscoped queries under pgapp_app fail closed (0 rows).
func TestLiveIDOR_RLSIsolationAndForceRLS(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// 1. Verify FORCE ROW LEVEL SECURITY on core property-scoped tables.
	tables := []string{"tenants", "dues", "payments", "expenses", "manager_capabilities", "kyc_verification"}
	for _, tbl := range tables {
		var rlsEnabled, forceRLS bool
		err := pool.QueryRow(ctx, `
			SELECT c.relrowsecurity, c.relforcerowsecurity
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1
		`, tbl).Scan(&rlsEnabled, &forceRLS)
		if err != nil {
			t.Fatalf("check FORCE RLS for %s: %v", tbl, err)
		}
		if !rlsEnabled || !forceRLS {
			t.Fatalf("table %s must have RLS and FORCE RLS enabled (rls=%v force=%v)", tbl, rlsEnabled, forceRLS)
		}
	}

	// Fail fast if migrated pgapp_app role is missing or unsettable; strictly read-only on pg_roles.
	var rolSuper, rolBypassRLS, canSet bool
	err := pool.QueryRow(ctx, `
		SELECT rolsuper, rolbypassrls, pg_has_role(current_user, 'pgapp_app', 'SET')
		FROM pg_roles WHERE rolname = 'pgapp_app'
	`).Scan(&rolSuper, &rolBypassRLS, &canSet)
	if err != nil {
		t.Fatalf("required migrated role pgapp_app missing (run migrations first): %v", err)
	}
	if rolSuper || rolBypassRLS {
		t.Fatalf("role pgapp_app must be NOSUPERUSER NOBYPASSRLS (rolsuper=%v, rolbypassrls=%v)", rolSuper, rolBypassRLS)
	}
	if !canSet {
		t.Fatalf("current_user cannot SET ROLE pgapp_app; check test connection privileges")
	}

	propA := uuid.New()
	propB := uuid.New()
	tenantA := uuid.New()
	tenantB := uuid.New()

	// Seed Property A and Property B + one tenant each under maintenance mode.
	err = WithinMaintTx(ctx, pool, "idor_rls_seed", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL app.ledger_maintenance = 'on'"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, 'IDOR Prop A', '1 A St', '+919888800001', 'a@upi', 'Owner A', 'a@example.com', $3),
			       ($2, 'IDOR Prop B', '2 B St', '+919888800002', 'b@upi', 'Owner B', 'b@example.com', $4)
		`, propA, propB, "IA"+uuid.NewString()[:6], "IB"+uuid.NewString()[:6]); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
			VALUES ($1, $2, 'Tenant A', '+919888800011', 10000, 5, 'active'),
			       ($3, $4, 'Tenant B', '+919888800012', 12000, 5, 'active')
		`, tenantA, propA, tenantB, propB)
		return err
	})
	if err != nil {
		t.Fatalf("seed IDOR RLS fixtures: %v", err)
	}
	t.Cleanup(func() {
		_ = WithinMaintTx(context.Background(), pool, "idor_rls_cleanup", func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), "SET LOCAL app.ledger_maintenance = 'on'")
			_, _ = tx.Exec(context.Background(), "DELETE FROM tenants WHERE id IN ($1, $2)", tenantA, tenantB)
			_, _ = tx.Exec(context.Background(), "DELETE FROM properties WHERE id IN ($1, $2)", propA, propB)
			return nil
		})
	})

	// 2. Bidirectional read/write isolation under pgapp_app.
	checkScoped := func(scopeProp, ownTenant, foreignTenant uuid.UUID, label string) {
		t.Helper()
		err := WithinTx(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('app.current_property_id', $1, true)", scopeProp.String()); err != nil {
				return err
			}
			var ownCount, foreignCount int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM tenants WHERE id = $1`, ownTenant).Scan(&ownCount); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM tenants WHERE id = $1`, foreignTenant).Scan(&foreignCount); err != nil {
				return err
			}
			if ownCount != 1 || foreignCount != 0 {
				t.Fatalf("%s: want own=1 foreign=0, got own=%d foreign=%d", label, ownCount, foreignCount)
			}
			tag, err := tx.Exec(ctx, `UPDATE tenants SET name = 'Tampered' WHERE id = $1`, foreignTenant)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 0 {
				t.Fatalf("%s: cross-property UPDATE affected %d rows (want 0)", label, tag.RowsAffected())
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s tx error: %v", label, err)
		}
	}

	checkScoped(propA, tenantA, tenantB, "Scope A vs Tenant B")
	checkScoped(propB, tenantB, tenantA, "Scope B vs Tenant A")

	// 3. Unscoped query under pgapp_app must fail closed (0 rows).
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM tenants WHERE id IN ($1, $2)`, tenantA, tenantB).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			t.Fatalf("unscoped query under pgapp_app returned %d rows, want 0", count)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unscoped check error: %v", err)
	}
}
