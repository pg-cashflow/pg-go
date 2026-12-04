package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
)

// TestSamePropertyTenantIsolationLive verifies Migration 154:
//  1. Two tenants in the same property cannot read each other's dues via ScopedDB.
//  2. A tenant caller with missing app.current_tenant_id fails closed (0 rows).
//  3. An owner caller in the same property sees both tenants' dues.
//  4. SECURITY DEFINER auth_writer functions enforce role/actor/ownership bounds.
func TestSamePropertyTenantIsolationLive(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 15*time.Second)
	if pool == nil {
		return
	}

	ctx := context.Background()
	propID := uuid.New()
	ownerID := uuid.New()
	tenantAID := uuid.New()
	tenantBID := uuid.New()
	dueAID := uuid.New()
	dueBID := uuid.New()

	// Seed test fixtures as superuser/maint, then clean up.
	_, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, owner_phone) VALUES ($1, 'Tenant RLS Prop', '+919000009901');
		INSERT INTO users (id, phone, role, property_id) VALUES ($2, '+919000009901', 'owner', $1);
		INSERT INTO property_owners (property_id, user_id) VALUES ($1, $2);
		INSERT INTO tenants (id, property_id, name, phone, status) VALUES
			($3, $1, 'Tenant A', '+919000009902', 'active'),
			($4, $1, 'Tenant B', '+919000009903', 'active');
		INSERT INTO dues (id, property_id, tenant_id, amount_paise, month, status) VALUES
			($5, $1, $3, 500000, '2026-12', 'pending'),
			($6, $1, $4, 600000, '2026-12', 'pending');
	`, propID, ownerID, tenantAID, tenantBID, dueAID, dueBID)
	if err != nil {
		t.Fatalf("seed fixtures: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `
			DELETE FROM dues WHERE id IN ($1, $2);
			DELETE FROM tenants WHERE id IN ($3, $4);
			DELETE FROM property_owners WHERE property_id = $5;
			DELETE FROM users WHERE id = $6;
			DELETE FROM properties WHERE id = $5;
		`, dueAID, dueBID, tenantAID, tenantBID, propID, ownerID)
	})

	scoped := NewScopedDB(pool)

	// 1. Tenant A sees only Tenant A's due.
	ctxA := requestscope.WithPropertyID(ctx, propID)
	ctxA = requestscope.WithTenantID(ctxA, tenantAID)
	ctxA = requestscope.WithRole(ctxA, "tenant")

	var countA int
	if err := scoped.QueryRow(ctxA, `SELECT COUNT(*) FROM dues WHERE property_id = $1`, propID).Scan(&countA); err != nil {
		t.Fatalf("tenant A count: %v", err)
	}
	if countA != 1 {
		t.Fatalf("expected tenant A to see 1 due, got %d", countA)
	}

	var crossCount int
	if err := scoped.QueryRow(ctxA, `SELECT COUNT(*) FROM dues WHERE id = $1`, dueBID).Scan(&crossCount); err != nil {
		t.Fatalf("tenant A cross-tenant lookup: %v", err)
	}
	if crossCount != 0 {
		t.Fatalf("RLS violation: tenant A saw tenant B's due (%d rows)", crossCount)
	}

	// 2. Tenant role without app.current_tenant_id fails closed.
	ctxMissingTenant := requestscope.WithPropertyID(ctx, propID)
	ctxMissingTenant = requestscope.WithRole(ctxMissingTenant, "tenant")

	var failClosedCount int
	if err := scoped.QueryRow(ctxMissingTenant, `SELECT COUNT(*) FROM dues WHERE property_id = $1`, propID).Scan(&failClosedCount); err != nil {
		t.Fatalf("fail-closed tenant count: %v", err)
	}
	if failClosedCount != 0 {
		t.Fatalf("expected fail-closed 0 rows when tenant_id unset, got %d", failClosedCount)
	}

	// 3. Owner in same property sees both dues.
	ctxOwner := requestscope.WithPropertyID(ctx, propID)
	ctxOwner = requestscope.WithUserID(ctxOwner, ownerID)
	ctxOwner = requestscope.WithRole(ctxOwner, "owner")

	var ownerCount int
	if err := scoped.QueryRow(ctxOwner, `SELECT COUNT(*) FROM dues WHERE property_id = $1`, propID).Scan(&ownerCount); err != nil {
		t.Fatalf("owner count: %v", err)
	}
	if ownerCount != 2 {
		t.Fatalf("expected owner to see 2 dues, got %d", ownerCount)
	}

	// 4. SECURITY DEFINER auth_writer guards.
	if _, err := scoped.Exec(ctxOwner, `SELECT auth_create_user('+919000009999', '', 'platform_ops', NULL, NULL, '', NOW(), NULL, NULL, 'custom')`); err == nil {
		t.Fatal("expected auth_create_user to reject platform_ops from pgapp_app")
	}
	unownedProp := uuid.New()
	if _, err := scoped.Exec(ctxOwner, `SELECT auth_set_user_property_id($1, $2)`, ownerID, unownedProp); err == nil {
		t.Fatal("expected auth_set_user_property_id to reject unowned property")
	}
	if _, err := scoped.Exec(ctxA, `SELECT auth_increment_token_version($1)`, ownerID); err == nil {
		t.Fatal("expected auth_increment_token_version to reject revoking unrelated user")
	}
}
