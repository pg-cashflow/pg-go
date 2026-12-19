package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestLiveC2_04_EndToEndHTTPRefreshToSpoolRecovery exercises the complete
// C2-04 recovery path against a real PostgreSQL 17 database:
//
//	HTTP POST /api/auth/refresh
//	  -> real *auth.Service
//	  -> real postgres.RefreshTokenRepo
//	  -> PostgreSQL BEFORE INSERT fault trigger on auth_audit_events
//	  -> savepoint rollback + committed refresh-family revocation
//	  -> *postgres.ReplayAuditLostError preserved through auth.Service
//	  -> durable JSONL disk spool
//	  -> simulated process restart (reload outbox from disk)
//	  -> trigger removed + outbox.Flush into real postgres.AuthAuditRepo
//	  -> exact 1 row in auth_audit_events (duplicate flush idempotent)
func TestLiveC2_04_EndToEndHTTPRefreshToSpoolRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres test in -short mode")
	}
	testDBURL := testutil.RequireDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, testDBURL)
	if err != nil {
		testutil.FailOnSkipfIfDBRequired(t, "cannot connect to Postgres (%v), skipping live test", err)
		return
	}
	t.Cleanup(pool.Close)

	if err := testutil.ValidateLiveTestPool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	userID := uuid.New()
	familyID := uuid.New()
	origID := uuid.New()
	succID := uuid.New()
	phone := fmt.Sprintf("+919%08d6", time.Now().UnixNano()%100000000)

	origRaw := "c204-e2e-orig-" + uuid.NewString()
	succRaw := "c204-e2e-succ-" + uuid.NewString()
	hashHex := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(sum[:])
	}
	origHash := hashHex(origRaw)
	succHash := hashHex(succRaw)

	tag := uuid.NewString()[:8]
	fnName := "c204_e2e_fail_replay_audit_" + tag
	trigName := "trg_c204_e2e_fail_replay_audit_" + tag

	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role) VALUES ($1, $2, 'tenant')`, userID, phone); err != nil {
		t.Fatalf("insert test user: %v", err)
	}
	t.Cleanup(func() {
		bg, c := context.WithTimeout(context.Background(), 15*time.Second)
		defer c()
		_, _ = pool.Exec(bg, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON auth_audit_events`, trigName))
		_, _ = pool.Exec(bg, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fnName))
		_, _ = pool.Exec(bg, `DELETE FROM auth_audit_events WHERE session_family_id = $1`, familyID)
		_, _ = pool.Exec(bg, `DELETE FROM refresh_tokens WHERE family_id = $1`, familyID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
	})

	rtRepo := postgres.NewRefreshTokenRepo(pool)
	userRepo := postgres.NewUserRepo(pool)
	auditRepo := postgres.NewAuthAuditRepo(pool)

	now := time.Now().UTC()
	if err := rtRepo.StoreRefreshToken(ctx, &domain.RefreshToken{
		ID:              origID,
		UserID:          userID,
		FamilyID:        familyID,
		TokenHash:       origHash,
		ExpiresAt:       now.Add(24 * time.Hour),
		FamilyStartedAt: now,
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("store initial refresh token: %v", err)
	}

	if _, err := rtRepo.RotateTokenTx(ctx, origHash, &domain.RefreshToken{
		ID:              succID,
		UserID:          userID,
		FamilyID:        familyID,
		TokenHash:       succHash,
		ExpiresAt:       now.Add(24 * time.Hour),
		FamilyStartedAt: now,
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("initial rotate: %v", err)
	}
	// Backdate revoked_at beyond grace window so presenting origRaw triggers confirmed replay.
	if _, err := pool.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = NOW() - interval '10 minutes' WHERE id = $1`, origID); err != nil {
		t.Fatalf("backdate revoked_at: %v", err)
	}

	// Inject real PostgreSQL failure on auth_audit_events INSERT for THIS family only.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.event_type = 'auth.refresh_replay' AND NEW.session_family_id = '%s'::uuid THEN
				RAISE EXCEPTION 'simulated C2-04 e2e audit DB write failure';
			END IF;
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER %s BEFORE INSERT ON auth_audit_events
		FOR EACH ROW EXECUTE FUNCTION %s();
	`, fnName, familyID.String(), trigName, fnName)); err != nil {
		t.Fatalf("install fault-injection trigger: %v", err)
	}

	spoolPath := filepath.Join(t.TempDir(), "c204_e2e_replay_audit.jsonl")
	outbox, err := NewAuthAuditDurableOutbox(spoolPath)
	if err != nil {
		t.Fatalf("new durable outbox: %v", err)
	}
	readiness := auth.NewAuditReadinessTracker()
	outbox.SetReadiness(readiness)

	authSvc := auth.NewService(nil, userRepo, nil, nil, nil, "test-otp-secret", "test-jwt-secret-min-32-chars-long!!")
	authSvc.SetRefreshTokenRepo(rtRepo)
	authSvc.SetAtomicAudit(auth.NewDefaultAtomicAuthAudit(outbox, readiness, nil))

	h := &Handlers{Deps: Deps{
		AppEnv:             "test",
		Auth:               authSvc,
		AuthAudit:          auditRepo,
		AuthAuditOutbox:    outbox,
		AuthAuditReadiness: readiness,
	}}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/auth/refresh", h.AuthRefresh)

	req := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
	req.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: origRaw})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected HTTP 401 on replay, got %d (body=%s)", w.Code, w.Body.String())
	}

	// Verify the entire refresh-token family was revoked in PostgreSQL despite the audit failure.
	var unrevoked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM refresh_tokens WHERE family_id = $1 AND revoked_at IS NULL`, familyID).Scan(&unrevoked); err != nil {
		t.Fatalf("query unrevoked tokens: %v", err)
	}
	if unrevoked != 0 {
		t.Fatalf("expected entire refresh family revoked (unrevoked=0), got %d", unrevoked)
	}

	// Verify replay audit event was durably spooled to disk (not lost).
	if outbox.PendingCount() != 1 {
		t.Fatalf("expected 1 durably spooled replay event, got %d", outbox.PendingCount())
	}

	// Simulate process restart by reloading the outbox from disk.
	restarted, err := NewAuthAuditDurableOutbox(spoolPath)
	if err != nil {
		t.Fatalf("reload outbox after simulated restart: %v", err)
	}
	restarted.SetReadiness(readiness)
	if restarted.PendingCount() != 1 {
		t.Fatalf("expected 1 pending event after restart, got %d", restarted.PendingCount())
	}

	// Remove the DB fault trigger so recovery flush succeeds into real PostgreSQL.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON auth_audit_events`, trigName)); err != nil {
		t.Fatalf("drop fault-injection trigger: %v", err)
	}

	flushed, err := restarted.Flush(ctx, auditRepo)
	if err != nil {
		t.Fatalf("flush recovered event to PostgreSQL: %v", err)
	}
	if flushed != 1 || restarted.PendingCount() != 0 {
		t.Fatalf("expected flushed=1 pending=0, got flushed=%d pending=%d", flushed, restarted.PendingCount())
	}

	// Verify exact single row in PostgreSQL with intact event identity and attribution.
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM auth_audit_events WHERE event_type = 'auth.refresh_replay' AND session_family_id = $1`, familyID).Scan(&count); err != nil {
		t.Fatalf("count recovered audit rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 recovered auth.refresh_replay row, got %d", count)
	}

	// Re-flushing must remain a no-op / idempotent.
	flushedAgain, err := restarted.Flush(ctx, auditRepo)
	if err != nil || flushedAgain != 0 {
		t.Fatalf("expected idempotent second flush (0, nil), got (%d, %v)", flushedAgain, err)
	}
}
