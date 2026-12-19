package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/apierr"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestService_ListSessionsAndRevoke(t *testing.T) {
	repo := newMemoryRefreshTokenRepo()
	svc := &Service{
		jwtSecret:   "test-secret-key-that-is-at-least-32-bytes-long",
		refreshRepo: repo,
		atomicAudit: &stubAtomicAudit{},
	}

	ctx := context.Background()
	userID := uuid.New()
	user := &domain.User{
		ID:           userID,
		Role:         domain.RoleTenant,
		TokenVersion: 1,
	}

	// 1. Issue session 1 (iPhone Safari)
	ua1 := "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Mobile/15E148 Safari/604.1"
	ip1 := "203.0.113.1"
	acc1, ref1, err := svc.IssueSessionWithClient(ctx, user, ua1, ip1)
	if err != nil {
		t.Fatalf("IssueSessionWithClient 1: %v", err)
	}

	claims1, err := VerifyToken(svc.jwtSecret, acc1)
	if err != nil {
		t.Fatalf("VerifyToken 1: %v", err)
	}
	if claims1.FamilyID == nil {
		t.Fatal("expected FamilyID in claims1")
	}

	// 2. Issue session 2 (Windows Chrome)
	ua2 := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36"
	ip2 := "198.51.100.2"
	_, _, err = svc.IssueSessionWithClient(ctx, user, ua2, ip2)
	if err != nil {
		t.Fatalf("IssueSessionWithClient 2: %v", err)
	}

	// 3. List active sessions from perspective of Session 1
	sessions, err := svc.ListSessions(ctx, userID, claims1.FamilyID, ref1)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("expected 2 active sessions, got %d", len(sessions))
	}

	var currentCount int
	var otherSessionID uuid.UUID
	for _, s := range sessions {
		if s.IsCurrent {
			currentCount++
			if s.ID != *claims1.FamilyID {
				t.Errorf("expected current session ID to match claims1 family ID %v, got %v", *claims1.FamilyID, s.ID)
			}
			if s.DeviceLabel != "Safari on iPhone" {
				t.Errorf("expected Safari on iPhone, got %s", s.DeviceLabel)
			}
		} else {
			otherSessionID = s.ID
			if s.DeviceLabel != "Chrome on Windows" {
				t.Errorf("expected Chrome on Windows, got %s", s.DeviceLabel)
			}
		}
	}
	if currentCount != 1 {
		t.Errorf("expected exactly 1 current session, got %d", currentCount)
	}

	// 4. Revoke the other session
	if err := svc.RevokeDeviceSession(ctx, userID, otherSessionID); err != nil {
		t.Fatalf("RevokeDeviceSession: %v", err)
	}

	// 5. List active sessions again
	sessionsAfter, err := svc.ListSessions(ctx, userID, claims1.FamilyID, ref1)
	if err != nil {
		t.Fatalf("ListSessions after revoke: %v", err)
	}
	if len(sessionsAfter) != 1 {
		t.Fatalf("expected 1 active session after revoke, got %d", len(sessionsAfter))
	}
	if sessionsAfter[0].ID != *claims1.FamilyID {
		t.Errorf("expected remaining session to be session 1, got %v", sessionsAfter[0].ID)
	}
}

