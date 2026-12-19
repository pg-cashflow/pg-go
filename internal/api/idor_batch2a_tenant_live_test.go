package api

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// C2-AUTH-03 / C2-03 Stage 2A — Live PostgreSQL IDOR & role boundary tests for
// the 2 tenant parameterized routes currently marked postgres_integration_pending
// in internal/api/idor_route_inventory_test.go:
//  1. POST /api/tenant/rewards/:id/redeem
//  2. POST /api/tenant/inspections/items/:id/dispute
//
// Each test checks: unauthorized role (owner, manager), foreign-property tenant,
// forged X-Property-ID header, same-property foreign-room tenant (where scoped by room),
// unknown resource ID, database state integrity after every rejected write, and
// positive control for the authorized tenant.
func TestIDORBatch2A_TenantRoutes_LivePG(t *testing.T) {
	h := newIDORLiveHarness(t)
	propA := h.seedProperty(t, "T2A-A", nil)
	propB := h.seedProperty(t, "T2A-B", nil)

	// Bind tenant A to room A so room-scoped inspection dispute checks exercise room_id.
	h.exec(t, `UPDATE tenants SET room_id = $1 WHERE id = $2`, propA.roomID, propA.tenantID)

	assertDenied := func(t *testing.T, label string, code int, body []byte, wantCodes ...int) {
		t.Helper()
		for _, want := range wantCodes {
			if code == want {
				return
			}
		}
		t.Fatalf("%s: got status %d, want one of %v (body=%s)", label, code, wantCodes, string(body))
	}

	t.Run("POST /api/tenant/rewards/:id/redeem", func(t *testing.T) {
		rewardID := uuid.New()
		h.exec(t, `INSERT INTO rewards_catalog (
			id, property_id, code, title, description, category, points_cost, min_tenure_months, is_active, metadata, created_at
		) VALUES ($1,$2,$3,'IDOR Voucher','Stage 2A voucher','perk',100,0,true,'{}'::jsonb,NOW())`,
			rewardID, propA.propID, "RWD"+uuid.New().String()[:8])

		// Seed enough points and initialized tenant_streaks for BOTH Tenant A and Tenant B
		// so only property isolation can deny B.
		h.exec(t, `INSERT INTO points_ledger (
			tenant_id, property_id, rule_code, delta, created_at
		) VALUES ($1,$2,'idor_seed',500,NOW())`, propA.tenantID, propA.propID)
		h.exec(t, `INSERT INTO points_ledger (
			tenant_id, property_id, rule_code, delta, created_at
		) VALUES ($1,$2,'idor_seed',500,NOW())`, propB.tenantID, propB.propID)
		h.exec(t, `INSERT INTO tenant_streaks (
			tenant_id, property_id, on_time_months, cached_balance, freezes_available, updated_at
		) VALUES ($1,$2,1,500,0,NOW())
		ON CONFLICT (tenant_id) DO UPDATE SET cached_balance = EXCLUDED.cached_balance`, propA.tenantID, propA.propID)
		h.exec(t, `INSERT INTO tenant_streaks (
			tenant_id, property_id, on_time_months, cached_balance, freezes_available, updated_at
		) VALUES ($1,$2,1,500,0,NOW())
		ON CONFLICT (tenant_id) DO UPDATE SET cached_balance = EXCLUDED.cached_balance`, propB.tenantID, propB.propID)

		path := "/api/tenant/rewards/" + rewardID.String() + "/redeem"
		forgedHeaders := map[string]string{"X-Property-ID": propA.propID.String()}

		code, body := h.call(t, http.MethodPost, path, propA.ownerTok, nil, nil)
		assertDenied(t, "owner denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propA.managerTok, nil, nil)
		assertDenied(t, "manager denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.tenantTok, nil, nil)
		assertDenied(t, "foreign tenant denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.tenantTok, forgedHeaders, nil)
		assertDenied(t, "foreign tenant forged header denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, "/api/tenant/rewards/"+uuid.NewString()+"/redeem", propA.tenantTok, nil, nil)
		assertDenied(t, "unknown reward denied", code, body, http.StatusNotFound)

		if got := h.queryInt(t, `SELECT COUNT(*) FROM redemptions WHERE reward_id = $1`, rewardID); got != 0 {
			t.Fatalf("redemptions created after rejected calls: got %d, want 0", got)
		}
		if got := h.queryInt(t, `SELECT COALESCE(SUM(delta), 0) FROM points_ledger WHERE tenant_id = $1`, propB.tenantID); got != 500 {
			t.Fatalf("foreign tenant points mutated after rejected redeem: got %d, want 500", got)
		}

		// Positive control: authorized Tenant A can redeem Property A's reward.
		code, body = h.call(t, http.MethodPost, path, propA.tenantTok, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("authorized tenant redeem: got %d, want 200 (body=%s)", code, string(body))
		}
		if got := h.queryInt(t, `SELECT COUNT(*) FROM redemptions WHERE reward_id = $1 AND tenant_id = $2`, rewardID, propA.tenantID); got != 1 {
			t.Fatalf("expected 1 redemption for tenant A, got %d", got)
		}
	})

	t.Run("POST /api/tenant/inspections/items/:id/dispute", func(t *testing.T) {
		inspID := uuid.New()
		itemID := uuid.New()
		h.exec(t, `INSERT INTO inspections (
			id, property_id, room_id, floor_id, inspector_user_id, inspection_type,
			score_percent, passed, notes, inspected_at, created_at
		) VALUES ($1,$2,$3,$4,$5,'routine',60,false,'idor stage 2a',NOW(),NOW())`,
			inspID, propA.propID, propA.roomID, propA.floorID, propA.ownerID)
		h.exec(t, `INSERT INTO inspection_items (
			id, inspection_id, item_key, description, passed, notes, resolution_status
		) VALUES ($1,$2,'light','light check',false,'flickering','none')`,
			itemID, inspID)

		// Same-property tenant in a different room must also be denied.
		otherRoomID := uuid.New()
		otherTenantID := uuid.New()
		otherUserID := uuid.New()
		otherPhone := fmt.Sprintf("+915%08d%s", time.Now().UnixNano()%100000000, "9")
		h.exec(t, `INSERT INTO rooms (id, property_id, floor_id, room_number, capacity) VALUES ($1,$2,$3,'102',2)`,
			otherRoomID, propA.propID, propA.floorID)
		h.exec(t, `INSERT INTO tenants (id, property_id, room_id, name, phone, room_number, rent_amount, due_day, status)
			VALUES ($1,$2,$3,'Tenant-A-OtherRoom',$4,'102',100000,5,'active')`,
			otherTenantID, propA.propID, otherRoomID, otherPhone)
		h.exec(t, `INSERT INTO users (id, phone, role, property_id, tenant_id) VALUES ($1,$2,'tenant',$3,$4)`,
			otherUserID, otherPhone, propA.propID, otherTenantID)
		otherTenantTok, err := issueTestToken(h.secret, &domain.User{
			ID: otherUserID, Role: domain.RoleTenant, Phone: otherPhone,
			PropertyID: &propA.propID, TenantID: &otherTenantID,
		})
		if err != nil {
			t.Fatalf("other room tenant token: %v", err)
		}

		path := "/api/tenant/inspections/items/" + itemID.String() + "/dispute"
		payload := map[string]string{"dispute_note": "Light was working during handover"}
		forgedHeaders := map[string]string{"X-Property-ID": propA.propID.String()}

		code, body := h.call(t, http.MethodPost, path, propA.ownerTok, nil, payload)
		assertDenied(t, "owner denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propA.managerTok, nil, payload)
		assertDenied(t, "manager denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.tenantTok, nil, payload)
		assertDenied(t, "foreign property tenant denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.tenantTok, forgedHeaders, payload)
		assertDenied(t, "foreign property tenant forged header denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, otherTenantTok, nil, payload)
		assertDenied(t, "same-property foreign-room tenant denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, "/api/tenant/inspections/items/"+uuid.NewString()+"/dispute", propA.tenantTok, nil, payload)
		assertDenied(t, "unknown item denied", code, body, http.StatusNotFound)

		if got := h.queryString(t, `SELECT resolution_status FROM inspection_items WHERE id = $1`, itemID); got != "none" {
			t.Fatalf("inspection_item mutated after rejected disputes: got %q, want none", got)
		}

		// Positive control: authorized Tenant A can dispute their own room's inspection item.
		code, body = h.call(t, http.MethodPost, path, propA.tenantTok, nil, payload)
		if code != http.StatusOK {
			t.Fatalf("authorized tenant dispute: got %d, want 200 (body=%s)", code, string(body))
		}
		if got := h.queryString(t, `SELECT resolution_status FROM inspection_items WHERE id = $1`, itemID); got != "disputed" {
			t.Fatalf("inspection_item status after authorized dispute: got %q, want disputed", got)
		}
	})
}
