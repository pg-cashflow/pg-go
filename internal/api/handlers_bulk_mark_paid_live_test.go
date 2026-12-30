package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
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

type captureBulkAPISMS struct {
	lastCode string
}

var bulkAPIOTPRe = regexp.MustCompile(`\b(\d{6})\b`)

func (c *captureBulkAPISMS) Send(_ context.Context, _ string, message string) error {
	if m := bulkAPIOTPRe.FindStringSubmatch(message); len(m) == 2 {
		c.lastCode = m[1]
	}
	return nil
}

func openBulkAPILivePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
		t.Skip("postgres unavailable")
	}
	t.Cleanup(pool.Close)
	if err := postgres.Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}

func cleanupBulkAPILiveFixtures(t *testing.T, pool *pgxpool.Pool, propIDs []uuid.UUID, userIDs []uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var dbName string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatalf("cleanup current_database: %v", err)
	}
	if dbName != "pg_test" && dbName != "pg_cashflow_test" {
		t.Fatalf("refusing cleanup on unexpected database %q", dbName)
	}

	var enabled string
	if err := pool.QueryRow(ctx, `SELECT tgenabled::text FROM pg_trigger WHERE tgname = 'trg_bulk_mark_paid_batches_lifecycle'`).Scan(&enabled); err != nil {
		t.Fatalf("cleanup inspect trigger: %v", err)
	}
	if enabled != "O" {
		t.Fatalf("expected trg_bulk_mark_paid_batches_lifecycle tgenabled='O', got %q", enabled)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("cleanup begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `ALTER TABLE public.bulk_mark_paid_batches DISABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
		t.Fatalf("cleanup disable trigger: %v", err)
	}

	propArr := make([]string, len(propIDs))
	for i, id := range propIDs {
		propArr[i] = id.String()
	}
	userArr := make([]string, len(userIDs))
	for i, id := range userIDs {
		userArr[i] = id.String()
	}

	stmts := []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM public.notifications WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.otp_requests WHERE batch_id IN (SELECT id FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[]))`, []any{propArr}},
		{`DELETE FROM public.ledger_outbox_events WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.outbox_events WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.events WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.payment_allocations WHERE payment_id IN (SELECT id FROM public.payments WHERE property_id = ANY($1::uuid[]))`, []any{propArr}},
		{`DELETE FROM public.payments WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.bulk_mark_paid_batches WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.dues WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.tenants WHERE property_id = ANY($1::uuid[])`, []any{propArr}},
		{`DELETE FROM public.users WHERE id = ANY($1::uuid[])`, []any{userArr}},
		{`DELETE FROM public.properties WHERE id = ANY($1::uuid[])`, []any{propArr}},
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("cleanup exec (%s): %v", s.sql, err)
		}
	}

	if _, err := tx.Exec(ctx, `ALTER TABLE public.bulk_mark_paid_batches ENABLE TRIGGER trg_bulk_mark_paid_batches_lifecycle`); err != nil {
		t.Fatalf("cleanup re-enable trigger: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("cleanup commit: %v", err)
	}

	if err := pool.QueryRow(ctx, `SELECT tgenabled::text FROM pg_trigger WHERE tgname = 'trg_bulk_mark_paid_batches_lifecycle'`).Scan(&enabled); err != nil || enabled != "O" {
		t.Fatalf("post-cleanup trigger check failed: enabled=%q err=%v", enabled, err)
	}
}

func TestBulkMarkPaid_LivePG_EndToEndAPI_ValidationIDORAndReplay(t *testing.T) {
	pool := openBulkAPILivePool(t)
	ctx := context.Background()
	gin.SetMode(gin.TestMode)

	runSuffix := strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	propA := uuid.New()
	propB := uuid.New()
	ownerA := uuid.New()
	ownerB := uuid.New()
	ownerA2 := uuid.New() // second owner on propA for cross-actor 403 test
	tenantA := uuid.New()
	tenantB := uuid.New()
	dueA1 := uuid.New()
	dueA2 := uuid.New()
	dueB1 := uuid.New()

	// Unique E.164 phone numbers per run for -count=2 repeatability
	n := time.Now().UnixNano() % 1000000
	phoneA := fmt.Sprintf("+9171%08d", n%100000000)
	phoneB := fmt.Sprintf("+9172%08d", (n+1)%100000000)
	phoneA2 := fmt.Sprintf("+9173%08d", (n+2)%100000000)
	tPhoneA := fmt.Sprintf("+9174%08d", (n+3)%100000000)
	tPhoneB := fmt.Sprintf("+9175%08d", (n+4)%100000000)

	t.Cleanup(func() {
		cleanupBulkAPILiveFixtures(t, pool, []uuid.UUID{propA, propB}, []uuid.UUID{ownerA, ownerB, ownerA2})
	})

	// Seed properties, owners, tenants, and dues
	for _, p := range []struct {
		id    uuid.UUID
		name  string
		phone string
		code  string
	}{
		{propA, "BulkAPI PropA " + runSuffix, phoneA, "BA" + runSuffix[:6]},
		{propB, "BulkAPI PropB " + runSuffix, phoneB, "BB" + runSuffix[:6]},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.properties (id, name, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, $2, $3, 'owner@upi', 'Owner', $4, $5)`,
			p.id, p.name, p.phone, p.code+"@example.com", p.code); err != nil {
			t.Fatalf("seed property: %v", err)
		}
	}
	for _, u := range []struct {
		id    uuid.UUID
		prop  uuid.UUID
		phone string
	}{
		{ownerA, propA, phoneA},
		{ownerB, propB, phoneB},
		{ownerA2, propA, phoneA2},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.users (id, phone, role, property_id)
			VALUES ($1, $2, 'owner', $3)`,
			u.id, u.phone, u.prop); err != nil {
			t.Fatalf("seed owner: %v", err)
		}
	}
	for _, tn := range []struct {
		id    uuid.UUID
		prop  uuid.UUID
		phone string
	}{
		{tenantA, propA, tPhoneA},
		{tenantB, propB, tPhoneB},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.tenants (id, property_id, name, phone, room_number, rent_amount, due_day, status)
			VALUES ($1, $2, 'Tenant', $3, '101', 100000, 5, 'active')`,
			tn.id, tn.prop, tn.phone); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
	}
	now := time.Now().UTC()
	for _, d := range []struct {
		id     uuid.UUID
		prop   uuid.UUID
		tenant uuid.UUID
		code   string
		month  int
		amt    int64
	}{
		{dueA1, propA, tenantA, "A1" + runSuffix[:6], 1, 50000},
		{dueA2, propA, tenantA, "A2" + runSuffix[:6], 2, 75000},
		{dueB1, propB, tenantB, "B1" + runSuffix[:6], 1, 60000},
	} {
		pStart := time.Date(now.Year(), time.Month(d.month), 1, 0, 0, 0, 0, time.UTC)
		pEnd := pStart.AddDate(0, 1, -1)
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.dues (id, property_id, tenant_id, kind, amount, original_amount, status, period_start, period_end, due_date, due_code)
			VALUES ($1, $2, $3, 'rent', $4, $4, 'pending', $5, $6, $5, $7)`,
			d.id, d.prop, d.tenant, d.amt, pStart, pEnd, d.code); err != nil {
			t.Fatalf("seed due: %v", err)
		}
	}

	sms := &captureBulkAPISMS{}
	jwtSecret := "live_api_bulk_jwt_secret_12345"
	otpSecret := "live_api_bulk_otp_secret_12345"

	userRepo := postgres.NewUserRepo(pool)
	tenantRepo := postgres.NewTenantRepo(pool)
	propRepo := postgres.NewPropertyRepo(pool)
	otpRepo := postgres.NewOTPRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	payRepo := postgres.NewPaymentRepo(pool)
	eventRepo := postgres.NewEventRepo(pool)
	outboxRepo := postgres.NewOutboxRepo(pool)
	bulkRepo := postgres.NewBulkMarkPaidRepo(pool)

	authSvc := auth.NewService(otpRepo, userRepo, tenantRepo, propRepo, sms, jwtSecret, otpSecret)
	bulkSvc := payment.NewBulkCashService(payment.BulkCashConfig{
		Pool:       pool,
		BulkRepo:   bulkRepo,
		DueRepo:    dueRepo,
		TenantRepo: tenantRepo,
		PayRepo:    payRepo,
		EventRepo:  eventRepo,
		OutboxRepo: outboxRepo,
		OTP:        authSvc,
	})

	h := &Handlers{
		Deps: Deps{
			JWTSecret: jwtSecret,
			BulkCash:  bulkSvc,
			UserStore: userRepo,
		},
	}
	r := gin.New()
	ownerAuth := r.Group("/api/owner", auth.RequireOwner(jwtSecret, nil))
	ownerAuth.POST("/dues/bulk-mark-paid/preview", h.BulkMarkCashPaidPreview)
	ownerAuth.POST("/dues/bulk-mark-paid/step-up", h.BulkMarkCashPaidStepUp)
	ownerAuth.POST("/dues/bulk-mark-paid/confirm", h.BulkMarkCashPaidConfirm)

	tokA, _ := issueTestToken(jwtSecret, &domain.User{ID: ownerA, PropertyID: &propA, Role: domain.RoleOwner, Phone: phoneA})
	tokA2, _ := issueTestToken(jwtSecret, &domain.User{ID: ownerA2, PropertyID: &propA, Role: domain.RoleOwner, Phone: phoneA2})
	tokB, _ := issueTestToken(jwtSecret, &domain.User{ID: ownerB, PropertyID: &propB, Role: domain.RoleOwner, Phone: phoneB})

	doPost := func(tok, path, body, idemKey string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// Matrix #2: 0 dues and 51 dues -> 422 payment.bulkInvalidDueCount
	if w := doPost(tokA, "/api/owner/dues/bulk-mark-paid/preview", `{"due_ids":[]}`, ""); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), string(apierr.CodePaymentBulkInvalidDueCount)) {
		t.Fatalf("0 dues: got %d %s", w.Code, w.Body.String())
	}
	ids51 := make([]string, 51)
	for i := range ids51 {
		ids51[i] = fmt.Sprintf("%q", uuid.New().String())
	}
	if w := doPost(tokA, "/api/owner/dues/bulk-mark-paid/preview", `{"due_ids":[`+strings.Join(ids51, ",")+`]}`, ""); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), string(apierr.CodePaymentBulkInvalidDueCount)) {
		t.Fatalf("51 dues: got %d %s", w.Code, w.Body.String())
	}

	// Matrix #23: malformed UUID -> 422 payment.bulkInvalidDueID
	if w := doPost(tokA, "/api/owner/dues/bulk-mark-paid/preview", `{"due_ids":["not-a-uuid"]}`, ""); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), string(apierr.CodePaymentBulkInvalidDueID)) {
		t.Fatalf("malformed uuid: got %d %s", w.Code, w.Body.String())
	}

	// Matrix #3: case-variant duplicate -> 422 payment.bulkDuplicateDue
	if w := doPost(tokA, "/api/owner/dues/bulk-mark-paid/preview", fmt.Sprintf(`{"due_ids":["%s","%s"]}`, dueA1.String(), strings.ToUpper(dueA1.String())), ""); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), string(apierr.CodePaymentBulkDuplicateDue)) {
		t.Fatalf("case-variant dup: got %d %s", w.Code, w.Body.String())
	}

	// Matrix #4: mixed valid + cross-property due -> generic 404 invalid_due_selection
	w404 := doPost(tokA, "/api/owner/dues/bulk-mark-paid/preview", fmt.Sprintf(`{"due_ids":["%s","%s"]}`, dueA1, dueB1), "")
	if w404.Code != http.StatusNotFound || !strings.Contains(w404.Body.String(), `"invalid_due_selection"`) || !strings.Contains(w404.Body.String(), string(apierr.CodePaymentBulkInvalidDueSelection)) {
		t.Fatalf("cross-property preview: got %d %s", w404.Code, w404.Body.String())
	}

	// Zero batches or OTPs created by rejected previews
	var batchCnt int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bulk_mark_paid_batches WHERE property_id = $1`, propA).Scan(&batchCnt); err != nil || batchCnt != 0 {
		t.Fatalf("expected 0 batches after rejected previews, got %d (err=%v)", batchCnt, err)
	}

	// Happy path 1: Preview 2 valid dues on PropA
	wPrev := doPost(tokA, "/api/owner/dues/bulk-mark-paid/preview", fmt.Sprintf(`{"due_ids":["%s","%s"]}`, dueA1, dueA2), "")
	if wPrev.Code != http.StatusOK {
		t.Fatalf("preview 200 failed: %d %s", wPrev.Code, wPrev.Body.String())
	}
	var prev payment.BulkPreviewResult
	if err := json.Unmarshal(wPrev.Body.Bytes(), &prev); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	if prev.BatchRef == "" || prev.PayloadHash == "" || prev.EligibleCount != 2 || prev.ExpectedTotalPaise != 125000 {
		t.Fatalf("unexpected preview: %+v", prev)
	}
	if sms.lastCode != "" {
		t.Fatalf("preview must not send OTP, got %q", sms.lastCode)
	}

	// IDOR checks on Step-Up: cross-property ownerB -> 404, different actor on same property -> 403
	stepBody := fmt.Sprintf(`{"batch_ref":%q,"payload_hash":%q}`, prev.BatchRef, prev.PayloadHash)
	if w := doPost(tokB, "/api/owner/dues/bulk-mark-paid/step-up", stepBody, ""); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), string(apierr.CodePaymentBulkBatchNotFound)) {
		t.Fatalf("cross-property step-up: got %d %s", w.Code, w.Body.String())
	}
	if w := doPost(tokA2, "/api/owner/dues/bulk-mark-paid/step-up", stepBody, ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), string(apierr.CodeAuthForbidden)) {
		t.Fatalf("cross-actor step-up: got %d %s", w.Code, w.Body.String())
	}

	// Happy path 2: Step-Up by Owner A
	wStep := doPost(tokA, "/api/owner/dues/bulk-mark-paid/step-up", stepBody, "")
	if wStep.Code != http.StatusOK || sms.lastCode == "" {
		t.Fatalf("step-up failed: %d %s (otp=%q)", wStep.Code, wStep.Body.String(), sms.lastCode)
	}

	// Happy path 3: Confirm with Idempotency-Key
	idemKey := "live-api-idem-" + runSuffix
	confBody := fmt.Sprintf(`{"batch_ref":%q,"otp":%q,"note":"Cash settled"}`, prev.BatchRef, sms.lastCode)
	wConf := doPost(tokA, "/api/owner/dues/bulk-mark-paid/confirm", confBody, idemKey)
	if wConf.Code != http.StatusOK {
		t.Fatalf("confirm failed: %d %s", wConf.Code, wConf.Body.String())
	}
	var conf payment.BulkConfirmResult
	if err := json.Unmarshal(wConf.Body.Bytes(), &conf); err != nil {
		t.Fatalf("unmarshal confirm: %v", err)
	}
	if conf.SettledCount != 2 || conf.TotalSettledPaise != 125000 || len(conf.PaymentIDs) != 2 {
		t.Fatalf("unexpected confirm: %+v", conf)
	}

	// Replay with same Idempotency-Key & same payload (even with wrong OTP) -> 200 identical result
	replayBody := fmt.Sprintf(`{"batch_ref":%q,"otp":"000000","note":"Cash settled"}`, prev.BatchRef)
	wReplay := doPost(tokA, "/api/owner/dues/bulk-mark-paid/confirm", replayBody, idemKey)
	if wReplay.Code != http.StatusOK {
		t.Fatalf("replay failed: %d %s", wReplay.Code, wReplay.Body.String())
	}
	var replay payment.BulkConfirmResult
	if err := json.Unmarshal(wReplay.Body.Bytes(), &replay); err != nil {
		t.Fatalf("unmarshal replay: %v", err)
	}
	if replay.BatchRef != conf.BatchRef || replay.TotalSettledPaise != conf.TotalSettledPaise || len(replay.PaymentIDs) != len(conf.PaymentIDs) {
		t.Fatalf("replay mismatch: got %+v want %+v", replay, conf)
	}

	// Same Idempotency-Key with altered note -> 409 payment.bulkIdempotencyConflict
	conflictBody := fmt.Sprintf(`{"batch_ref":%q,"otp":"000000","note":"Tampered note"}`, prev.BatchRef)
	if w := doPost(tokA, "/api/owner/dues/bulk-mark-paid/confirm", conflictBody, idemKey); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), string(apierr.CodePaymentBulkIdempotencyConflict)) {
		t.Fatalf("idempotency conflict: got %d %s", w.Code, w.Body.String())
	}
}