func TestService_RevokeOtherSessions(t *testing.T) {
	repo := newMemoryRefreshTokenRepo()
	svc := &Service{
		jwtSecret:   "test-secret-key-that-is-at-least-32-bytes-long",
		refreshRepo: repo,
		atomicAudit: &stubAtomicAudit{},
	}

	ctx := context.Background()
	userID := uuid.New()
	user := &domain.User{
		ID:           userID,
		Role:         domain.RoleTenant,
		TokenVersion: 1,
	}

	// 1. Issue current session (Session 1)
	acc1, ref1, err := svc.IssueSessionWithClient(ctx, user, "Safari on iPhone", "203.0.113.1")
	if err != nil {
		t.Fatalf("IssueSessionWithClient 1: %v", err)
	}
	claims1, err := VerifyToken(svc.jwtSecret, acc1)
	if err != nil || claims1.FamilyID == nil {
		t.Fatalf("VerifyToken 1: %v", err)
	}

	// 2. Issue other sessions (Session 2 and Session 3)
	_, _, err = svc.IssueSessionWithClient(ctx, user, "Chrome on Windows", "198.51.100.2")
	if err != nil {
		t.Fatalf("IssueSessionWithClient 2: %v", err)
	}
	_, _, err = svc.IssueSessionWithClient(ctx, user, "Firefox on Linux", "198.51.100.3")
	if err != nil {
		t.Fatalf("IssueSessionWithClient 3: %v", err)
	}

	// 3. Confirm 3 active sessions exist
	sessions, err := svc.ListSessions(ctx, userID, claims1.FamilyID, ref1)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 3 {
		t.Fatalf("expected 3 active sessions, got %d", len(sessions))
	}

	// 4. Revoke other sessions from the perspective of Session 1
	if err := svc.RevokeOtherSessions(ctx, userID, claims1.FamilyID, ref1); err != nil {
		t.Fatalf("RevokeOtherSessions: %v", err)
	}

	// 5. Assert only Session 1 remains active
	remaining, err := svc.ListSessions(ctx, userID, claims1.FamilyID, ref1)
	if err != nil {
		t.Fatalf("ListSessions after revoke others: %v", err)
	}
	if len(remaining) != 1 {
		t.Fatalf("expected exactly 1 remaining session, got %d", len(remaining))
	}
	if remaining[0].ID != *claims1.FamilyID {
		t.Errorf("expected remaining session to be current session %v, got %v", *claims1.FamilyID, remaining[0].ID)
	}
	if !remaining[0].IsCurrent {
		t.Errorf("expected remaining session to be marked as is_current")
	}

	// 6. Assert error when neither family ID nor refresh token is provided
	if err := svc.RevokeOtherSessions(ctx, userID, nil, ""); err != ErrNoCurrentSession {
		t.Errorf("expected ErrNoCurrentSession, got %v", err)
	}
}

func TestRevokeDeviceSession_AccessJWTInvalidatedImmediately(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ResetRevokedFamilyCache()
	defer ResetRevokedFamilyCache()

	secret := "test-secret-key-that-is-at-least-32-bytes-long"
	repo := newMemoryRefreshTokenRepo()
	svc := &Service{
		jwtSecret:   secret,
		refreshRepo: repo,
		atomicAudit: &stubAtomicAudit{},
	}

	ctx := context.Background()
	userID := uuid.New()
	user := &domain.User{
		ID:           userID,
		Role:         domain.RoleTenant,
		TokenVersion: 1,
	}

	// 1. Issue access tokens for two distinct sessions (Device A and Device B)
	accA, _, err := svc.IssueSessionWithClient(ctx, user, "Safari on iPhone", "203.0.113.1")
	if err != nil {
		t.Fatalf("issue session A: %v", err)
	}
	claimsA, err := VerifyToken(secret, accA)
	if err != nil || claimsA.FamilyID == nil {
		t.Fatalf("verify token A: %v", err)
	}

	accB, _, err := svc.IssueSessionWithClient(ctx, user, "Chrome on Windows", "198.51.100.2")
	if err != nil {
		t.Fatalf("issue session B: %v", err)
	}
	claimsB, err := VerifyToken(secret, accB)
	if err != nil || claimsB.FamilyID == nil {
		t.Fatalf("verify token B: %v", err)
	}

	// 2. Set up test router with RequireOwnerOrManagerOrTenant middleware
	router := gin.New()
	router.GET("/protected", RequireOwnerOrManagerOrTenant(secret, nil), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// Both tokens initially succeed (200 OK)
	reqA1 := httptest.NewRequest(http.MethodGet, "/protected", nil)
	reqA1.Header.Set("Authorization", "Bearer "+accA)
	wA1 := httptest.NewRecorder()
	router.ServeHTTP(wA1, reqA1)
	if wA1.Code != http.StatusOK {
		t.Fatalf("expected 200 for token A, got %d", wA1.Code)
	}

	reqB1 := httptest.NewRequest(http.MethodGet, "/protected", nil)
	reqB1.Header.Set("Authorization", "Bearer "+accB)
	wB1 := httptest.NewRecorder()
	router.ServeHTTP(wB1, reqB1)
	if wB1.Code != http.StatusOK {
		t.Fatalf("expected 200 for token B, got %d", wB1.Code)
	}

	// 3. Revoke Device A's session family
	if err := svc.RevokeDeviceSession(ctx, userID, *claimsA.FamilyID); err != nil {
		t.Fatalf("RevokeDeviceSession A: %v", err)
	}

	// 4. Token A must immediately fail with 401 Unauthorized and auth.accessRevoked
	reqA2 := httptest.NewRequest(http.MethodGet, "/protected", nil)
	reqA2.Header.Set("Authorization", "Bearer "+accA)
	wA2 := httptest.NewRecorder()
	router.ServeHTTP(wA2, reqA2)
	if wA2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for revoked token A, got %d", wA2.Code)
	}
	if !strings.Contains(wA2.Body.String(), string(apierr.CodeAuthAccessRevoked)) {
		t.Fatalf("expected CodeAuthAccessRevoked in body, got: %s", wA2.Body.String())
	}

	// 5. Token B must still succeed (unaffected session family)
	reqB2 := httptest.NewRequest(http.MethodGet, "/protected", nil)
	reqB2.Header.Set("Authorization", "Bearer "+accB)
	wB2 := httptest.NewRecorder()
	router.ServeHTTP(wB2, reqB2)
	if wB2.Code != http.StatusOK {
		t.Fatalf("expected 200 for unaffected token B, got %d", wB2.Code)
	}
}

