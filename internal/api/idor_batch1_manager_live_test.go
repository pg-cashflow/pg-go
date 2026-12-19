package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// C2-AUTH-01 Batch 1 — Live PostgreSQL IDOR & capability boundary tests for all 7
// manager parameterized routes currently marked postgres_integration_pending in
// internal/api/idor_route_inventory_test.go:
//  1. POST /api/manager/slot-invites/:id/revoke
//  2. POST /api/manager/inspections/items/:id/resolve
//  3. POST /api/manager/hazards/:id/resolve
//  4. POST /api/manager/complaints/:id/resolve
//  5. POST /api/manager/payments/:id/refund/requests
//  6. POST /api/manager/payments/:id/refunds/:refund_id/cancel
//  7. GET  /api/manager/payments/:id/refunds
//
// Each test checks: authorized access, unauthorized role, unprivileged manager,
// foreign property/manager, forged X-Property-ID header, unknown resource ID,
// and database state integrity after every rejected write.
func TestIDORBatch1_ManagerRoutes_LivePG(t *testing.T) {
	h := newIDORLiveHarness(t)
	allBatch1Caps := []string{
		"slot_invites.create",
		"inspections.write",
		"complaints.respond",
		"refunds.request",
	}
	propA := h.seedProperty(t, "A", allBatch1Caps)
	propB := h.seedProperty(t, "B", allBatch1Caps)

	assertDenied := func(t *testing.T, label string, code int, body []byte, wantCodes ...int) {
		t.Helper()
		for _, want := range wantCodes {
			if code == want {
				return
			}
		}
		t.Fatalf("%s: got status %d, want one of %v (body=%s)", label, code, wantCodes, string(body))
	}

	t.Run("POST /api/manager/slot-invites/:id/revoke", func(t *testing.T) {
		inviteID := uuid.New()
		h.exec(t, `INSERT INTO slot_invites (
			id, property_id, floor_id, room_id, code, rent_paise, deposit_paise, due_day,
			status, terms_frozen_at, profile_schema_version, allow_over_capacity,
			expires_at, created_by_user_id, created_at
		) VALUES ($1,$2,$3,$4,$5,100000,200000,5,'open',NOW(),1,false,NOW() + interval '7 days',$6,NOW())`,
			inviteID, propA.propID, propA.floorID, propA.roomID, "SI"+uuid.New().String()[:8], propA.ownerID)

		path := "/api/manager/slot-invites/" + inviteID.String() + "/revoke"
		forgedHeaders := map[string]string{"X-Property-ID": propA.propID.String()}

		code, body := h.call(t, http.MethodPost, path, propA.tenantTok, nil, nil)
		assertDenied(t, "tenant denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propA.lowManagerTok, nil, nil)
		assertDenied(t, "unprivileged manager denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, nil, nil)
		assertDenied(t, "foreign manager denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, forgedHeaders, nil)
		assertDenied(t, "foreign manager forged header denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, "/api/manager/slot-invites/"+uuid.NewString()+"/revoke", propA.managerTok, nil, nil)
		assertDenied(t, "unknown invite denied", code, body, http.StatusNotFound)

		if got := h.queryString(t, `SELECT status FROM slot_invites WHERE id = $1`, inviteID); got != "open" {
			t.Fatalf("slot_invite mutated after rejected revokes: status=%q, want open", got)
		}

		// Positive control: authorized manager A can revoke Property A's invite.
		code, body = h.call(t, http.MethodPost, path, propA.managerTok, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("authorized manager revoke: got %d, want 200 (body=%s)", code, string(body))
		}
		if got := h.queryString(t, `SELECT status FROM slot_invites WHERE id = $1`, inviteID); got != "revoked" {
			t.Fatalf("slot_invite status after authorized revoke: got %q, want revoked", got)
		}
	})

	t.Run("POST /api/manager/inspections/items/:id/resolve", func(t *testing.T) {
		inspID := uuid.New()
		itemID := uuid.New()
		h.exec(t, `INSERT INTO inspections (
			id, property_id, room_id, floor_id, inspector_user_id, inspection_type,
			score_percent, passed, notes, inspected_at, created_at
		) VALUES ($1,$2,$3,$4,$5,'routine',50,false,'idor test',NOW(),NOW())`,
			inspID, propA.propID, propA.roomID, propA.floorID, propA.managerID)
		h.exec(t, `INSERT INTO inspection_items (
			id, inspection_id, item_key, description, passed, notes, resolution_status
		) VALUES ($1,$2,'fan','fan check',false,'pending dispute','disputed')`,
			itemID, inspID)

		path := "/api/manager/inspections/items/" + itemID.String() + "/resolve"
		payload := map[string]string{"status": "upheld"}
		forgedHeaders := map[string]string{"X-Property-ID": propA.propID.String()}

		code, body := h.call(t, http.MethodPost, path, propA.tenantTok, nil, payload)
		assertDenied(t, "tenant denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propA.lowManagerTok, nil, payload)
		assertDenied(t, "unprivileged manager denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, nil, payload)
		assertDenied(t, "foreign manager denied", code, body, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, forgedHeaders, payload)
		assertDenied(t, "foreign manager forged header denied", code, body, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		code, body = h.call(t, http.MethodPost, "/api/manager/inspections/items/"+uuid.NewString()+"/resolve", propA.managerTok, nil, payload)
		assertDenied(t, "unknown item denied", code, body, http.StatusNotFound, http.StatusBadRequest)

		if got := h.queryString(t, `SELECT resolution_status FROM inspection_items WHERE id = $1`, itemID); got != "disputed" {
			t.Fatalf("inspection_item mutated after rejected resolves: got %q, want disputed", got)
		}

		// Positive control.
		code, body = h.call(t, http.MethodPost, path, propA.managerTok, nil, payload)
		if code != http.StatusOK {
			t.Fatalf("authorized manager resolve inspection item: got %d, want 200 (body=%s)", code, string(body))
		}
		if got := h.queryString(t, `SELECT resolution_status FROM inspection_items WHERE id = $1`, itemID); got != "upheld" {
			t.Fatalf("inspection_item status after authorized resolve: got %q, want upheld", got)
		}
	})

	for _, tc := range []struct {
		name      string
		routeBase string
	}{
		{"POST /api/manager/hazards/:id/resolve", "/api/manager/hazards/"},
		{"POST /api/manager/complaints/:id/resolve", "/api/manager/complaints/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hazardID := uuid.New()
			h.exec(t, `INSERT INTO hazards (
				id, property_id, reported_by_tenant_id, category, description, status, points_awarded, created_at
			) VALUES ($1,$2,$3,'safety','idor hazard','open',false,NOW())`,
				hazardID, propA.propID, propA.tenantID)

			path := tc.routeBase + hazardID.String() + "/resolve"
			payload := map[string]string{"status": "resolved"}
			forgedHeaders := map[string]string{"X-Property-ID": propA.propID.String()}

			code, body := h.call(t, http.MethodPost, path, propA.tenantTok, nil, payload)
			assertDenied(t, "tenant denied", code, body, http.StatusForbidden)
			code, body = h.call(t, http.MethodPost, path, propA.lowManagerTok, nil, payload)
			assertDenied(t, "unprivileged manager denied", code, body, http.StatusForbidden)
			code, body = h.call(t, http.MethodPost, path, propB.managerTok, nil, payload)
			assertDenied(t, "foreign manager denied", code, body, http.StatusNotFound, http.StatusForbidden)
			code, body = h.call(t, http.MethodPost, path, propB.managerTok, forgedHeaders, payload)
			assertDenied(t, "foreign manager forged header denied", code, body, http.StatusNotFound, http.StatusForbidden)
			code, body = h.call(t, http.MethodPost, tc.routeBase+uuid.NewString()+"/resolve", propA.managerTok, nil, payload)
			assertDenied(t, "unknown hazard denied", code, body, http.StatusNotFound)

			if got := h.queryString(t, `SELECT status FROM hazards WHERE id = $1`, hazardID); got != "open" {
				t.Fatalf("hazard mutated after rejected resolves: got %q, want open", got)
			}

			// Positive control.
			code, body = h.call(t, http.MethodPost, path, propA.managerTok, nil, payload)
			if code != http.StatusOK {
				t.Fatalf("authorized manager resolve %s: got %d, want 200 (body=%s)", tc.name, code, string(body))
			}
			if got := h.queryString(t, `SELECT status FROM hazards WHERE id = $1`, hazardID); got != "resolved" {
				t.Fatalf("hazard status after authorized resolve: got %q, want resolved", got)
			}
		})
	}

	// Seed a paid due + gateway payment + initiated refund on Property A for the 3 refund routes.
	// Enable manager refunds in property_onboarding_settings so positive controls exercise the full path.
	h.exec(t, `INSERT INTO property_onboarding_settings (property_id, allow_manager_refunds)
		VALUES ($1, true)
		ON CONFLICT (property_id) DO UPDATE SET allow_manager_refunds = true`,
		propA.propID)
	dueA := uuid.New()
	payA := uuid.New()
	refundA := uuid.New()
	refundReference := "RF" + uuid.New().String()[:8]
	orderID := "order_idor_" + uuid.New().String()
	now := time.Now().UTC()
	h.exec(t, `INSERT INTO dues (id, property_id, tenant_id, due_code, kind, status, amount, original_amount, period_start, period_end, due_date)
		VALUES ($1,$2,$3,$4,'rent','paid',100000,100000,$5,$6,$7)`,
		dueA, propA.propID, propA.tenantID, "D"+uuid.New().String()[:7], now, now.AddDate(0, 1, 0), now)
	h.exec(t, `INSERT INTO payments (id, property_id, due_id, tenant_id, amount, provider, provider_payment_id, cf_payment_id, matched_by, recorded_by, matched_at, provider_payment_at, is_unapplied, created_at)
		VALUES ($1,$2,$3,$4,100000,'cashfree',$5,$5,'cashfree',$6,NOW(),NOW(),false,NOW())`,
		payA, propA.propID, dueA, propA.tenantID, "CF"+uuid.New().String()[:10], propA.ownerID)
	// Insert gateway_refunds and its matching refund_allocations inside one transaction
	// so the DEFERRABLE INITIALLY DEFERRED trg_refund_allocation_sum_guard passes at commit.
	seedCtx, seedCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer seedCancel()
	if err := postgres.WithinTx(seedCtx, h.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(seedCtx, `INSERT INTO gateway_refunds (
			id, payment_id, property_id, provider, refund_reference, idempotency_key,
			amount_paise, status, source, initiated_by, reason, raw_response, created_at, updated_at
		) VALUES ($1,$2,$3,'cashfree',$4,$5,10000,'pending','owner',$6,'idor cancel test',jsonb_build_object('order_id',$7::text),NOW(),NOW())`,
			refundA, payA, propA.propID, refundReference, "IDEM-"+uuid.NewString(), propA.ownerID, orderID); err != nil {
			return err
		}
		_, err := tx.Exec(seedCtx, `INSERT INTO refund_allocations (refund_id, due_id, amount_paise, created_at)
			VALUES ($1,$2,10000,NOW())`, refundA, dueA)
		return err
	}); err != nil {
		t.Fatalf("seed gateway_refund + refund_allocation: %v", err)
	}

	t.Run("GET /api/manager/payments/:id/refunds", func(t *testing.T) {
		path := "/api/manager/payments/" + payA.String() + "/refunds"
		forgedHeaders := map[string]string{"X-Property-ID": propA.propID.String()}

		code, body := h.call(t, http.MethodGet, path, propA.tenantTok, nil, nil)
		assertDenied(t, "tenant denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodGet, path, propA.lowManagerTok, nil, nil)
		assertDenied(t, "unprivileged manager denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodGet, path, propB.managerTok, nil, nil)
		assertDenied(t, "foreign manager denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodGet, path, propB.managerTok, forgedHeaders, nil)
		assertDenied(t, "foreign manager forged header denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodGet, "/api/manager/payments/"+uuid.NewString()+"/refunds", propA.managerTok, nil, nil)
		assertDenied(t, "unknown payment denied", code, body, http.StatusNotFound)

		// Positive control.
		code, body = h.call(t, http.MethodGet, path, propA.managerTok, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("authorized manager get refunds: got %d, want 200 (body=%s)", code, string(body))
		}
	})

	t.Run("POST /api/manager/payments/:id/refund/requests", func(t *testing.T) {
		path := "/api/manager/payments/" + payA.String() + "/refund/requests"
		payload := map[string]any{"amount_paise": 5000, "reason": "tenant adjustment"}
		reqHeaders := func(extra map[string]string) map[string]string {
			m := map[string]string{"Idempotency-Key": "idor-ref-" + uuid.NewString()}
			for k, v := range extra {
				m[k] = v
			}
			return m
		}

		code, body := h.call(t, http.MethodPost, path, propA.tenantTok, reqHeaders(nil), payload)
		assertDenied(t, "tenant denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propA.lowManagerTok, reqHeaders(nil), payload)
		assertDenied(t, "unprivileged manager denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, reqHeaders(nil), payload)
		assertDenied(t, "foreign manager denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, reqHeaders(map[string]string{"X-Property-ID": propA.propID.String()}), payload)
		assertDenied(t, "foreign manager forged header denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, "/api/manager/payments/"+uuid.NewString()+"/refund/requests", propA.managerTok, reqHeaders(nil), payload)
		assertDenied(t, "unknown payment denied", code, body, http.StatusNotFound)

		if n := h.queryInt(t, `SELECT COUNT(*) FROM refund_approval_requests WHERE payment_id = $1`, payA); n != 0 {
			t.Fatalf("refund_approval_requests created by rejected requests: count=%d, want 0", n)
		}

		// Positive control: authorized manager A creates a refund approval request on Property A.
		code, body = h.call(t, http.MethodPost, path, propA.managerTok, reqHeaders(nil), payload)
		if code != http.StatusCreated && code != http.StatusOK {
			t.Fatalf("authorized manager create refund request: got %d, want 201/200 (body=%s)", code, string(body))
		}
		if n := h.queryInt(t, `SELECT COUNT(*) FROM refund_approval_requests WHERE payment_id = $1 AND property_id = $2`, payA, propA.propID); n != 1 {
			t.Fatalf("refund_approval_requests count after authorized request: got %d, want 1", n)
		}
	})

	t.Run("POST /api/manager/payments/:id/refunds/:refund_id/cancel", func(t *testing.T) {
		path := fmt.Sprintf("/api/manager/payments/%s/refunds/%s/cancel", payA, refundA)
		payload := map[string]string{
			"reason": "duplicate refund request",
			"otp":    "123456",
		}
		h.stepUpAuth.expectedPurpose = paymentRefundPurpose(payA)
		forgedHeaders := map[string]string{"X-Property-ID": propA.propID.String()}

		code, body := h.call(t, http.MethodPost, path, propA.tenantTok, nil, payload)
		assertDenied(t, "tenant denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propA.lowManagerTok, nil, payload)
		assertDenied(t, "unprivileged manager denied", code, body, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, nil, payload)
		assertDenied(t, "foreign manager denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, path, propB.managerTok, forgedHeaders, payload)
		assertDenied(t, "foreign manager forged header denied", code, body, http.StatusNotFound, http.StatusForbidden)
		code, body = h.call(t, http.MethodPost, fmt.Sprintf("/api/manager/payments/%s/refunds/%s/cancel", uuid.NewString(), refundA), propA.managerTok, nil, payload)
		assertDenied(t, "mismatched payment_id denied", code, body, http.StatusNotFound, http.StatusForbidden)

		if got := h.queryString(t, `SELECT status FROM gateway_refunds WHERE id = $1`, refundA); got != "pending" {
			t.Fatalf("gateway_refund mutated after rejected cancels: status=%q, want pending", got)
		}
		if h.cashfree.cancelCalls != 0 {
			t.Fatalf("Cashfree cancellation called for rejected requests: got %d calls, want 0", h.cashfree.cancelCalls)
		}
		if h.stepUpAuth.verified {
			t.Fatal("step-up OTP verified for a rejected request")
		}

		// Positive control: authorized manager A cancels an eligible pending refund on Property A.
		code, body = h.call(t, http.MethodPost, path, propA.managerTok, nil, payload)
		if code != http.StatusOK {
			t.Fatalf("authorized manager cancel refund: got %d, want 200 (body=%s)", code, string(body))
		}
		if got := h.queryString(t, `SELECT status FROM gateway_refunds WHERE id = $1`, refundA); got != "cancelled" {
			t.Fatalf("gateway_refund status after authorized cancel: got %q, want cancelled", got)
		}
		if !h.stepUpAuth.verified || h.stepUpAuth.expectedPurpose != paymentRefundPurpose(payA) {
			t.Fatalf("payment-bound step-up was not verified: verified=%v purpose=%q", h.stepUpAuth.verified, h.stepUpAuth.expectedPurpose)
		}
		if h.cashfree.cancelCalls != 1 || h.cashfree.lastOrderID != orderID || h.cashfree.lastRefundID != refundReference {
			t.Fatalf("Cashfree cancellation binding mismatch: calls=%d order_id=%q refund_id=%q", h.cashfree.cancelCalls, h.cashfree.lastOrderID, h.cashfree.lastRefundID)
		}
	})
}
