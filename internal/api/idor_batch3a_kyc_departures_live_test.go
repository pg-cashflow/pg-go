package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 15*time.Second)
}

// C2-03 Batch 3A (Owner KYC & Identity Documents, 8 routes) +
// Batch 3B (Owner Departures & Notices, 5 routes) — 13 live PostgreSQL IDOR tests.
func TestIDORBatch3AB_OwnerKYCAndDepartures_LivePG(t *testing.T) {
	h := newOwnerIDORHarness(t)
	propA := h.seedProperty(t, "O3AB-A")
	propB := h.seedProperty(t, "O3AB-B")

	kycA := uuid.New()
	depA := uuid.New()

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

	kycSeeded := tryExec("kyc_verification", `INSERT INTO kyc_verification (
		id, tenant_id, property_id, status, method, created_at, updated_at
	) VALUES ($1,$2,$3,'pending_manual_review','document',NOW(),NOW())`, kycA, propA.tenantID, propA.propID)

	depSeeded := tryExec("tenant_departures", `INSERT INTO tenant_departures (
		id, property_id, tenant_id, status, notice_date, expected_exit_date, created_at, updated_at
	) VALUES ($1,$2,$3,'initiated',CURRENT_DATE,CURRENT_DATE + 30,NOW(),NOW())`, depA, propA.propID, propA.tenantID)

	// --- Batch 3A: KYC & Identity Documents (8 routes) ---
	t.Run("3A GET /api/owner/tenants/:id/kyc", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/tenants/"+propA.tenantID.String()+"/kyc", propA, propB, nil)
	})

	t.Run("3A GET /api/owner/tenants/:id/kyc/photo", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/tenants/"+propA.tenantID.String()+"/kyc/photo", propA, propB, nil)
	})

	t.Run("3A POST /api/owner/tenants/:id/kyc/clear-duplicate", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/tenants/"+propA.tenantID.String()+"/kyc/clear-duplicate", propA, propB, map[string]any{"note": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3A POST /api/owner/tenants/:id/kyc/guardian-consent", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/tenants/"+propA.tenantID.String()+"/kyc/guardian-consent", propA, propB, map[string]any{"guardian_name": "X", "guardian_phone": "+919000000099"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3A POST /api/owner/tenants/:id/kyc/guardian-consent/request-otp", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/tenants/"+propA.tenantID.String()+"/kyc/guardian-consent/request-otp", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3A POST /api/owner/tenants/:id/kyc/guardian-consent/approve", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/tenants/"+propA.tenantID.String()+"/kyc/guardian-consent/approve", propA, propB, map[string]any{"otp": "123456"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3A POST /api/owner/tenants/:id/kyc/guardian-consent/reject", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/tenants/"+propA.tenantID.String()+"/kyc/guardian-consent/reject", propA, propB, map[string]any{"reason": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3A POST /api/owner/kyc/:id/reject", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/kyc/"+kycA.String()+"/reject", propA, propB, map[string]any{"reason": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if kycSeeded {
			if got := h.queryString(t, `SELECT status FROM kyc_verification WHERE id = $1`, kycA); got != "pending_manual_review" {
				t.Fatalf("kyc_verification mutated after rejected reject: status=%q", got)
			}
		}
	})

	// --- Batch 3B: Departures & Notices (5 routes) ---
	t.Run("3B POST /api/owner/tenants/:id/departures", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/tenants/"+propA.tenantID.String()+"/departures", propA, propB, map[string]any{"expected_exit_date": time.Now().AddDate(0, 1, 0).Format("2006-01-02")}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3B POST /api/owner/departures/:id/inspect", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/departures/"+depA.String()+"/inspect", propA, propB, map[string]any{"notes": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if depSeeded {
			if got := h.queryString(t, `SELECT status FROM tenant_departures WHERE id = $1`, depA); got != "initiated" {
				t.Fatalf("departure mutated after rejected inspect: status=%q", got)
			}
		}
	})

	t.Run("3B POST /api/owner/departures/:id/deductions", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/departures/"+depA.String()+"/deductions", propA, propB, map[string]any{"description": "paint", "amount_paise": 50000}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("3B POST /api/owner/departures/:id/settle", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/departures/"+depA.String()+"/settle", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if depSeeded {
			if got := h.queryString(t, `SELECT status FROM tenant_departures WHERE id = $1`, depA); got != "initiated" {
				t.Fatalf("departure mutated after rejected settle: status=%q", got)
			}
		}
	})

	t.Run("3B POST /api/owner/departures/:id/disburse-cash", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/departures/"+depA.String()+"/disburse-cash", propA, propB, map[string]any{"note": "foreign"}, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})
}