type errRevokeRefreshRepo struct {
	*memoryRefreshTokenRepo
	revokeErr error
}

func (r *errRevokeRefreshRepo) RevokeFamilyByUser(_ context.Context, _, _ uuid.UUID) error {
	return r.revokeErr
}

func TestRevokeDeviceSession_CrossUserAndErrorDoNotPoisonCache(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-that-is-at-least-32-bytes-long"

	t.Run("cross-user family revocation returns ErrSessionNotFound without poisoning cache or DB", func(t *testing.T) {
		ResetRevokedFamilyCache()
		defer ResetRevokedFamilyCache()

		repo := newMemoryRefreshTokenRepo()
		svc := &Service{jwtSecret: secret, refreshRepo: repo, atomicAudit: &stubAtomicAudit{}}
		ctx := context.Background()

		userA := &domain.User{ID: uuid.New(), Role: domain.RoleTenant, TokenVersion: 1}
		userB := &domain.User{ID: uuid.New(), Role: domain.RoleTenant, TokenVersion: 1}

		_, _, err := svc.IssueSessionWithClient(ctx, userA, "UserA", "203.0.113.1")
		if err != nil {
			t.Fatalf("issue userA: %v", err)
		}
		accB, refB, err := svc.IssueSessionWithClient(ctx, userB, "UserB", "203.0.113.2")
		if err != nil {
			t.Fatalf("issue userB: %v", err)
		}
		claimsB, err := VerifyToken(secret, accB)
		if err != nil || claimsB.FamilyID == nil {
			t.Fatalf("verify token B: %v", err)
		}

		// User A tries to revoke User B's session family
		err = svc.RevokeDeviceSession(ctx, userA.ID, *claimsB.FamilyID)
		if !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("expected ErrSessionNotFound, got %v", err)
		}
		if IsFamilyRevoked(*claimsB.FamilyID) {
			t.Fatalf("expected User B's family NOT to be poisoned in revokedFamilyCache")
		}

		// User B's access token must still succeed
		router := gin.New()
		router.GET("/protected", RequireOwnerOrManagerOrTenant(secret, nil), func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"status": "ok"})
		})
		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+accB)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 for User B token, got %d body=%s", w.Code, w.Body.String())
		}

		// User B's session must still be active in DB
		sessionsB, err := svc.ListSessions(ctx, userB.ID, claimsB.FamilyID, refB)
		if err != nil || len(sessionsB) != 1 {
			t.Fatalf("expected User B to still have 1 active session, got len=%d err=%v", len(sessionsB), err)
		}
	})

	t.Run("unknown family ID returns ErrSessionNotFound without poisoning cache", func(t *testing.T) {
		ResetRevokedFamilyCache()
		defer ResetRevokedFamilyCache()

		repo := newMemoryRefreshTokenRepo()
		svc := &Service{jwtSecret: secret, refreshRepo: repo, atomicAudit: &stubAtomicAudit{}}
		unknownID := uuid.New()

		err := svc.RevokeDeviceSession(context.Background(), uuid.New(), unknownID)
		if !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("expected ErrSessionNotFound, got %v", err)
		}
		if IsFamilyRevoked(unknownID) {
			t.Fatalf("expected unknown family ID NOT to be added to revokedFamilyCache")
		}
	})

	t.Run("database failure returns error without poisoning cache", func(t *testing.T) {
		ResetRevokedFamilyCache()
		defer ResetRevokedFamilyCache()

		dbErr := errors.New("db connection failed")
		repo := &errRevokeRefreshRepo{
			memoryRefreshTokenRepo: newMemoryRefreshTokenRepo(),
			revokeErr:              dbErr,
		}
		svc := &Service{jwtSecret: secret, refreshRepo: repo, atomicAudit: &stubAtomicAudit{}}
		familyID := uuid.New()

		err := svc.RevokeDeviceSession(context.Background(), uuid.New(), familyID)
		if !errors.Is(err, dbErr) {
			t.Fatalf("expected dbErr, got %v", err)
		}
		if IsFamilyRevoked(familyID) {
			t.Fatalf("expected family ID NOT to be added to revokedFamilyCache on DB error")
		}
	})
}

