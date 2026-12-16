package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
	seedStmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code) VALUES ($1, 'Tenant RLS Prop', '+919000009901', 'trls@upi', 'TRLS Owner', 'trls@test.com', $2)`, []any{propID, "TRLS" + propID.String()[:4]}},
		{`INSERT INTO users (id, phone, role, property_id) VALUES ($1, '+919000009901', 'owner', $2)`, []any{ownerID, propID}},
		{`INSERT INTO property_owners (property_id, user_id) VALUES ($1, $2)`, []any{propID, ownerID}},
		{`INSERT INTO tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, 'Tenant A', '+919000009902', 500000, 'active'), ($3, $2, 'Tenant B', '+919000009903', 600000, 'active')`, []any{tenantAID, propID, tenantBID}},
		{`INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status) VALUES ($1, $2, $3, $4, 'rent', 500000, 500000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending'), ($5, $2, $6, $7, 'rent', 600000, 600000, '2026-12-01', '2026-12-31', '2026-12-05', 'pending')`, []any{dueAID, propID, tenantAID, "D" + dueAID.String()[:7], dueBID, tenantBID, "D" + dueBID.String()[:7]}},
	}
	for _, s := range seedStmts {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed fixtures: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM dues WHERE id IN ($1, $2)`, dueAID, dueBID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id IN ($1, $2)`, tenantAID, tenantBID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM property_owners WHERE property_id = $1`, propID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, ownerID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID)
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

// TestChunk2UsersRLSAndAuthGuardsLive verifies Migration 157 (C2-01, C2-02, C2-04):
//  1. C2-01: Two tenants and a manager in one property have self-only SELECT/UPDATE on users;
//     owner retains property-scoped access to manager/tenant rows; privilege columns are protected.
//  2. C2-02: auth_create_user enforces caller role (owner only for manager/tenant) and
//     rejects null-actor calls; auth_preauth_create_user is restricted to pgapp_maint.
//  3. C2-04: Direct role update is rejected; authorized auth_admin_set_user_role and
//     property/tenant changes atomically increment token_version and revoke refresh_tokens.
func TestChunk2UsersRLSAndAuthGuardsLive(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 20*time.Second)
	if pool == nil {
		return
	}

	ctx := context.Background()
	propID := uuid.New()
	otherPropID := uuid.New()
	ownerID := uuid.New()
	managerID := uuid.New()
	tenantAUserID := uuid.New()
	tenantBUserID := uuid.New()
	tenantAID := uuid.New()
	tenantBID := uuid.New()

	seedStmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code) VALUES ($1, 'C2 RLS Prop', '+919000008801', 'c2a@upi', 'C2 Owner A', 'c2a@test.com', $2), ($3, 'C2 Other Prop', '+919000008899', 'c2b@upi', 'C2 Owner B', 'c2b@test.com', $4)`, []any{propID, "C2A" + propID.String()[:4], otherPropID, "C2B" + otherPropID.String()[:4]}},
		{`INSERT INTO tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, 'Tenant A', '+919000008803', 500000, 'active'), ($3, $2, 'Tenant B', '+919000008804', 500000, 'active')`, []any{tenantAID, propID, tenantBID}},
		{`INSERT INTO users (id, phone, role, property_id, tenant_id) VALUES ($1, '+919000008801', 'owner', $2, NULL), ($3, '+919000008802', 'manager', $2, NULL), ($4, '+919000008803', 'tenant', $2, $5), ($6, '+919000008804', 'tenant', $2, $7)`, []any{ownerID, propID, managerID, tenantAUserID, tenantAID, tenantBUserID, tenantBID}},
	}
	for _, s := range seedStmts {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed fixtures: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM refresh_tokens WHERE user_id IN ($1, $2, $3, $4)`, ownerID, managerID, tenantAUserID, tenantBUserID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE property_id IN ($1, $2)`, propID, otherPropID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id IN ($1, $2)`, tenantAID, tenantBID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM properties WHERE id IN ($1, $2)`, propID, otherPropID)
	})

	scoped := NewScopedDB(pool)

	// ── C2-01: Self-only tenant & manager RLS + owner property scope ─────────
	ctxTenantA := requestscope.WithRole(requestscope.WithUserID(requestscope.WithTenantID(requestscope.WithPropertyID(ctx, propID), tenantAID), tenantAUserID), "tenant")
	var tenantASeeCount int
	if err := scoped.QueryRow(ctxTenantA, `SELECT COUNT(*) FROM users WHERE property_id = $1`, propID).Scan(&tenantASeeCount); err != nil {
		t.Fatalf("tenant A select users: %v", err)
	}
	if tenantASeeCount != 1 {
		t.Fatalf("C2-01: expected tenant A to see 1 user (self), got %d", tenantASeeCount)
	}

	tag, err := scoped.Exec(ctxTenantA, `UPDATE users SET profile = 'self-updated' WHERE id = $1`, tenantBUserID)
	if err != nil {
		t.Fatalf("tenant A cross-user update exec: %v", err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("C2-01: expected 0 rows affected when tenant A updates tenant B, got %d", tag.RowsAffected())
	}

	if _, err := scoped.Exec(ctxTenantA, `UPDATE users SET role = 'owner' WHERE id = $1`, tenantAUserID); err == nil {
		t.Fatal("C2-01: expected tenant self-update of role column to be rejected")
	}

	ctxManager := requestscope.WithRole(requestscope.WithUserID(requestscope.WithPropertyID(ctx, propID), managerID), "manager")
	var mgrSeeCount int
	if err := scoped.QueryRow(ctxManager, `SELECT COUNT(*) FROM users WHERE property_id = $1`, propID).Scan(&mgrSeeCount); err != nil {
		t.Fatalf("manager select users: %v", err)
	}
	if mgrSeeCount != 1 {
		t.Fatalf("C2-01: expected manager to see 1 user (self), got %d", mgrSeeCount)
	}

	ctxOwner := requestscope.WithRole(requestscope.WithUserID(requestscope.WithPropertyID(ctx, propID), ownerID), "owner")
	var ownerSeeCount int
	if err := scoped.QueryRow(ctxOwner, `SELECT COUNT(*) FROM users WHERE property_id = $1`, propID).Scan(&ownerSeeCount); err != nil {
		t.Fatalf("owner select users: %v", err)
	}
	if ownerSeeCount != 4 {
		t.Fatalf("C2-01: expected owner to see 4 property users, got %d", ownerSeeCount)
	}

	// ── C2-02: auth_create_user & auth_preauth_create_user ───────────────────
	var createdMgrID uuid.UUID
	if err := scoped.QueryRow(ctxOwner, `SELECT auth_create_user('+919000008810', '', 'manager', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID).Scan(&createdMgrID); err != nil {
		t.Fatalf("C2-02: owner create manager failed: %v", err)
	}
	var createdTenantID uuid.UUID
	if err := scoped.QueryRow(ctxOwner, `SELECT auth_create_user('+919000008811', '', 'tenant', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID).Scan(&createdTenantID); err != nil {
		t.Fatalf("C2-02: owner create tenant failed: %v", err)
	}
	if _, err := scoped.Exec(ctxOwner, `SELECT auth_create_user('+919000008812', '', 'owner', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID); err == nil {
		t.Fatal("C2-02: expected owner creating owner via auth_create_user to be rejected")
	}
	if _, err := scoped.Exec(ctxOwner, `SELECT auth_create_user('+919000008813', '', 'tenant', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, otherPropID); err == nil {
		t.Fatal("C2-02: expected owner creating user in other property to be rejected")
	}
	if _, err := scoped.Exec(ctxManager, `SELECT auth_create_user('+919000008814', '', 'tenant', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID); err == nil {
		t.Fatal("C2-02: expected manager creating tenant via auth_create_user to be rejected")
	}
	if _, err := scoped.Exec(ctxTenantA, `SELECT auth_create_user('+919000008815', '', 'tenant', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID); err == nil {
		t.Fatal("C2-02: expected tenant creating user via auth_create_user to be rejected")
	}
	ctxPlatform := requestscope.WithRole(requestscope.WithUserID(ctx, uuid.New()), "platform_ops")
	if _, err := scoped.Exec(ctxPlatform, `SELECT auth_create_user('+919000008816', '', 'owner', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID); err == nil {
		t.Fatal("C2-02: expected platform_ops creating owner via auth_create_user to be rejected")
	}

	// Null-actor pgapp_app call must be rejected for both auth_create_user and auth_preauth_create_user.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_app"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_c1"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT auth_create_user('+919000008817', '', 'owner', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID); err == nil {
			t.Fatal("C2-02: expected null-actor pgapp_app auth_create_user to be rejected")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_c1"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_c2"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT auth_preauth_create_user('+919000008818', '', 'owner', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID); err == nil {
			t.Fatal("C2-02: expected pgapp_app calling auth_preauth_create_user to be rejected")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_c2"); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("C2-02 null-actor pgapp_app tx: %v", err)
	}

	// Pre-auth via pgapp_maint succeeds for owner and tenant.
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_maint"); err != nil {
			return err
		}
		var preOwnerID, preTenantID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT auth_preauth_create_user('+919000008819', '', 'owner', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID).Scan(&preOwnerID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT auth_preauth_create_user('+919000008820', '', 'tenant', NULL, $1, '', NOW(), NULL, NULL, 'custom')`, propID).Scan(&preTenantID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("C2-02 preauth pgapp_maint failed: %v", err)
	}

	// ── C2-04: Direct role update denied; authorized role change invalidates sessions ──
	err = WithinTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE pgapp_maint"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_role"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET role = 'owner' WHERE id = $1`, tenantAUserID); err == nil {
			t.Fatal("C2-04: expected direct UPDATE users.role by pgapp_maint to be rejected")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_role"); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("C2-04 direct role update check: %v", err)
	}

	fam1, fam2 := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO refresh_tokens (id, user_id, family_id, token_hash, expires_at, grace_ciphertext, grace_expires_at)
		VALUES
			($1, $3, $4, 'hash-1', NOW() + INTERVAL '1 day', E'\\x0102', NOW() + INTERVAL '30 seconds'),
			($2, $3, $5, 'hash-2', NOW() + INTERVAL '1 day', E'\\x0304', NOW() + INTERVAL '30 seconds')
	`, uuid.New(), uuid.New(), tenantAUserID, fam1, fam2)
	if err != nil {
		t.Fatalf("seed refresh_tokens: %v", err)
	}

	// Authorized role change atomically bumps token_version and revokes all refresh families.
	if _, err := pool.Exec(ctx, `SELECT auth_admin_set_user_role($1, 'manager')`, tenantAUserID); err != nil {
		t.Fatalf("C2-04 auth_admin_set_user_role: %v", err)
	}
	var tv int
	if err := pool.QueryRow(ctx, `SELECT token_version FROM users WHERE id = $1`, tenantAUserID).Scan(&tv); err != nil {
		t.Fatalf("query token_version: %v", err)
	}
	if tv != 2 {
		t.Fatalf("C2-04: expected token_version=2 after role change, got %d", tv)
	}
	var activeOrGraceCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM refresh_tokens
		WHERE user_id = $1 AND (revoked = FALSE OR grace_ciphertext IS NOT NULL OR grace_expires_at IS NOT NULL)
	`, tenantAUserID).Scan(&activeOrGraceCount); err != nil {
		t.Fatalf("query refresh_tokens: %v", err)
	}
	if activeOrGraceCount != 0 {
		t.Fatalf("C2-04: expected all refresh families revoked and grace cleared, got %d remaining", activeOrGraceCount)
	}
}
