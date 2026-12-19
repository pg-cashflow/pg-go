package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestLivePostgresLogoutRevocationConfirmsOnlyAnActiveOwnedFamily(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, migration := range []string{
		"030_refresh_tokens.sql",
		"033_refresh_tokens_revoked_at.sql",
		"034_refresh_tokens_family_started_at.sql",
		"151_refresh_token_grace_recovery.sql",
		"152_auth_audit_events.sql",
	} {
		migrationSQL, err := os.ReadFile(filepath.Join("..", "..", "migrations", migration))
		if err != nil {
			t.Fatalf("read migration %s: %v", migration, err)
		}
		if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
			t.Fatalf("apply migration %s: %v", migration, err)
		}
	}

	createUser := func() uuid.UUID {
		t.Helper()
		userID := uuid.New()
		phone := "+91" + strconv.FormatInt(time.Now().UnixNano()%10_000_000_000, 10)
		if _, err := pool.Exec(ctx, `
			INSERT INTO users (id, phone, role)
			VALUES ($1, $2, 'tenant')`, userID, phone); err != nil {
			t.Fatalf("insert test user: %v", err)
		}
		return userID
	}

	storeFamilyToken := func(userID, familyID uuid.UUID) uuid.UUID {
		t.Helper()
		tokenID := uuid.New()
		hash := sha256.Sum256([]byte(uuid.NewString()))
		token := &domain.RefreshToken{
			ID:              tokenID,
			UserID:          userID,
			FamilyID:        familyID,
			TokenHash:       hex.EncodeToString(hash[:]),
			ExpiresAt:       time.Now().UTC().Add(30 * 24 * time.Hour),
			FamilyStartedAt: time.Now().UTC(),
			CreatedAt:       time.Now().UTC(),
		}
		if err := NewRefreshTokenRepo(pool).StoreRefreshToken(ctx, token); err != nil {
			t.Fatalf("store session token: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE refresh_tokens
			SET grace_ciphertext = $2, grace_expires_at = $3
			WHERE id = $1`, tokenID, []byte("test-grace-ciphertext"), time.Now().UTC().Add(time.Minute)); err != nil {
			t.Fatalf("seed grace recovery material: %v", err)
		}
		return tokenID
	}

	assertFamilyState := func(tokenID uuid.UUID, wantRevoked, wantGrace bool) {
		t.Helper()
		var revoked bool
		var graceCiphertext []byte
		var graceExpiresAt *time.Time
		if err := pool.QueryRow(ctx, `
			SELECT revoked, grace_ciphertext, grace_expires_at
			FROM refresh_tokens WHERE id = $1`, tokenID,
		).Scan(&revoked, &graceCiphertext, &graceExpiresAt); err != nil {
			t.Fatalf("read refresh-token state: %v", err)
		}
		if revoked != wantRevoked {
			t.Fatalf("revoked=%t, want %t", revoked, wantRevoked)
		}
		gotGrace := len(graceCiphertext) > 0 || graceExpiresAt != nil
		if gotGrace != wantGrace {
			t.Fatalf("grace material present=%t, want %t", gotGrace, wantGrace)
		}
	}

	t.Run("refresh-cookie revocation confirms one active family mutation", func(t *testing.T) {
		userID := createUser()
		familyID := uuid.New()
		tokenID := storeFamilyToken(userID, familyID)
		repo := NewRefreshTokenRepo(pool)

		event := AuthAuditEvent{
			EventType:     "auth.logout",
			Outcome:       "success",
			ActorID:       &userID,
			SubjectUserID: &userID,
			AuthMethod:    "refresh",
		}
		if err := repo.RevokeFamilyWithAudit(ctx, familyID, event); err != nil {
			t.Fatalf("revoke active family with audit: %v", err)
		}
		assertFamilyState(tokenID, true, false)
		var auditCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events WHERE event_type = 'auth.logout' AND session_family_id = $1`, familyID).Scan(&auditCount); err != nil {
			t.Fatalf("count successful cookie logout audit: %v", err)
		}
		if auditCount != 1 {
			t.Fatalf("expected one transactional cookie logout audit, got %d", auditCount)
		}

		if err := repo.RevokeFamilyWithAudit(ctx, familyID, event); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("repeat revocation must not claim another mutation; got %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events WHERE event_type = 'auth.logout' AND session_family_id = $1`, familyID).Scan(&auditCount); err != nil {
			t.Fatalf("recount cookie logout audit after repeat: %v", err)
		}
		if auditCount != 1 {
			t.Fatalf("repeat revocation must not add a success audit, got %d", auditCount)
		}
		if err := repo.RevokeFamily(ctx, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("unknown family must return pgx.ErrNoRows; got %v", err)
		}
	})

	t.Run("Bearer revocation is user-bound and confirms one active family mutation", func(t *testing.T) {
		ownerID := createUser()
		foreignUserID := createUser()
		familyID := uuid.New()
		tokenID := storeFamilyToken(ownerID, familyID)
		repo := NewRefreshTokenRepo(pool)

		if err := repo.RevokeFamilyByUser(ctx, foreignUserID, familyID); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("foreign user must not revoke family; got %v", err)
		}
		assertFamilyState(tokenID, false, true)

		event := AuthAuditEvent{
			EventType:     "auth.session.revoke",
			Outcome:       "success",
			ActorID:       &ownerID,
			SubjectUserID: &ownerID,
			AuthMethod:    "bearer",
		}
		if err := repo.RevokeFamilyByUserWithAudit(ctx, ownerID, familyID, event); err != nil {
			t.Fatalf("revoke owned active family with audit: %v", err)
		}
		assertFamilyState(tokenID, true, false)
		var auditCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events WHERE event_type = 'auth.session.revoke' AND session_family_id = $1`, familyID).Scan(&auditCount); err != nil {
			t.Fatalf("count successful Bearer logout audit: %v", err)
		}
		if auditCount != 1 {
			t.Fatalf("expected one transactional Bearer logout audit, got %d", auditCount)
		}

		if err := repo.RevokeFamilyByUserWithAudit(ctx, ownerID, familyID, event); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("repeat owned-family revocation must not claim a mutation; got %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM auth_audit_events WHERE event_type = 'auth.session.revoke' AND session_family_id = $1`, familyID).Scan(&auditCount); err != nil {
			t.Fatalf("recount Bearer logout audit after repeat: %v", err)
		}
		if auditCount != 1 {
			t.Fatalf("repeat revocation must not add a success audit, got %d", auditCount)
		}
	})
}