type failListActiveRefreshRepo struct {
	*memoryRefreshTokenRepo
	listErr   error
	revokeErr error
}

func (r *failListActiveRefreshRepo) ListActiveSessions(_ context.Context, _ uuid.UUID) ([]domain.ActiveSession, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.memoryRefreshTokenRepo.ListActiveSessions(context.Background(), uuid.Nil)
}

func (r *failListActiveRefreshRepo) RevokeAllExceptFamily(ctx context.Context, userID, exceptFamilyID uuid.UUID) ([]uuid.UUID, error) {
	if r.revokeErr != nil {
		return nil, r.revokeErr
	}
	return r.memoryRefreshTokenRepo.RevokeAllExceptFamily(ctx, userID, exceptFamilyID)
}

type stubRevokeOtherUserRepo struct {
	user *domain.User
}

func (s *stubRevokeOtherUserRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	return s.user, nil
}
func (s *stubRevokeOtherUserRepo) IsFamilyActive(_ context.Context, _ uuid.UUID) (bool, error) {
	return true, nil
}

func TestRevokeOtherSessions_DeterministicInvalidationAndErrorPropagation(t *testing.T) {
	secret := "test-jwt-secret-at-least-32-chars-long"
	ctx := context.Background()

	t.Run("revokes multiple families even if ListActiveSessions would fail, preserves current family, and invalidates tokens", func(t *testing.T) {
		ResetRevokedFamilyCache()
		defer ResetRevokedFamilyCache()

		mem := newMemoryRefreshTokenRepo()
		repo := &failListActiveRefreshRepo{
			memoryRefreshTokenRepo: mem,
			listErr:                errors.New("list failed"),
		}
		userID := uuid.New()
		ownerUser := &domain.User{ID: userID, Role: domain.RoleOwner, TokenVersion: 1}
		users := &stubRevokeOtherUserRepo{user: ownerUser}
		svc := &Service{jwtSecret: secret, refreshRepo: repo, atomicAudit: &stubAtomicAudit{}}

		keepFamily := uuid.New()
		fam2 := uuid.New()
		fam3 := uuid.New()
		now := time.Now()
		for i, fid := range []uuid.UUID{keepFamily, fam2, fam2, fam3} {
			_ = mem.StoreRefreshToken(ctx, &domain.RefreshToken{
				ID:        uuid.New(),
				UserID:    userID,
				FamilyID:  fid,
				TokenHash: uuid.NewString(),
				ExpiresAt: now.Add(time.Hour),
				CreatedAt: now.Add(time.Duration(i) * time.Second),
			})
		}
		SetFamilyCachedActive(fam2)
		SetFamilyCachedActive(fam3)

		if err := svc.RevokeOtherSessions(ctx, userID, &keepFamily, ""); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if IsFamilyRevoked(keepFamily) {
			t.Fatalf("expected kept family NOT to be revoked")
		}
		if !IsFamilyRevoked(fam2) || !IsFamilyRevoked(fam3) {
			t.Fatalf("expected both other families to be marked revoked immediately")
		}
		if IsFamilyCachedActive(fam2) || IsFamilyCachedActive(fam3) {
			t.Fatalf("expected active family cache to be cleared for revoked families")
		}

		// Outstanding access token for fam2 must fail immediately.
		tok2, err := IssueAccessTokenWithFamily(secret, ownerUser, &fam2)
		if err != nil {
			t.Fatalf("sign tok2: %v", err)
		}
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.GET("/me", RequireOwner(secret, users), func(c *gin.Context) { c.Status(http.StatusOK) })
		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		req.Header.Set("Authorization", "Bearer "+tok2)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for revoked fam2 access token, got %d", w.Code)
		}
	})

	t.Run("propagates repository error without invalidating families", func(t *testing.T) {
		ResetRevokedFamilyCache()
		defer ResetRevokedFamilyCache()

		dbErr := errors.New("revoke failed")
		repo := &failListActiveRefreshRepo{
			memoryRefreshTokenRepo: newMemoryRefreshTokenRepo(),
			revokeErr:              dbErr,
		}
		svc := &Service{jwtSecret: secret, refreshRepo: repo, atomicAudit: &stubAtomicAudit{}}
		keepFamily := uuid.New()
		err := svc.RevokeOtherSessions(ctx, uuid.New(), &keepFamily, "")
		if !errors.Is(err, dbErr) {
			t.Fatalf("expected dbErr, got %v", err)
		}
	})
}

