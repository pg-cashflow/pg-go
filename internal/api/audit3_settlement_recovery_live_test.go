package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/finance"
	"github.com/pg-cashflow/pg-go/internal/jobs"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

type toggleOrderSettlementFetcher struct {
	fail bool
	recs map[string][]cashfree.OrderSettlementRecord
}

func (f *toggleOrderSettlementFetcher) GetOrderSettlements(_ context.Context, orderID string) ([]cashfree.OrderSettlementRecord, error) {
	if f.fail {
		return nil, errors.New("simulated transient cashfree outage")
	}
	recs, ok := f.recs[orderID]
	if !ok {
		return nil, cashfree.ErrSettlementNotFound
	}
	return recs, nil
}

func TestAudit3_Live_IndependentSettlementRecoveryAfterProcessedWebhook(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live database test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	defer pool.Close()

	ownerID := uuid.New()
	propID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	intentID := uuid.New()
	orderID := "pg-stlm-rec-" + uuid.New().String()[:8]
	whSecret := "whsec_live_stlm_recovery_32bytes!"
	cfStlmID := "CF_STLM_" + uuid.New().String()[:8]

	_, err = pool.Exec(ctx, `INSERT INTO users (id, name, phone, role, token_version) VALUES ($1, 'Stlm Owner', $2, 'owner', 1)`,
		ownerID, "+919955"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO properties (id, owner_id, name) VALUES ($1, $2, 'Stlm Recovery PG')`, propID, ownerID)
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO tenants (id, property_id, name, phone, status) VALUES ($1, $2, 'Stlm Tenant', $3, 'active')`,
		tenantID, propID, "+919855"+uuid.New().String()[:6])
	if err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO dues (id, property_id, tenant_id, period, due_date, amount_paise, status, type) VALUES ($1, $2, $3, '2026-11', '2026-11-05', 100000, 'paid', 'rent')`,
		dueID, propID, tenantID)
	if err != nil {
		t.Fatalf("seed due: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO payment_intents (id, property_id, due_id, tenant_id, provider, provider_order_id, amount_paise, status, expires_at) VALUES ($1, $2, $3, $4, 'cashfree', $5, 100000, 'paid', NOW() + interval '1 hour')`,
		intentID, propID, dueID, tenantID, orderID)
	if err != nil {
		t.Fatalf("seed payment_intent: %v", err)
	}

	payRepo := postgres.NewPaymentRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	intentRepo := postgres.NewPaymentIntentRepo(pool)
	finRepo := postgres.NewFinanceRepo(pool)
	finSvc := finance.NewService(finRepo, nil)
	stlmRepo := postgres.NewSettlementRepo(pool)

	fetcher := &toggleOrderSettlementFetcher{
		fail: true,
		recs: map[string][]cashfree.OrderSettlementRecord{
			orderID: {{
				CFSettlementID:     cfStlmID,
				OrderID:            orderID,
				CFPaymentID:        "cfp-" + orderID,
				UTR:                "UTR-REC-1",
				GrossAmountPaise:   100000,
				NetAmountPaise:     98000,
				ServiceChargePaise: 1695,
				ServiceTaxPaise:    305,
				Status:             "SUCCESS",
			}},
		},
	}

	reconciler := finance.NewSettlementReconciler(stlmRepo, intentRepo, dueRepo, payRepo, finSvc)
	reconciler.OrderFetcher = fetcher

	router := NewRouter(Deps{
		JWTSecret:            "live-stlm-recovery-jwt-32-bytes!!",
		CashfreeSecret:       whSecret,
		GatewayPaymentRepo:   payRepo,
		SettlementRepo:       stlmRepo,
		SettlementReconciler: reconciler,
		Pool:                 pool,
	})

	// 1. Settlement webhook arrives while OrderFetcher fails -> batch webhook is still acknowledged and marked processed.
	body := fmt.Sprintf(`{"type":"SETTLEMENT_SUCCESS","event_time":"2026-11-10T10:00:00Z","data":{"settlement":{"settlement_id":%q,"status":"SUCCESS","payment_amount":1000.0,"amount_settled":980.0,"service_charge":16.95,"service_tax":3.05,"adjustment":0.0,"utr":"UTR-REC-1"}}}`, cfStlmID)
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/cashfree/settlements", bytes.NewBufferString(body))
	req.Header.Set("x-webhook-timestamp", ts)
	req.Header.Set("x-webhook-signature", sign(whSecret, ts+body))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("settlement webhook status=%d body=%s", w.Code, w.Body.String())
	}

	// Confirm processed_webhook_events has the SETTLEMENT event recorded.
	processed, err := payRepo.HasProcessedEvent(ctx, "cashfree", "SETTLEMENT", cfStlmID, "")
	if err != nil || !processed {
		t.Fatalf("expected SETTLEMENT webhook marked processed, got processed=%v err=%v", processed, err)
	}

	// Confirm no order-level journal entry exists yet.
	var preJournalCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM financial_journal_entries WHERE property_id = $1 AND source_type = 'gateway_settlement'`, propID).Scan(&preJournalCount); err != nil {
		t.Fatalf("count pre-recovery journals: %v", err)
	}
	if preJournalCount != 0 {
		t.Fatalf("expected 0 gateway_settlement journal lines before recovery, got %d", preJournalCount)
	}

	// 2. Independently run CashfreePollJob after Cashfree order-settlement API recovers.
	fetcher.fail = false
	pollJob := &jobs.CashfreePollJob{
		SettlementSyncer: reconciler,
	}
	if err := pollJob.Run(ctx); err != nil {
		t.Fatalf("CashfreePollJob.Run: %v", err)
	}

	// Confirm balanced gateway_settlement journal lines were posted for propID.
	var postJournalCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM financial_journal_entries WHERE property_id = $1 AND source_type = 'gateway_settlement'`, propID).Scan(&postJournalCount); err != nil {
		t.Fatalf("count post-recovery journals: %v", err)
	}
	if postJournalCount == 0 {
		t.Fatalf("expected gateway_settlement journal lines recovered independently after processed webhook")
	}
}
