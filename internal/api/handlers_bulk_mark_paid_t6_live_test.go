package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/payment"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestBulkMarkPaid_ReplicaBRetryDurableReplay_LivePG covers Matrix #14:
// Replica A commits POST /api/owner/dues/bulk-mark-paid/confirm; a completely fresh
// Replica B (independent BulkCashService, Handlers, and Gin engine sharing only PostgreSQL)
// receives the retried Confirm with the same Idempotency-Key and returns the exact durable
// 200 OK response with zero duplicate financial execution.
func TestBulkMarkPaid_ReplicaBRetryDurableReplay_LivePG(t *testing.T) {
	pool := openBulkAPILivePool(t)
	ctx := context.Background()
	gin.SetMode(gin.TestMode)

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	n := time.Now().UnixNano() % 1000000
	ownerPhone := fmt.Sprintf("+9168%08d", n%100000000)
	tenantPhone := fmt.Sprintf("+9169%08d", (n+1)%100000000)

	t.Cleanup(func() {
		cleanupBulkAPILiveFixtures(t, pool, []uuid.UUID{propID}, []uuid.UUID{ownerID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'rep@upi', 'RepOwner', $4, $5)`,
		propID, "RepProp "+runSuffix, ownerPhone, "rep_"+runSuffix+"@example.com", "RP"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'RepTenant', $3, '401', 90000, 5, 'active')`,
		tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	pStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	pEnd := pStart.AddDate(0, 1, -1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		VALUES ($1, $2, $3, 'rent', 90000, 90000, 'pending', $4, $5, $4, $6)`,
		dueID, propID, tenantID, pStart, pEnd, "RP"+runSuffix[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	baseDSN := testutil.RequireValidatedDB(t, 15*time.Second)
	openNamedPool := func(appName string) *pgxpool.Pool {
		u, err := url.Parse(baseDSN)
		if err != nil {
			t.Fatalf("parse baseDSN: %v", err)
		}
		q := u.Query()
		q.Set("application_name", appName)
		u.RawQuery = q.Encode()
		p, err := postgres.NewPool(ctx, u.String())
		if err != nil {
			t.Fatalf("postgres.NewPool(%s): %v", appName, err)
		}
		t.Cleanup(p.Close)
		return p
	}
	poolA := openNamedPool("bulk-replica-a")
	poolB := openNamedPool("bulk-replica-b")
	var pidA, pidB int32
	if err := poolA.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidA); err != nil {
		t.Fatalf("poolA pg_backend_pid: %v", err)
	}
	if err := poolB.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidB); err != nil {
		t.Fatalf("poolB pg_backend_pid: %v", err)
	}
	if pidA == pidB {
		t.Fatalf("expected distinct PostgreSQL backend PIDs for Replica A and B, both got %d", pidA)
	}
	t.Logf("[#14 independent pools] replica_a_pid=%d replica_b_pid=%d", pidA, pidB)

	jwtSecret := "t6_replica_jwt_secret"
	otpSecret := "t6_replica_otp_secret"
	buildReplica := func(rp *pgxpool.Pool, sms *captureBulkAPISMS) *gin.Engine {
		userRepo := postgres.NewUserRepo(rp)
		authSvc := auth.NewService(
			postgres.NewOTPRepo(rp), userRepo, postgres.NewTenantRepo(rp),
			postgres.NewPropertyRepo(rp), sms, jwtSecret, otpSecret,
		)
		bulkSvc := payment.NewBulkCashService(payment.BulkCashConfig{
			Pool:       rp,
			BulkRepo:   postgres.NewBulkMarkPaidRepo(rp),
			DueRepo:    postgres.NewDueRepo(rp),
			TenantRepo: postgres.NewTenantRepo(rp),
			PayRepo:    postgres.NewPaymentRepo(rp),
			EventRepo:  postgres.NewEventRepo(rp),
			OutboxRepo: postgres.NewOutboxRepo(rp),
			OTP:        authSvc,
		})
		h := &Handlers{Deps: Deps{JWTSecret: jwtSecret, BulkCash: bulkSvc, UserStore: userRepo}}
		r := gin.New()
		g := r.Group("/api/owner", auth.RequireOwner(jwtSecret, nil))
		g.POST("/dues/bulk-mark-paid/preview", h.BulkMarkCashPaidPreview)
		g.POST("/dues/bulk-mark-paid/step-up", h.BulkMarkCashPaidStepUp)
		g.POST("/dues/bulk-mark-paid/confirm", h.BulkMarkCashPaidConfirm)
		return r
	}

	smsA := &captureBulkAPISMS{}
	replicaA := buildReplica(poolA, smsA)
	replicaB := buildReplica(poolB, &captureBulkAPISMS{}) // completely independent pool & instance

	tok, _ := issueTestToken(jwtSecret, &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner, Phone: ownerPhone})
	postTo := func(engine *gin.Engine, path, body, idemKey string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}

	// Replica A: Preview -> StepUp -> Confirm
	wPrev := postTo(replicaA, "/api/owner/dues/bulk-mark-paid/preview", fmt.Sprintf(`{"due_ids":["%s"]}`, dueID), "")
	if wPrev.Code != http.StatusOK {
		t.Fatalf("replica A preview: %d %s", wPrev.Code, wPrev.Body.String())
	}
	var prev payment.BulkPreviewResult
	if err := json.Unmarshal(wPrev.Body.Bytes(), &prev); err != nil {
		t.Fatalf("unmarshal replica A preview: %v", err)
	}

	wStep := postTo(replicaA, "/api/owner/dues/bulk-mark-paid/step-up", fmt.Sprintf(`{"batch_ref":%q,"payload_hash":%q}`, prev.BatchRef, prev.PayloadHash), "")
	if wStep.Code != http.StatusOK || smsA.lastCode == "" {
		t.Fatalf("replica A step-up: %d %s", wStep.Code, wStep.Body.String())
	}

	idemKey := "t6-replica-idem-" + runSuffix
	confBody := fmt.Sprintf(`{"batch_ref":%q,"otp":%q,"note":"replica settlement"}`, prev.BatchRef, smsA.lastCode)
	wA := postTo(replicaA, "/api/owner/dues/bulk-mark-paid/confirm", confBody, idemKey)
	if wA.Code != http.StatusOK {
		t.Fatalf("replica A confirm: %d %s", wA.Code, wA.Body.String())
	}

	// Snapshot side-effect counts after Replica A commits so Replica B replay must add zero duplicates.
	var prePayCnt, preAllocCnt, preLedgerOutboxCnt, preEvCnt, preOutboxCnt int
	if err := poolA.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&prePayCnt); err != nil {
		t.Fatalf("pre-replay count payments: %v", err)
	}
	if err := poolA.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_allocations WHERE due_id = $1`, dueID).Scan(&preAllocCnt); err != nil {
		t.Fatalf("pre-replay count allocations: %v", err)
	}
	if err := poolA.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propID).Scan(&preLedgerOutboxCnt); err != nil {
		t.Fatalf("pre-replay count ledger_outbox_events: %v", err)
	}
	if err := poolA.QueryRow(ctx, `SELECT COUNT(*) FROM public.events WHERE property_id = $1`, propID).Scan(&preEvCnt); err != nil {
		t.Fatalf("pre-replay count events: %v", err)
	}
	if err := poolA.QueryRow(ctx, `SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1`, propID).Scan(&preOutboxCnt); err != nil {
		t.Fatalf("pre-replay count outbox_events: %v", err)
	}

	// Replica B receives retried Confirm (simulating load-balancer retry after lost response)
	wB := postTo(replicaB, "/api/owner/dues/bulk-mark-paid/confirm", confBody, idemKey)
	if wB.Code != http.StatusOK {
		t.Fatalf("replica B retry: %d %s", wB.Code, wB.Body.String())
	}

	if !bytes.Equal(wA.Body.Bytes(), wB.Body.Bytes()) {
		t.Fatalf("durable replay response differs:\nA=%s\nB=%s", wA.Body.String(), wB.Body.String())
	}

	var storedResp []byte
	if err := poolB.QueryRow(ctx, `
		SELECT committed_response_json FROM public.bulk_mark_paid_batches
		WHERE batch_ref = $1 AND idempotency_key = $2`, prev.BatchRef, idemKey).Scan(&storedResp); err != nil {
		t.Fatalf("query committed_response_json: %v", err)
	}
	decodeNumMap := func(raw []byte) (map[string]any, error) {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			return nil, err
		}
		return m, nil
	}
	storedObj, err := decodeNumMap(storedResp)
	if err != nil {
		t.Fatalf("decode stored committed_response_json: %v", err)
	}
	httpObj, err := decodeNumMap(wA.Body.Bytes())
	if err != nil {
		t.Fatalf("decode replica A HTTP response: %v", err)
	}
	normStored, err := json.Marshal(storedObj)
	if err != nil {
		t.Fatalf("marshal normalized stored response: %v", err)
	}
	normHTTP, err := json.Marshal(httpObj)
	if err != nil {
		t.Fatalf("marshal normalized HTTP response: %v", err)
	}
	if !bytes.Equal(normStored, normHTTP) {
		t.Fatalf("stored committed_response_json != HTTP response:\nstored=%s\nhttp=%s", normStored, normHTTP)
	}

	var payCnt, allocCnt, ledgerOutboxCnt, evCnt, outboxCnt int
	if err := poolB.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&payCnt); err != nil || payCnt != 1 || payCnt != prePayCnt {
		t.Fatalf("expected 1 payment (pre=%d) after cross-replica retry, got %d (err=%v)", prePayCnt, payCnt, err)
	}
	if err := poolB.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_allocations WHERE due_id = $1`, dueID).Scan(&allocCnt); err != nil || allocCnt != 1 || allocCnt != preAllocCnt {
		t.Fatalf("expected 1 payment_allocation (pre=%d) after cross-replica retry, got %d (err=%v)", preAllocCnt, allocCnt, err)
	}
	if err := poolB.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propID).Scan(&ledgerOutboxCnt); err != nil || ledgerOutboxCnt != 1 || ledgerOutboxCnt != preLedgerOutboxCnt {
		t.Fatalf("expected 1 ledger_outbox_event (pre=%d) after cross-replica retry, got %d (err=%v)", preLedgerOutboxCnt, ledgerOutboxCnt, err)
	}
	if err := poolB.QueryRow(ctx, `SELECT COUNT(*) FROM public.events WHERE property_id = $1`, propID).Scan(&evCnt); err != nil || evCnt != preEvCnt || evCnt == 0 {
		t.Fatalf("expected unchanged domain events (pre=%d) after cross-replica retry, got %d (err=%v)", preEvCnt, evCnt, err)
	}
	if err := poolB.QueryRow(ctx, `SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1`, propID).Scan(&outboxCnt); err != nil || outboxCnt != preOutboxCnt || outboxCnt == 0 {
		t.Fatalf("expected unchanged outbox_events (pre=%d) after cross-replica retry, got %d (err=%v)", preOutboxCnt, outboxCnt, err)
	}
}

// TestBulkMarkPaid_LockWaitExpiryRace_Returns410_LivePG covers Matrix #32:
// Confirm enters while preview is valid, blocks on a DB row lock held by a concurrent
// transaction (deterministically observed via pg_stat_activity + pg_blocking_pids),
// and the preview expires during the lock wait. When released, trg_bulk_mark_paid_batches_lifecycle
// raises SQLSTATE 23514 (chk_bulk_mark_paid_preview_not_expired), which translates to
// HTTP 410 (payment.bulkPreviewExpired, NOT 500), with zero financial writes and otp_requests.used = FALSE.
func TestBulkMarkPaid_LockWaitExpiryRace_Returns410_LivePG(t *testing.T) {
	pool := openBulkAPILivePool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	gin.SetMode(gin.TestMode)

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	n := time.Now().UnixNano() % 1000000
	ownerPhone := fmt.Sprintf("+9170%08d", n%100000000)
	tenantPhone := fmt.Sprintf("+9176%08d", (n+1)%100000000)

	t.Cleanup(func() {
		cleanupBulkAPILiveFixtures(t, pool, []uuid.UUID{propID}, []uuid.UUID{ownerID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'race410@upi', 'Race410', $4, $5)`,
		propID, "Race410 "+runSuffix, ownerPhone, "r410_"+runSuffix+"@example.com", "E4"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'Race410Tenant', $3, '501', 40000, 5, 'active')`,
		tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	pStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	pEnd := pStart.AddDate(0, 1, -1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		VALUES ($1, $2, $3, 'rent', 40000, 40000, 'pending', $4, $5, $4, $6)`,
		dueID, propID, tenantID, pStart, pEnd, "E4"+runSuffix[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	// Clock injection: Preview runs with shifted Now so expires_at is real_now + 1.8s
	// (no trigger bypass required!); StepUp and Confirm run on real UTC clock.
	var previewShortTTL atomic.Bool
	previewShortTTL.Store(true)

	sms := &captureBulkAPISMS{}
	jwtSecret := "t6_race410_jwt_secret"
	otpSecret := "t6_race410_otp_secret"
	userRepo := postgres.NewUserRepo(pool)
	authSvc := auth.NewService(
		postgres.NewOTPRepo(pool), userRepo, postgres.NewTenantRepo(pool),
		postgres.NewPropertyRepo(pool), sms, jwtSecret, otpSecret,
	)
	baseDSN410 := testutil.RequireValidatedDB(t, 15*time.Second)
	u410, err := url.Parse(baseDSN410)
	if err != nil {
		t.Fatalf("parse baseDSN410: %v", err)
	}
	q410 := u410.Query()
	q410.Set("application_name", "t6-bulk-confirm-410")
	u410.RawQuery = q410.Encode()
	cfg410, err := pgxpool.ParseConfig(u410.String())
	if err != nil {
		t.Fatalf("parse confirmPool410 config: %v", err)
	}
	cfg410.ConnConfig.RuntimeParams["application_name"] = "t6-bulk-confirm-410"
	confirmPool410, err := pgxpool.NewWithConfig(ctx, cfg410)
	if err != nil {
		t.Fatalf("open confirmPool410: %v", err)
	}
	t.Cleanup(confirmPool410.Close)
	var appName410 string
	if err := confirmPool410.QueryRow(ctx, `SELECT current_setting('application_name')`).Scan(&appName410); err != nil || appName410 != "t6-bulk-confirm-410" {
		t.Fatalf("confirmPool410 application_name=%q (err=%v), want %q", appName410, err, "t6-bulk-confirm-410")
	}

	bulkSvc := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       confirmPool410,
		BulkRepo:   postgres.NewBulkMarkPaidRepo(confirmPool410),
		DueRepo:    postgres.NewDueRepo(confirmPool410),
		TenantRepo: postgres.NewTenantRepo(confirmPool410),
		PayRepo:    postgres.NewPaymentRepo(confirmPool410),
		EventRepo:  postgres.NewEventRepo(confirmPool410),
		OutboxRepo: postgres.NewOutboxRepo(confirmPool410),
		OTP:        authSvc,
		Now: func() time.Time {
			if previewShortTTL.Load() {
				return time.Now().UTC().Add(-payment.BulkPreviewTTL + 1800*time.Millisecond)
			}
			return time.Now().UTC()
		},
	})
	h := &Handlers{Deps: Deps{JWTSecret: jwtSecret, BulkCash: bulkSvc, UserStore: userRepo}}
	r := gin.New()
	g := r.Group("/api/owner", auth.RequireOwner(jwtSecret, nil))
	g.POST("/dues/bulk-mark-paid/preview", h.BulkMarkCashPaidPreview)
	g.POST("/dues/bulk-mark-paid/step-up", h.BulkMarkCashPaidStepUp)
	g.POST("/dues/bulk-mark-paid/confirm", h.BulkMarkCashPaidConfirm)

	tok, _ := issueTestToken(jwtSecret, &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner, Phone: ownerPhone})
	doPost := func(path, body, idemKey string) *httptest.ResponseRecorder {
		reqCtx, reqCancel := context.WithTimeout(ctx, 15*time.Second)
		defer reqCancel()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body)).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Preview creates valid batch expiring ~1.8s from now
	wPrev := doPost("/api/owner/dues/bulk-mark-paid/preview", fmt.Sprintf(`{"due_ids":["%s"]}`, dueID), "")
	if wPrev.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", wPrev.Code, wPrev.Body.String())
	}
	var prev payment.BulkPreviewResult
	if err := json.Unmarshal(wPrev.Body.Bytes(), &prev); err != nil {
		t.Fatalf("unmarshal lock-wait preview: %v", err)
	}
	previewShortTTL.Store(false) // switch back to real clock for StepUp and Confirm

	// 2. Step-Up while preview is valid
	wStep := doPost("/api/owner/dues/bulk-mark-paid/step-up", fmt.Sprintf(`{"batch_ref":%q,"payload_hash":%q}`, prev.BatchRef, prev.PayloadHash), "")
	if wStep.Code != http.StatusOK || sms.lastCode == "" {
		t.Fatalf("step-up: %d %s", wStep.Code, wStep.Body.String())
	}

	// 3. Acquire a FOR UPDATE row lock on the target due in a separate transaction
	holdTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("holdTx begin: %v", err)
	}
	defer func() { _ = holdTx.Rollback(ctx) }()

	var holderPID int32
	if err := holdTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("holder pg_backend_pid: %v", err)
	}
	var lockedID uuid.UUID
	if err := holdTx.QueryRow(ctx, `SELECT id FROM public.dues WHERE id = $1 FOR UPDATE`, dueID).Scan(&lockedID); err != nil {
		t.Fatalf("lock due in holdTx: %v", err)
	}

	// Snapshot pre-Confirm due and tenant financial state for exact post-failure comparison.
	var preDueAmount, preCreditBalance int64
	var preDuePaidAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT amount, paid_at FROM public.dues WHERE id = $1`, dueID).Scan(&preDueAmount, &preDuePaidAt); err != nil {
		t.Fatalf("snapshot pre-confirm due: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM public.tenants WHERE id = $1`, tenantID).Scan(&preCreditBalance); err != nil {
		t.Fatalf("snapshot pre-confirm tenant credit: %v", err)
	}

	// 4. Launch Confirm API while preview is STILL valid
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		confBody := fmt.Sprintf(`{"batch_ref":%q,"otp":%q,"note":"lock-wait expiry race"}`, prev.BatchRef, sms.lastCode)
		done <- doPost("/api/owner/dues/bulk-mark-paid/confirm", confBody, "t6-race410-"+runSuffix)
	}()

	// 5. Deterministically observe the exact t6-bulk-confirm-410 backend blocked by holderPID in pg_stat_activity
	observedWait := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var blockedCnt int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM pg_stat_activity
			WHERE pid <> $1
			  AND application_name = 't6-bulk-confirm-410'
			  AND wait_event_type = 'Lock'
			  AND array_position(pg_blocking_pids(pid), $1) IS NOT NULL`, holderPID).Scan(&blockedCnt); err == nil && blockedCnt > 0 {
			observedWait = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !observedWait {
		t.Fatalf("did not observe t6-bulk-confirm-410 backend waiting on holderPID=%d in pg_stat_activity", holderPID)
	}

	// 6. Wait until PostgreSQL clock_timestamp() passes prev.ExpiresAt (bounded deadline), then release holdTx
	expiryDeadline := time.Now().Add(10 * time.Second)
	expired := false
	for time.Now().Before(expiryDeadline) {
		if err := pool.QueryRow(ctx, `SELECT clock_timestamp() >= expires_at + INTERVAL '100 milliseconds' FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, prev.BatchRef).Scan(&expired); err != nil {
			t.Fatalf("poll expiry: %v", err)
		}
		if expired {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !expired {
		t.Fatalf("preview batch %s did not expire within 10s polling bound", prev.BatchRef)
	}
	if err := holdTx.Rollback(ctx); err != nil {
		t.Fatalf("release holdTx: %v", err)
	}

	// 7. Assert Confirm API returned HTTP 410 (payment.bulkPreviewExpired), NOT 500 (bounded wait)
	var wConf *httptest.ResponseRecorder
	select {
	case wConf = <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("Confirm API response timed out after 15s waiting on released lock")
	}
	if wConf.Code != http.StatusGone {
		t.Fatalf("expected HTTP 410 Gone on lock-wait expiry race, got %d: %s", wConf.Code, wConf.Body.String())
	}
	var env apierr.ErrorEnvelope
	if err := json.Unmarshal(wConf.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal 410 response: %v", err)
	}
	if env.Code != apierr.CodePaymentBulkPreviewExpired {
		t.Fatalf("code = %q, want %q (body=%s)", env.Code, apierr.CodePaymentBulkPreviewExpired, wConf.Body.String())
	}

	// 8. Assert ZERO financial writes (including allocations & ledger_outbox_events), unchanged due/tenant state, and OTP unused
	var payCnt, allocCnt, ledgerOutboxCnt, evCnt, outboxCnt int
	var dueStatus, batchStatus string
	var postDueAmount, postCreditBalance int64
	var postDuePaidAt *time.Time
	var otpUsed bool
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&payCnt); err != nil {
		t.Fatalf("count payments: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_allocations WHERE due_id = $1`, dueID).Scan(&allocCnt); err != nil {
		t.Fatalf("count payment_allocations: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propID).Scan(&ledgerOutboxCnt); err != nil {
		t.Fatalf("count ledger_outbox_events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.events WHERE property_id = $1`, propID).Scan(&evCnt); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1`, propID).Scan(&outboxCnt); err != nil {
		t.Fatalf("count outbox_events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status, amount, paid_at FROM public.dues WHERE id = $1`, dueID).Scan(&dueStatus, &postDueAmount, &postDuePaidAt); err != nil {
		t.Fatalf("query due state: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT credit_balance_paise FROM public.tenants WHERE id = $1`, tenantID).Scan(&postCreditBalance); err != nil {
		t.Fatalf("query tenant credit: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, prev.BatchRef).Scan(&batchStatus); err != nil {
		t.Fatalf("query batch status: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT o.used FROM public.otp_requests o
		JOIN public.bulk_mark_paid_batches b ON b.id = o.batch_id
		WHERE b.batch_ref = $1`, prev.BatchRef).Scan(&otpUsed); err != nil {
		t.Fatalf("query otp used: %v", err)
	}

	if payCnt != 0 || allocCnt != 0 || ledgerOutboxCnt != 0 || evCnt != 0 || outboxCnt != 0 ||
		dueStatus != "pending" || postDueAmount != preDueAmount || postDuePaidAt != preDuePaidAt ||
		postCreditBalance != preCreditBalance || batchStatus != "previewed" || otpUsed {
		t.Fatalf("side effects leaked on 410 race: payments=%d allocs=%d ledger_outbox=%d events=%d outbox=%d dueStatus=%q dueAmt=%d(pre=%d) paidAt=%v(pre=%v) credit=%d(pre=%d) batchStatus=%q otpUsed=%v",
			payCnt, allocCnt, ledgerOutboxCnt, evCnt, outboxCnt, dueStatus, postDueAmount, preDueAmount, postDuePaidAt, preDuePaidAt, postCreditBalance, preCreditBalance, batchStatus, otpUsed)
	}
}

// TestBulkMarkPaid_ConfirmContextCancellation_NoSideEffects_LivePG proves that an HTTP
// request deadline propagates through BulkMarkCashPaidConfirm into PostgreSQL and aborts
// an in-flight Confirm waiting on a row lock with zero financial mutations.
func TestBulkMarkPaid_ConfirmContextCancellation_NoSideEffects_LivePG(t *testing.T) {
	pool := openBulkAPILivePool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	gin.SetMode(gin.TestMode)

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propID := uuid.New()
	ownerID := uuid.New()
	tenantID := uuid.New()
	dueID := uuid.New()
	n := time.Now().UnixNano() % 1000000
	ownerPhone := fmt.Sprintf("+9174%08d", n%100000000)
	tenantPhone := fmt.Sprintf("+9175%08d", (n+1)%100000000)

	t.Cleanup(func() {
		cleanupBulkAPILiveFixtures(t, pool, []uuid.UUID{propID}, []uuid.UUID{ownerID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, $2, $3, 'cancel@upi', 'CancelOwner', $4, $5)`,
		propID, "CancelProp "+runSuffix, ownerPhone, "c_"+runSuffix+"@example.com", "CN"+runSuffix[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
		VALUES ($1, $2, 'CancelTenant', $3, '601', 35000, 5, 'active')`,
		tenantID, propID, tenantPhone); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	pStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	pEnd := pStart.AddDate(0, 1, -1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
		VALUES ($1, $2, $3, 'rent', 35000, 35000, 'pending', $4, $5, $4, $6)`,
		dueID, propID, tenantID, pStart, pEnd, "CN"+runSuffix[:6]); err != nil {
		t.Fatalf("seed due: %v", err)
	}

	sms := &captureBulkAPISMS{}
	jwtSecret := "t6_cancel_jwt_secret"
	otpSecret := "t6_cancel_otp_secret"
	userRepo := postgres.NewUserRepo(pool)
	authSvc := auth.NewService(
		postgres.NewOTPRepo(pool), userRepo, postgres.NewTenantRepo(pool),
		postgres.NewPropertyRepo(pool), sms, jwtSecret, otpSecret,
	)
	baseDSNCancel := testutil.RequireValidatedDB(t, 15*time.Second)
	uCancel, err := url.Parse(baseDSNCancel)
	if err != nil {
		t.Fatalf("parse baseDSNCancel: %v", err)
	}
	qCancel := uCancel.Query()
	qCancel.Set("application_name", "t6-bulk-confirm-cancel")
	uCancel.RawQuery = qCancel.Encode()
	cfgCancel, err := pgxpool.ParseConfig(uCancel.String())
	if err != nil {
		t.Fatalf("parse confirmPoolCancel config: %v", err)
	}
	cfgCancel.ConnConfig.RuntimeParams["application_name"] = "t6-bulk-confirm-cancel"
	confirmPoolCancel, err := pgxpool.NewWithConfig(ctx, cfgCancel)
	if err != nil {
		t.Fatalf("open confirmPoolCancel: %v", err)
	}
	t.Cleanup(confirmPoolCancel.Close)
	var appNameCancel string
	if err := confirmPoolCancel.QueryRow(ctx, `SELECT current_setting('application_name')`).Scan(&appNameCancel); err != nil || appNameCancel != "t6-bulk-confirm-cancel" {
		t.Fatalf("confirmPoolCancel application_name=%q (err=%v), want %q", appNameCancel, err, "t6-bulk-confirm-cancel")
	}

	bulkSvc := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       confirmPoolCancel,
		BulkRepo:   postgres.NewBulkMarkPaidRepo(confirmPoolCancel),
		DueRepo:    postgres.NewDueRepo(confirmPoolCancel),
		TenantRepo: postgres.NewTenantRepo(confirmPoolCancel),
		PayRepo:    postgres.NewPaymentRepo(confirmPoolCancel),
		EventRepo:  postgres.NewEventRepo(confirmPoolCancel),
		OutboxRepo: postgres.NewOutboxRepo(confirmPoolCancel),
		OTP:        authSvc,
	})
	h := &Handlers{Deps: Deps{JWTSecret: jwtSecret, BulkCash: bulkSvc, UserStore: userRepo}}
	r := gin.New()
	g := r.Group("/api/owner", auth.RequireOwner(jwtSecret, nil))
	g.POST("/dues/bulk-mark-paid/preview", h.BulkMarkCashPaidPreview)
	g.POST("/dues/bulk-mark-paid/step-up", h.BulkMarkCashPaidStepUp)
	g.POST("/dues/bulk-mark-paid/confirm", h.BulkMarkCashPaidConfirm)

	tok, _ := issueTestToken(jwtSecret, &domain.User{ID: ownerID, PropertyID: &propID, Role: domain.RoleOwner, Phone: ownerPhone})
	doPost := func(path, body, idemKey string, timeout time.Duration) *httptest.ResponseRecorder {
		reqCtx, reqCancel := context.WithTimeout(ctx, timeout)
		defer reqCancel()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body)).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	wPrev := doPost("/api/owner/dues/bulk-mark-paid/preview", fmt.Sprintf(`{"due_ids":["%s"]}`, dueID), "", 5*time.Second)
	if wPrev.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", wPrev.Code, wPrev.Body.String())
	}
	var prev payment.BulkPreviewResult
	if err := json.Unmarshal(wPrev.Body.Bytes(), &prev); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	wStep := doPost("/api/owner/dues/bulk-mark-paid/step-up", fmt.Sprintf(`{"batch_ref":%q,"payload_hash":%q}`, prev.BatchRef, prev.PayloadHash), "", 5*time.Second)
	if wStep.Code != http.StatusOK || sms.lastCode == "" {
		t.Fatalf("step-up: %d %s", wStep.Code, wStep.Body.String())
	}

	// Hold FOR UPDATE lock on dueID past the short 600ms Confirm request deadline.
	holdTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("holdTx begin: %v", err)
	}
	defer func() { _ = holdTx.Rollback(ctx) }()
	var holderPID int32
	if err := holdTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("holder pg_backend_pid: %v", err)
	}
	var lockedID uuid.UUID
	if err := holdTx.QueryRow(ctx, `SELECT id FROM public.dues WHERE id = $1 FOR UPDATE`, dueID).Scan(&lockedID); err != nil {
		t.Fatalf("lock due in holdTx: %v", err)
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		confBody := fmt.Sprintf(`{"batch_ref":%q,"otp":%q,"note":"cancel test"}`, prev.BatchRef, sms.lastCode)
		done <- doPost("/api/owner/dues/bulk-mark-paid/confirm", confBody, "t6-cancel-"+runSuffix, 600*time.Millisecond)
	}()

	// Deterministically observe the exact t6-bulk-confirm-cancel backend waiting on holderPID lock.
	observedWait := false
	waitDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(waitDeadline) {
		var blockedCnt int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM pg_stat_activity
			WHERE pid <> $1
			  AND application_name = 't6-bulk-confirm-cancel'
			  AND wait_event_type = 'Lock'
			  AND array_position(pg_blocking_pids(pid), $1) IS NOT NULL`, holderPID).Scan(&blockedCnt); err == nil && blockedCnt > 0 {
			observedWait = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !observedWait {
		t.Fatalf("did not observe t6-bulk-confirm-cancel backend waiting on holderPID=%d lock", holderPID)
	}

	var wConf *httptest.ResponseRecorder
	select {
	case wConf = <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("Confirm did not abort promptly when HTTP request context deadline expired while lock remained held")
	}
	_ = holdTx.Rollback(ctx)

	if wConf.Code != http.StatusInternalServerError {
		t.Fatalf("expected sanitized HTTP 500 on cancelled in-flight DB wait, got %d: %s", wConf.Code, wConf.Body.String())
	}

	var payCnt, allocCnt, ledgerOutboxCnt, evCnt, outboxCnt int
	var batchStatus string
	var otpUsed bool
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payments WHERE property_id = $1`, propID).Scan(&payCnt); err != nil {
		t.Fatalf("count payments: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.payment_allocations WHERE due_id = $1`, dueID).Scan(&allocCnt); err != nil {
		t.Fatalf("count allocations: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.ledger_outbox_events WHERE property_id = $1`, propID).Scan(&ledgerOutboxCnt); err != nil {
		t.Fatalf("count ledger_outbox_events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.events WHERE property_id = $1`, propID).Scan(&evCnt); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.outbox_events WHERE property_id = $1`, propID).Scan(&outboxCnt); err != nil {
		t.Fatalf("count outbox_events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM public.bulk_mark_paid_batches WHERE batch_ref = $1`, prev.BatchRef).Scan(&batchStatus); err != nil {
		t.Fatalf("query batch status: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT o.used FROM public.otp_requests o
		JOIN public.bulk_mark_paid_batches b ON b.id = o.batch_id
		WHERE b.batch_ref = $1`, prev.BatchRef).Scan(&otpUsed); err != nil {
		t.Fatalf("query otp used: %v", err)
	}
	if payCnt != 0 || allocCnt != 0 || ledgerOutboxCnt != 0 || evCnt != 0 || outboxCnt != 0 || batchStatus != "previewed" || otpUsed {
		t.Fatalf("side effects leaked on cancelled Confirm: payments=%d allocs=%d ledger_outbox=%d events=%d outbox=%d batch=%q otpUsed=%v",
			payCnt, allocCnt, ledgerOutboxCnt, evCnt, outboxCnt, batchStatus, otpUsed)
	}
}