func TestRevokeSessionWithDetailsConfirmsOnlyAnActiveFamilyMutation(t *testing.T) {
	repo := newMemoryRefreshTokenRepo()
	user := &domain.User{ID: uuid.New(), Role: domain.RoleTenant, TokenVersion: 1}
	svc := &Service{
		jwtSecret:   "test-secret-key-that-is-at-least-32-bytes-long",
		refreshRepo: repo,
		users: &memoryUserRepo{
			users: map[uuid.UUID]*domain.User{
				user.ID: user,
			},
		},
		atomicAudit: &stubAtomicAudit{},
	}
	ctx := context.Background()

	_, originalRefresh, err := svc.IssueSessionWithClient(ctx, user, "test device", "203.0.113.9")
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}
	_, rotatedRefresh, _, err := svc.RotateRefreshTokenWithClient(ctx, originalRefresh, "test device", "203.0.113.9")
	if err != nil {
		t.Fatalf("rotate session: %v", err)
	}

	// A rotated predecessor still identifies its family while a successor remains active.
	first, err := svc.RevokeSessionWithDetails(ctx, originalRefresh)
	if err != nil {
		t.Fatalf("revoke family through rotated predecessor: %v", err)
	}
	if first == nil {
		t.Fatal("expected active successor family to be revoked through its predecessor")
	}

	// A repeat cannot claim a second revocation after every family token is revoked.
	second, err := svc.RevokeSessionWithDetails(ctx, rotatedRefresh)
	if err != nil {
		t.Fatalf("repeat revoke: %v", err)
	}
	if second != nil {
		t.Fatalf("expected nil details when no active family token remains, got %+v", second)
	}
}

func TestRevokeDeviceSessionFailsWhenSessionRepositoryIsUnavailable(t *testing.T) {
	svc := &Service{}
	err := svc.RevokeDeviceSession(context.Background(), uuid.New(), uuid.New())
	if !errors.Is(err, ErrSessionRepositoryUnavailable) {
		t.Fatalf("expected ErrSessionRepositoryUnavailable, got %v", err)
	}
}

func TestRevokeSessionWithDetailsFailsWhenSessionRepositoryIsUnavailable(t *testing.T) {
	svc := &Service{}
	_, err := svc.RevokeSessionWithDetails(context.Background(), "refresh-token")
	if !errors.Is(err, ErrSessionRepositoryUnavailable) {
		t.Fatalf("expected ErrSessionRepositoryUnavailable, got %v", err)
	}
}

func TestRevokeFamilyCheckedRemainsIdempotentForAlreadyRevokedFamily(t *testing.T) {
	repo := newMemoryRefreshTokenRepo()
	svc := &Service{refreshRepo: repo}
	familyID := uuid.New()

	if err := svc.revokeFamilyChecked(context.Background(), familyID); err != nil {
		t.Fatalf("already-revoked family must remain idempotent outside logout: %v", err)
	}
}
