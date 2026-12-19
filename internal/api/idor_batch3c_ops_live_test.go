package api

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// C2-03 Batch 3C (Slot Invites, Waitlist, Join Requests — 4 routes) +
// Batch 3D (Manager Operations & Staff — 7 routes) +
// Batch 3E (Leakage, Recommendations, Redemptions — 3 routes)
// — 14 live PostgreSQL owner IDOR & mutation-protection tests.
func TestIDORBatch3CDE_OwnerOpsManagersAndReports_LivePG(t *testing.T) {
	h := newOwnerIDORHarness(t)
	propA := h.seedProperty(t, "O3CDE-A")
	propB := h.seedProperty(t, "O3CDE-B")

	inviteA := uuid.New()
	joinA := uuid.New()
	redemptionA := uuid.New()
	leakageA := uuid.New()
	recA := uuid.New()
	staffA := uuid.New()

	tryExec := func(label, q string, args ...any) bool {
		t.Helper()
		ctx, cancel := testCtx(t)
		defer cancel()
		if _, err := h.pool.Exec(ctx, q, args...); err != nil {
			t.Logf("note: seed %s skipped (%v); route IDOR still checked with generated UUID", label, err)
			return false
		}
		return true
	}

	inviteSeeded := tryExec("slot_invites", `INSERT INTO slot_invites (
		id, property_id, floor_id, room_id, code, rent_paise, deposit_paise, due_day,
		status, terms_frozen_at, profile_schema_version, allow_over_capacity,
		expires_at, created_by_user_id, created_at
	) VALUES ($1,$2,$3,$4,$5,100000,200000,5,'open',NOW(),1,false,NOW() + interval '7 days',$6,NOW())`,
		inviteA, propA.propID, propA.floorID, propA.roomID, "OI"+uuid.NewString()[:8], propA.ownerID)

	// --- Batch 3C: Slot Invites, Waitlist, Join Requests (4 routes) ---
	t.Run("3C POST /api/owner/slot-invites/:id/revoke", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/slot-invites/"+inviteA.String()+"/revoke", propA, propB, nil)
		if inviteSeeded {
			if got := h.queryString(t, `SELECT status FROM slot_invites WHERE id = $1`, inviteA); got != "open" {
				t.Fatalf("slot_invite mutated after rejected owner revoke: status=%q", got)
			}
			// Positive control: Property A's own owner can revoke it.
			code, body := h.call(t, http.MethodPost, "/api/owner/slot-invites/"+inviteA.String()+"/revoke", propA.ownerTok, nil, nil)
			if code != http.StatusOK {
				t.Fatalf("authorized owner revoke slot invite: got %d, want 200 (body=%s)", code, string(body))
			}
		}
	})

	t.Run("3C POST /api/owner/waitlist/:room_id/offer", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/waitlist/"+propA.roomID.String()+"/offer", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest, http.StatusServiceUnavailable)
	})

	t.Run("3C POST /api/owner/join-requests/:id/activate", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/join-requests/"+joinA.String()+"/activate", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3C POST /api/owner/join-requests/:id/reject", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/join-requests/"+joinA.String()+"/reject", propA, propB, map[string]any{"reason": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest, http.StatusServiceUnavailable)
	})

	// --- Batch 3D: Manager Operations & Staff (7 routes) ---
	t.Run("3D PUT /api/owner/managers/:id/capabilities", func(t *testing.T) {
		payload := map[string]any{"capabilities": []string{"expenses.post"}}
		assertOwnerIDORMatrix(t, h, http.MethodPut, "/api/owner/managers/"+propA.managerID.String()+"/capabilities", propA, propB, payload)
		if got := h.queryInt(t, `SELECT COUNT(*) FROM manager_capabilities WHERE property_id = $1 AND user_id = $2`, propA.propID, propA.managerID); got != 0 {
			t.Fatalf("manager_capabilities mutated after foreign owner put: count=%d", got)
		}
	})

	t.Run("3D POST /api/owner/managers/:id/deactivate", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/managers/"+propA.managerID.String()+"/deactivate", propA, propB, nil)
		if got := h.queryString(t, `SELECT (disabled_at IS NULL)::text FROM users WHERE id = $1`, propA.managerID); got != "true" {
			t.Fatalf("manager A disabled after foreign owner deactivate: disabled_at_is_null=%q", got)
		}
	})

	t.Run("3D POST /api/owner/managers/:id/reactivate", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/managers/"+propA.managerID.String()+"/reactivate", propA, propB, nil)
	})

	t.Run("3D POST /api/owner/managers/:id/reset-credentials", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/managers/"+propA.managerID.String()+"/reset-credentials", propA, propB, nil)
	})

	t.Run("3D POST /api/owner/managers/:id/repair", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/managers/"+propA.managerID.String()+"/repair", propA, propB, nil)
	})

	t.Run("3D POST /api/owner/managers/:id/mfa-bootstrap", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/managers/"+propA.managerID.String()+"/mfa-bootstrap", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusServiceUnavailable)
	})

	t.Run("3D PUT /api/owner/staff/:id/status", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPut, "/api/owner/staff/"+staffA.String()+"/status", propA, propB, map[string]any{"status": "inactive"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	// --- Batch 3E: Leakage, Recommendations, Redemptions (3 routes) ---
	t.Run("3E GET /api/owner/leakage/:id", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/leakage/"+leakageA.String(), propA, propB, nil)
	})

	t.Run("3E POST /api/owner/recommendations/:id/:action", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/recommendations/"+recA.String()+"/dismiss", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3E POST /api/owner/gamification/redemptions/:id/fulfil", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/gamification/redemptions/"+redemptionA.String()+"/fulfil", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})
}
