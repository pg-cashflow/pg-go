package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// TestLiveC2_04_ReplayAuditSavepointFailureStillRevokesFamilyAndRecovers exercises
// a REAL PostgreSQL savepoint failure on auth_audit_events during refresh-token
// replay detection:
//  1. Seeds a real user, active refresh token, and rotates it once.
//  2. Installs a scoped BEFORE INSERT trigger that fails ONLY for this test family's
//     auth.refresh_replay audit row.
//  3. Replays the rotated predecessor token via RotateTokenWithAuditHookTx.
//  4. Verifies the returned error is *ReplayAuditLostError wrapping ErrReplayDetected,
//     with Event.ID, ActorID, SubjectUserID, and SessionFamilyID preserved.
//  5. Verifies the entire refresh-token family IS revoked (committed) in PostgreSQL.
//  6. Removes the fault trigger and verifies replaying lost.Event succeeds idempotently
//     (exact row count = 1 even when inserted twice).
func TestLiveC2_04_ReplayAuditSavepointFailureStillRevokesFamilyAndRecovers(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	userID := uuid.New()
	familyID := uuid.New()
	origID := uuid.New()
	succID := uuid.New()
	phone := fmt.Sprintf("+919%08d5", time.Now().UnixNano()%100000000)

	origRaw := "c204-orig-" + uuid.NewString()
	succRaw := "c204-succ-" + uuid.NewString()
	hashHex := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(sum[:])
	}
	origHash := hashHex(origRaw)
	succHash := hashHex(succRaw)

	// Short-lived unique trigger/function names scoped to this test run.
	tag := uuid.NewString()[:8]
	fnName := "c204_fail_replay_audit_" + tag
	trigName := "trg_c204_fail_replay_audit_" + tag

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

	repo := NewRefreshTokenRepo(pool)
	now := time.Now().UTC()
	if err := repo.StoreRefreshToken(ctx, &domain.RefreshToken{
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

	// Rotate once so origID is superseded outside the grace window.
	if _, err := repo.RotateTokenTx(ctx, origHash, &domain.RefreshToken{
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
	// Backdate revoked_at beyond grace window so presenting origHash is a confirmed replay.
	if _, err := pool.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = NOW() - interval '10 minutes' WHERE id = $1`, origID); err != nil {
		t.Fatalf("backdate revoked_at: %v", err)
	}

	// Inject real PostgreSQL failure on auth_audit_events INSERT for THIS family only.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.event_type = 'auth.refresh_replay' AND NEW.session_family_id = '%s'::uuid THEN
				RAISE EXCEPTION 'simulated C2-04 audit DB write failure';
			END IF;
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER %s BEFORE INSERT ON auth_audit_events
		FOR EACH ROW EXECUTE FUNCTION %s();
	`, fnName, familyID.String(), trigName, fnName)); err != nil {
		t.Fatalf("install fault-injection trigger: %v", err)
	}

	replayEv := &AuthAuditEvent{
		EventType:  "auth.refresh_replay",
		Outcome:    "blocked",
		ReasonCode: "replay_detected",
		AuthMethod: "refresh",
	}
	replayedRT := &domain.RefreshToken{
		ID:              uuid.New(),
		UserID:          userID,
		FamilyID:        familyID,
		TokenHash:       hashHex("c204-unused-" + uuid.NewString()),
		ExpiresAt:       now.Add(24 * time.Hour),
		FamilyStartedAt: now,
		CreatedAt:       now,
	}

	_, _, err := repo.RotateTokenWithAuditHookTx(ctx, origHash, replayedRT, nil, replayEv, func(context.Context, pgx.Tx, AuthAuditEvent) (func(), error) {
		return nil, nil
	})
	if err == nil {
		t.Fatal("expected ReplayAuditLostError on replay with failing audit insert, got nil")
	}
	if !errors.Is(err, ErrReplayDetected) {
		t.Fatalf("expected errors.Is(err, ErrReplayDetected) == true, got: %v", err)
	}
	var lost *ReplayAuditLostError
	if !errors.As(err, &lost) {
		t.Fatalf("expected *ReplayAuditLostError, got %T: %v", err, err)
	}
	if lost.Event.ID == uuid.Nil {
		t.Fatal("expected non-nil deterministic Event.ID on lost replay audit event")
	}
	if lost.Event.ActorID == nil || *lost.Event.ActorID != userID {
		t.Fatalf("expected ActorID=%s, got %+v", userID, lost.Event.ActorID)
	}
	if lost.Event.SubjectUserID == nil || *lost.Event.SubjectUserID != userID {
		t.Fatalf("expected SubjectUserID=%s, got %+v", userID, lost.Event.SubjectUserID)
	}
	if lost.Event.SessionFamilyID == nil || *lost.Event.SessionFamilyID != familyID {
		t.Fatalf("expected SessionFamilyID=%s, got %+v", familyID, lost.Event.SessionFamilyID)
	}

	// Verify the compromised family IS revoked in PostgreSQL despite the audit savepoint failure.
	var activeCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE family_id = $1 AND revoked = FALSE`, familyID).Scan(&activeCount); err != nil {
		t.Fatalf("count active family tokens: %v", err)
	}
	if activeCount != 0 {
		t.Fatalf("compromised token family MUST be fully revoked after savepoint audit failure, activeCount=%d", activeCount)
	}

	// Verify zero replay audit rows exist while fault trigger was active.
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events WHERE session_family_id = $1 AND event_type = 'auth.refresh_replay'`, familyID).Scan(&auditCount); err != nil {
		t.Fatalf("count audit rows during fault: %v", err)
	}
	if auditCount != 0 {
		t.Fatalf("expected 0 audit rows while trigger blocked insert, got %d", auditCount)
	}

	// Remove fault trigger (DB recovery) and replay the recovered event twice (idempotency).
	if _, err := pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER %s ON auth_audit_events; DROP FUNCTION %s();`, trigName, fnName)); err != nil {
		t.Fatalf("drop fault-injection trigger: %v", err)
	}
	auditRepo := NewAuthAuditRepo(pool)
	if err := auditRepo.Record(ctx, lost.Event); err != nil {
		t.Fatalf("recover replay audit event (attempt 1): %v", err)
	}
	if err := auditRepo.Record(ctx, lost.Event); err != nil {
		t.Fatalf("recover replay audit event (attempt 2, idempotent): %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events WHERE session_family_id = $1 AND event_type = 'auth.refresh_replay'`, familyID).Scan(&auditCount); err != nil {
		t.Fatalf("recount recovered audit rows: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("expected exactly 1 recovered replay audit row after idempotent replay, got %d", auditCount)
	}
}
