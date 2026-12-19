package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

// C2-03 Batch 2B-01 (Payments & Unapplied Receipts, 9 routes) + Batch 2B-02
// (Refunds, 11 routes) — 20 live PostgreSQL owner IDOR & mutation-protection tests.
func TestIDORBatch2B_OwnerPaymentsAndRefunds_LivePG(t *testing.T) {
	h := newOwnerIDORHarness(t)
	propA := h.seedProperty(t, "P2B-A")
	propB := h.seedProperty(t, "P2B-B")

	// Seed shared Property A due, payment, unapplied receipt, payment report,
	// gateway refund, and refund approval request fixtures.
	dueA := uuid.New()
	payA := uuid.New()
	unappliedPayA := uuid.New()
	reportA := uuid.New()
	refundA := uuid.New()
	refundReqA := uuid.New()
	orderIDA := "ORD-IDOR-" + uuid.New().String()[:8]
	refundRefA := "REF-IDOR-" + uuid.New().String()[:8]
	now := time.Now().UTC()

	h.exec(t, `INSERT INTO dues (id, property_id, tenant_id, due_code, kind, status, amount, original_amount, period_start, period_end, due_date)
		VALUES ($1,$2,$3,$4,'rent','paid',100000,100000,$5,$6,$7)`,
		dueA, propA.propID, propA.tenantID, "D"+uuid.New().String()[:7],
		now.AddDate(0, -1, 0), now, now)

	h.exec(t, `INSERT INTO payments (id, property_id, due_id, tenant_id, amount, provider, provider_payment_id, cf_payment_id, matched_by, recorded_by, matched_at, provider_payment_at, is_unapplied, created_at)
		VALUES ($1,$2,$3,$4,100000,'cashfree',$5,$5,'cashfree',$6,NOW(),NOW(),false,NOW())`,
		payA, propA.propID, dueA, propA.tenantID, "CF"+uuid.New().String()[:10], propA.ownerID)

	h.exec(t, `INSERT INTO payments (id, property_id, due_id, tenant_id, amount, provider, provider_payment_id, cf_payment_id, matched_by, recorded_by, matched_at, provider_payment_at, is_unapplied, created_at)
		VALUES ($1,$2,NULL,$3,50000,'cashfree',$4,$4,'cashfree',$5,NOW(),NOW(),true,NOW())`,
		unappliedPayA, propA.propID, propA.tenantID, "CFU"+uuid.New().String()[:10], propA.ownerID)

	h.exec(t, `INSERT INTO payment_reports (id, property_id, due_id, tenant_id, amount, upi_txn_id, status, reported_by, created_at)
		VALUES ($1,$2,$3,$4,100000,$5,'pending_review',$6,NOW())`,
		reportA, propA.propID, dueA, propA.tenantID, "UPI"+uuid.New().String()[:10], propA.tenantUserID)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := postgres.WithinTx(ctx, h.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO gateway_refunds (
			id, payment_id, property_id, provider, refund_reference, idempotency_key,
			amount_paise, status, source, initiated_by, reason, raw_response, created_at, updated_at
		) VALUES ($1,$2,$3,'cashfree',$4,$5,10000,'pending','owner',$6,'idor owner refund',jsonb_build_object('order_id',$7::text),NOW(),NOW())`,
			refundA, payA, propA.propID, refundRefA, "IDEM-"+uuid.NewString(), propA.ownerID, orderIDA); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO refund_allocations (refund_id, due_id, amount_paise, created_at)
			VALUES ($1,$2,10000,NOW())`, refundA, dueA)
		return err
	}); err != nil {
		t.Fatalf("seed gateway_refund + allocation: %v", err)
	}

	h.exec(t, `INSERT INTO refund_approval_requests (
		id, property_id, payment_id, tenant_id, amount_paise, reason, idempotency_key,
		requested_by, requested_by_role, status, required_approvals, material_hash,
		approvals, created_at, updated_at
	) VALUES ($1,$2,$3,$4,10000,'idor approval check',$5,$6,'owner','pending',1,'idor-hash','[]'::jsonb,NOW(),NOW())`,
		refundReqA, propA.propID, payA, propA.tenantID, "RAR-"+uuid.NewString(), propA.ownerID)

	// --- Batch 2B-01: Payments & Unapplied Receipts (9 routes) ---
	t.Run("2B-01 POST /api/owner/payments/orders/:order_id/verify", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/orders/"+orderIDA+"/verify", propA, propB, nil, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
	})

	t.Run("2B-01 POST /api/owner/dues/:id/token", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/dues/"+dueA.String()+"/token", propA, propB, nil)
		code, body := h.call(t, http.MethodPost, "/api/owner/dues/"+uuid.NewString()+"/token", propA.ownerTok, nil, nil)
		if code != http.StatusNotFound {
			t.Fatalf("unknown due token: got %d, want 404 (body=%s)", code, string(body))
		}
	})

	t.Run("2B-01 POST /api/owner/payment-reports/:id/confirm", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payment-reports/"+reportA.String()+"/confirm", propA, propB, nil)
		if got := h.queryString(t, `SELECT status FROM payment_reports WHERE id = $1`, reportA); got != "pending_review" {
			t.Fatalf("payment_report mutated after rejected confirms: status=%q", got)
		}
	})

	t.Run("2B-01 POST /api/owner/payment-reports/:id/reject", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payment-reports/"+reportA.String()+"/reject", propA, propB, map[string]string{"note": "foreign"})
		if got := h.queryString(t, `SELECT status FROM payment_reports WHERE id = $1`, reportA); got != "pending_review" {
			t.Fatalf("payment_report mutated after rejected rejects: status=%q", got)
		}
	})

	t.Run("2B-01 GET /api/owner/payments/unapplied-receipts/:id", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/payments/unapplied-receipts/"+unappliedPayA.String(), propA, propB, nil)
		code, body := h.call(t, http.MethodGet, "/api/owner/payments/unapplied-receipts/"+uuid.NewString(), propA.ownerTok, nil, nil)
		if code != http.StatusNotFound {
			t.Fatalf("unknown unapplied receipt: got %d, want 404 (body=%s)", code, string(body))
		}
	})

	t.Run("2B-01 POST /api/owner/payments/unapplied-receipts/:id/credit", func(t *testing.T) {
		payload := map[string]any{"tenant_id": propA.tenantID.String(), "note": "foreign credit", "idempotency_key": "idor-cred-" + uuid.NewString()}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/unapplied-receipts/"+unappliedPayA.String()+"/credit", propA, propB, payload)
		if got := h.queryString(t, `SELECT is_unapplied::text FROM payments WHERE id = $1`, unappliedPayA); got != "true" {
			t.Fatalf("unapplied payment mutated after rejected credits: is_unapplied=%q", got)
		}
	})

	t.Run("2B-01 POST /api/owner/payments/unapplied-receipts/:id/refund/request-otp", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/unapplied-receipts/"+unappliedPayA.String()+"/refund/request-otp", propA, propB, nil)
	})

	t.Run("2B-01 POST /api/owner/payments/unapplied-receipts/:id/refund", func(t *testing.T) {
		payload := map[string]any{"otp": "123456", "reason": "foreign refund"}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/unapplied-receipts/"+unappliedPayA.String()+"/refund", propA, propB, payload, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if got := h.queryInt(t, `SELECT COUNT(*) FROM gateway_refunds WHERE payment_id = $1`, unappliedPayA); got != 0 {
			t.Fatalf("refund created for unapplied payment after rejected calls: count=%d", got)
		}
	})

	t.Run("2B-01 POST /api/owner/payments/:id/correct", func(t *testing.T) {
		payload := map[string]any{"amount": 90000, "reason": "foreign correction"}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/"+payA.String()+"/correct", propA, propB, payload, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if got := h.queryInt(t, `SELECT amount FROM payments WHERE id = $1`, payA); got != 100000 {
			t.Fatalf("payment amount mutated after rejected corrections: got %d, want 100000", got)
		}
	})

	// --- Batch 2B-02: Refunds (11 routes) ---
	t.Run("2B-02 POST /api/owner/payments/:id/refund", func(t *testing.T) {
		payload := map[string]any{"amount": 10000, "reason": "foreign refund", "otp": "123456"}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/"+payA.String()+"/refund", propA, propB, payload, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if got := h.queryInt(t, `SELECT COUNT(*) FROM gateway_refunds WHERE payment_id = $1`, payA); got != 1 {
			t.Fatalf("gateway_refunds count mutated after rejected refund: got %d, want 1", got)
		}
	})

	t.Run("2B-02 POST /api/owner/payments/:id/refund/requests", func(t *testing.T) {
		path := "/api/owner/payments/" + payA.String() + "/refund/requests"
		payload := map[string]any{"amount_paise": 10000, "reason": "foreign req"}
		idemHdr := map[string]string{"Idempotency-Key": "idor-rr-" + uuid.NewString()}
		code, rb := h.call(t, http.MethodPost, path, "", idemHdr, payload)
		if code != http.StatusUnauthorized {
			t.Fatalf("anonymous denied: got %d, want 401", code)
		}
		code, rb = h.call(t, http.MethodPost, path, propA.tenantTok, idemHdr, payload)
		if code != http.StatusForbidden {
			t.Fatalf("tenant denied: got %d, want 403", code)
		}
		code, rb = h.call(t, http.MethodPost, path, propA.managerTok, idemHdr, payload)
		if code != http.StatusForbidden {
			t.Fatalf("manager denied: got %d, want 403", code)
		}
		code, rb = h.call(t, http.MethodPost, path, propB.ownerTok, idemHdr, payload)
		if code != http.StatusNotFound && code != http.StatusForbidden {
			t.Fatalf("foreign owner denied: got %d, want 403/404 (body=%s)", code, string(rb))
		}
		code, rb = h.call(t, http.MethodPost, path, propB.ownerTok, map[string]string{"Idempotency-Key": "idor-rr-f-" + uuid.NewString(), "X-Property-ID": propA.propID.String()}, payload)
		if code != http.StatusNotFound && code != http.StatusForbidden {
			t.Fatalf("foreign owner forged header denied: got %d, want 403/404 (body=%s)", code, string(rb))
		}
		if got := h.queryInt(t, `SELECT COUNT(*) FROM refund_approval_requests WHERE payment_id = $1`, payA); got != 1 {
			t.Fatalf("refund_approval_requests count mutated: got %d, want 1", got)
		}
	})

	t.Run("2B-02 GET /api/owner/payments/:id/refund/requests", func(t *testing.T) {
		path := "/api/owner/payments/" + payA.String() + "/refund/requests"
		code, rb := h.call(t, http.MethodGet, path, propB.ownerTok, nil, nil)
		// Handler scopes list by caller's property_id and returns an empty list (never Property A's rows).
		if code != http.StatusNotFound && code != http.StatusForbidden {
			if code != http.StatusOK || string(rb) != `{"refund_requests":[]}` {
				t.Fatalf("foreign owner list refund requests leaked data: got %d body=%s", code, string(rb))
			}
		}
		code, rb = h.call(t, http.MethodGet, path, propA.tenantTok, nil, nil)
		if code != http.StatusForbidden {
			t.Fatalf("tenant denied: got %d, want 403", code)
		}
		code, rb = h.call(t, http.MethodGet, path, propA.managerTok, nil, nil)
		if code != http.StatusForbidden {
			t.Fatalf("manager denied: got %d, want 403", code)
		}
	})

	t.Run("2B-02 GET /api/owner/refund-requests/:id", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/refund-requests/"+refundReqA.String(), propA, propB, nil)
	})

	t.Run("2B-02 POST /api/owner/refund-requests/:id/approve", func(t *testing.T) {
		payload := map[string]any{"otp": "123456", "decision_note": "foreign approve"}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/refund-requests/"+refundReqA.String()+"/approve", propA, propB, payload, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if got := h.queryString(t, `SELECT status FROM refund_approval_requests WHERE id = $1`, refundReqA); got != "pending" {
			t.Fatalf("refund request mutated after rejected approves: status=%q", got)
		}
	})

	t.Run("2B-02 POST /api/owner/refund-requests/:id/reject", func(t *testing.T) {
		payload := map[string]any{"decision_note": "foreign reject"}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/refund-requests/"+refundReqA.String()+"/reject", propA, propB, payload)
		if got := h.queryString(t, `SELECT status FROM refund_approval_requests WHERE id = $1`, refundReqA); got != "pending" {
			t.Fatalf("refund request mutated after rejected rejects: status=%q", got)
		}
	})

	t.Run("2B-02 GET /api/owner/payments/:id/refunds", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/payments/"+payA.String()+"/refunds", propA, propB, nil)
	})

	t.Run("2B-02 GET /api/owner/payments/:id/refunds/:refund_id/provider-status", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodGet, "/api/owner/payments/"+payA.String()+"/refunds/"+refundA.String()+"/provider-status", propA, propB, nil)
	})

	t.Run("2B-02 POST /api/owner/payments/:id/refund/request-otp", func(t *testing.T) {
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/"+payA.String()+"/refund/request-otp", propA, propB, nil)
	})

	t.Run("2B-02 POST /api/owner/payments/:id/refunds/:refund_id/cancel", func(t *testing.T) {
		payload := map[string]any{"otp": "123456"}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/"+payA.String()+"/refunds/"+refundA.String()+"/cancel", propA, propB, payload, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if got := h.queryString(t, `SELECT status FROM gateway_refunds WHERE id = $1`, refundA); got != "pending" {
			t.Fatalf("gateway_refund mutated after rejected cancels: status=%q", got)
		}
	})

	t.Run("2B-02 POST /api/owner/payments/:id/refunds/:refund_id/resolve-review", func(t *testing.T) {
		payload := map[string]any{"resolution": "confirm_cancelled", "note": "foreign"}
		assertOwnerIDORMatrix(t, h, http.MethodPost, "/api/owner/payments/"+payA.String()+"/refunds/"+refundA.String()+"/resolve-review", propA, propB, payload, http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest)
		if got := h.queryString(t, `SELECT status FROM gateway_refunds WHERE id = $1`, refundA); got != "pending" {
			t.Fatalf("gateway_refund mutated after rejected resolve-review: status=%q", got)
		}
	})
}
