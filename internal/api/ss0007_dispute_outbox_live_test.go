package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestSS0007_CashfreeDisputeWebhook_OutboxPersistence_LivePG verifies that
// handleDisputeWebhook (POST /webhooks/cashfree) binds property scope before
// WithinTx so processed_webhook_events and outbox_events persist atomically
// under pgapp_app FORCE ROW LEVEL SECURITY, and duplicate deliveries suppress
// without duplicating outbox events.
func TestSS0007_CashfreeDisputeWebhook_OutboxPersistence_LivePG(t *testing.T) {
	if testing.Short() {
		testutil.FailOnSkipIfDBRequired(t, "skipping live postgres test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v)", err)
		return
	}
	defer pool.Close()

	if err := testutil.ValidateLiveTestPool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	orderID := "ord_ss0007_disp_" + uuid.NewString()[:8]
	disputeID := "disp_ss0007_" + uuid.NewString()[:8]
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'SS0007 Dispute Prop', '12 Dispute Rd', $2, 'disp7@upi', 'Dispute Owner', $3, $4)
	`, propID, fmt.Sprintf("+91965%07d", base%10000000), fmt.Sprintf("disp7-%s@test.com", propID.String()[:6]), "DP"+propID.String()[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'SS0007 Dispute Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+91865%07d", (base+1)%10000000)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dues (id, property_id, tenant_id, due_code, kind, amount, original_amount, period_start, period_end, due_date, status)
		VALUES ($1, $2, $3, $4, 'rent', 100000, 100000, '2026-12-01', '2026-12-31', '2026-12-05', 'paid')
	`, dueID, propID, tenantID, "D7"+dueID.String()[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intents (id, property_id, due_id, provider, provider_order_id, amount_paise, status)
		VALUES ($1, $2, $3, 'cashfree', $4, 100000, 'paid')
	`, intentID, propID, dueID, orderID); err != nil {
		t.Fatalf("seed payment_intent: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_intent_dues (payment_intent_id, due_id, amount_paise)
		VALUES ($1, $2, 100000)
	`, intentID, dueID); err != nil {
		t.Fatalf("seed payment_intent_dues: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = postgres.WithinMaintTx(cleanCtx, pool, "ss0007_dispute_cleanup", func(tx pgx.Tx) error {
			_, _ = tx.Exec(cleanCtx, `DELETE FROM outbox_events WHERE property_id = $1`, propID)
			return nil
		})
		_, _ = pool.Exec(cleanCtx, `DELETE FROM processed_webhook_events WHERE provider = 'cashfree' AND event_type = 'DISPUTE_STATUS' AND provider_reference_id = $1`, disputeID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM webhook_events WHERE raw_payload::text LIKE '%' || $1 || '%'`, disputeID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intent_dues WHERE payment_intent_id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM payment_intents WHERE id = $1`, intentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM dues WHERE id = $1`, dueID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	gin.SetMode(gin.TestMode)
	const secret = "whsec_live_ss0007_dispute"
	payRepo := postgres.NewPaymentRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	h := &Handlers{Deps: Deps{
		Pool:                pool,
		CashfreeSecret:      secret,
		GatewayPaymentRepo:  payRepo,
		WebhookIntentLookup: intentRepo,
		WebhookDueLookup:    dueRepo,
		WebhookToleranceSec: 300,
	}}
	r := gin.New()
	r.POST("/webhooks/cashfree", h.CashfreeWebhook)

	postDispute := func() *httptest.ResponseRecorder {
		body := fmt.Sprintf(
			`{"type":"DISPUTE_CREATED_WEBHOOK","data":{"dispute":{"dispute_id":%q,"dispute_type":"CHARGEBACK","dispute_status":"CREATED","dispute_amount":1000.00,"reason_code":"10.4","reason_description":"Fraudulent transaction","respond_by":"2027-01-15T00:00:00Z"},"order_details":{"order_id":%q,"cf_payment_id":"99887766"}}}`,
			disputeID, orderID,
		)
		ts := fmt.Sprintf("%d", time.Now().Unix())
		sig := signTestHMAC(secret, ts+body)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-webhook-timestamp", ts)
		req.Header.Set("x-webhook-signature", sig)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. First delivery MUST persist processed_webhook_events + outbox_events under pgapp_app RLS.
	// On 6f8f7fe (before fix), WithinTx omits requestscope.WithPropertyID(ctx, propID) and fails with HTTP 503 / SQLSTATE 42501.
	w1 := postDispute()
	if w1.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 OK for dispute webhook, got %d body=%s", w1.Code, w1.Body.String())
	}

	var processedCnt int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM processed_webhook_events
		WHERE provider = 'cashfree'
		  AND event_type = 'DISPUTE_STATUS'
		  AND provider_reference_id = $1
		  AND event_status = 'CREATED'
	`, disputeID).Scan(&processedCnt); err != nil {
		t.Fatalf("query processed_webhook_events: %v", err)
	}
	if processedCnt != 1 {
		t.Fatalf("expected 1 processed_webhook_events row, got %d", processedCnt)
	}

	// Read outbox_events via pgapp_app scoped WithinTx to verify property-scoped RLS visibility.
	scopedCtx := requestscope.WithPropertyID(ctx, propID)
	var outboxCnt int
	var gotTenantID *uuid.UUID
	var gotEventType string
	if err := postgres.WithinTx(scopedCtx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(scopedCtx, `
			SELECT COUNT(*)
			FROM outbox_events
			WHERE property_id = $1 AND event_type = $2
		`, propID, string(domain.EvtPaymentDisputed)).Scan(&outboxCnt); err != nil {
			return err
		}
		if outboxCnt == 1 {
			return tx.QueryRow(scopedCtx, `
				SELECT event_type, tenant_id
				FROM outbox_events
				WHERE property_id = $1 AND event_type = $2
				LIMIT 1
			`, propID, string(domain.EvtPaymentDisputed)).Scan(&gotEventType, &gotTenantID)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify outbox_events under pgapp_app RLS: %v", err)
	}
	if outboxCnt != 1 {
		t.Fatalf("expected 1 outbox_events row for property %s, got %d", propID, outboxCnt)
	}
	if gotEventType != string(domain.EvtPaymentDisputed) || gotTenantID == nil || *gotTenantID != tenantID {
		t.Fatalf("unexpected outbox row: event_type=%q tenant_id=%v (want %s / %s)", gotEventType, gotTenantID, domain.EvtPaymentDisputed, tenantID)
	}

	// 2. Duplicate delivery MUST return HTTP 200 OK and NOT create a second outbox row.
	w2 := postDispute()
	if w2.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 OK for duplicate dispute webhook, got %d body=%s", w2.Code, w2.Body.String())
	}

	var outboxCntAfterDup int
	if err := postgres.WithinTx(scopedCtx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(scopedCtx, `
			SELECT COUNT(*)
			FROM outbox_events
			WHERE property_id = $1 AND event_type = $2
		`, propID, string(domain.EvtPaymentDisputed)).Scan(&outboxCntAfterDup)
	}); err != nil {
		t.Fatalf("re-count outbox_events after duplicate: %v", err)
	}
	if outboxCntAfterDup != 1 {
		t.Fatalf("duplicate dispute webhook created extra outbox rows: got %d, want 1", outboxCntAfterDup)
	}
}
