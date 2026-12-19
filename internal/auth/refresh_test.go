package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type memoryRefreshTokenRepo struct {
	mu         sync.Mutex
	tokens     map[string]*domain.RefreshToken
	byID       map[uuid.UUID]*domain.RefreshToken
	replacedBy map[uuid.UUID]uuid.UUID
}

func newMemoryRefreshTokenRepo() *memoryRefreshTokenRepo {
	return &memoryRefreshTokenRepo{
		tokens:     make(map[string]*domain.RefreshToken),
		byID:       make(map[uuid.UUID]*domain.RefreshToken),
		replacedBy: make(map[uuid.UUID]uuid.UUID),
	}
}

func (m *memoryRefreshTokenRepo) StoreRefreshToken(ctx context.Context, rt *domain.RefreshToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[rt.TokenHash] = rt
	m.byID[rt.ID] = rt
	return nil
}

func (m *memoryRefreshTokenRepo) StoreRefreshTokenWithAuditHook(ctx context.Context, rt *domain.RefreshToken, ev postgres.AuthAuditEvent, auditTxFn func(context.Context, pgx.Tx, postgres.AuthAuditEvent) (func(), error)) (func(), error) {
	if auditTxFn == nil {
		return nil, ErrAtomicAuditUnavailable
	}
	onCommit, err := auditTxFn(ctx, nil, ev)
	if err != nil {
		return nil, err
	}
	if err := m.StoreRefreshToken(ctx, rt); err != nil {
		return nil, err
	}
	if onCommit != nil {
		onCommit()
	}
	return nil, nil
}

func (m *memoryRefreshTokenRepo) RotateTokenWithAuditHookTx(ctx context.Context, oldHash string, newRT *domain.RefreshToken, successEv, _ *postgres.AuthAuditEvent, auditTxFn func(context.Context, pgx.Tx, postgres.AuthAuditEvent) (func(), error)) (*domain.RefreshToken, func(), error) {
	if auditTxFn == nil {
		return nil, nil, ErrAtomicAuditUnavailable
	}
	rt, err := m.RotateTokenTx(ctx, oldHash, newRT)
	if err != nil {
		if errors.Is(err, domain.ErrGraceWindow) {
			return rt, nil, err
		}
		return nil, nil, err
	}
	var ev postgres.AuthAuditEvent
	if successEv != nil {
		ev = *successEv
	}
	onCommit, err := auditTxFn(ctx, nil, ev)
	if err != nil {
		return nil, nil, err
	}
	if onCommit != nil {
		onCommit()
	}
	return rt, nil, nil
}

func (m *memoryRefreshTokenRepo) GetRefreshTokenByHash(ctx context.Context, hash string) (*domain.RefreshToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	oldRT, ok := m.tokens[hash]
	if !ok {
		return nil, domain.ErrRefreshTokenNotFound
	}
	return oldRT, nil
}

func (m *memoryRefreshTokenRepo) RevokeRefreshToken(ctx context.Context, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt, ok := m.byID[id]; ok {
		rt.Revoked = true
		now := time.Now()
		rt.RevokedAt = &now
	}
	return nil
}

func (m *memoryRefreshTokenRepo) RevokeFamily(ctx context.Context, familyID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	affected := 0
	for _, rt := range m.tokens {
		if rt.FamilyID == familyID && !rt.Revoked {
			rt.Revoked = true
			if rt.RevokedAt == nil {
				rt.RevokedAt = &now
			}
			affected++
		}
	}
	if affected == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (m *memoryRefreshTokenRepo) RevokeUserTokens(ctx context.Context, userID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for _, rt := range m.tokens {
		if rt.UserID == userID {
			rt.Revoked = true
			if rt.RevokedAt == nil {
				rt.RevokedAt = &now
			}
		}
	}
	return nil
}

func (m *memoryRefreshTokenRepo) RevokeFamilyByUser(ctx context.Context, userID, familyID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	affected := 0
	for _, rt := range m.tokens {
		if rt.UserID == userID && rt.FamilyID == familyID && !rt.Revoked {
			rt.Revoked = true
			if rt.RevokedAt == nil {
				rt.RevokedAt = &now
			}
			affected++
		}
	}
	if affected == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (m *memoryRefreshTokenRepo) RevokeAllExceptFamily(ctx context.Context, userID, exceptFamilyID uuid.UUID) ([]uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	seen := make(map[uuid.UUID]struct{})
	var revokedFamilies []uuid.UUID
	for _, rt := range m.tokens {
		if rt.UserID == userID && rt.FamilyID != exceptFamilyID && !rt.Revoked {
			rt.Revoked = true
			if rt.RevokedAt == nil {
				rt.RevokedAt = &now
			}
			if _, ok := seen[rt.FamilyID]; !ok {
				seen[rt.FamilyID] = struct{}{}
				revokedFamilies = append(revokedFamilies, rt.FamilyID)
			}
		}
	}
	return revokedFamilies, nil
}

func (m *memoryRefreshTokenRepo) ListActiveSessions(ctx context.Context, userID uuid.UUID) ([]domain.ActiveSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	activeByFamily := make(map[uuid.UUID]*domain.RefreshToken)
	for _, rt := range m.tokens {
		if rt.UserID == userID && !rt.Revoked && rt.ExpiresAt.After(time.Now()) {
			curr, exists := activeByFamily[rt.FamilyID]
			if !exists || rt.LastUsedAt.After(curr.LastUsedAt) {
				activeByFamily[rt.FamilyID] = rt
			}
		}
	}
	var res []domain.ActiveSession
	for _, rt := range activeByFamily {
		ua := ""
		if rt.UserAgent != nil {
			ua = *rt.UserAgent
		}
		ip := ""
		if rt.IPAddress != nil {
			ip = *rt.IPAddress
		}
		res = append(res, domain.ActiveSession{
			ID:          rt.FamilyID,
			DeviceLabel: ParseDeviceLabel(ua),
			UserAgent:   ua,
			IPAddress:   ip,
			LastSeen:    rt.LastUsedAt,
			CreatedAt:   rt.FamilyStartedAt,
		})
	}
	return res, nil
}

func (m *memoryRefreshTokenRepo) RotateTokenTx(ctx context.Context, oldHash string, newRT *domain.RefreshToken) (*domain.RefreshToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	oldRT, ok := m.tokens[oldHash]
	if !ok {
		return nil, domain.ErrRefreshTokenNotFound
	}

	familyStarted := oldRT.FamilyStartedAt
	if familyStarted.IsZero() {
		familyStarted = oldRT.CreatedAt
	}

	if oldRT.Revoked {
		var activeCount int
		for _, rt := range m.tokens {
			if rt.FamilyID == oldRT.FamilyID && !rt.Revoked && time.Now().Before(rt.ExpiresAt) {
				activeCount++
			}
		}

		// Grace window check (domain.RefreshGraceWindow, only if family is not already nuked).
		// Matches Postgres RotateTokenTx: walk replacedBy to find the active leaf and return
		// (leaf, domain.ErrGraceWindow) without minting a new token.
		successorID, hasSuccessor := m.replacedBy[oldRT.ID]
		if activeCount > 0 && oldRT.RevokedAt != nil && time.Since(*oldRT.RevokedAt) <= domain.RefreshGraceWindow && hasSuccessor {
			var leaf *domain.RefreshToken
			walkID := successorID
			for depth := 0; depth < 16 && walkID != uuid.Nil; depth++ {
				node, exists := m.byID[walkID]
				if !exists {
					break
				}
				if !node.Revoked {
					if !time.Now().After(node.ExpiresAt) {
						leafCopy := *node
						if leafCopy.GraceExpiresAt != nil && time.Now().UTC().After(*leafCopy.GraceExpiresAt) {
							leafCopy.GraceCiphertext = nil
						}
						leaf = &leafCopy
					}
					break
				}
				walkID = m.replacedBy[node.ID]
			}
			if leaf != nil {
				return leaf, domain.ErrGraceWindow
			}
		}
		// Grace window exceeded or family already nuked -> revoke family & scrub grace material
		now := time.Now()
		for _, rt := range m.tokens {
			if rt.FamilyID == oldRT.FamilyID {
				rt.Revoked = true
				if rt.RevokedAt == nil {
					rt.RevokedAt = &now
				}
				rt.GraceCiphertext = nil
				rt.GraceExpiresAt = nil
			}
		}
		return nil, domain.ErrReplayDetected
	}

	// 90-day ceiling check
	if time.Since(familyStarted) > 90*24*time.Hour {
		return nil, domain.ErrRefreshTokenExpired
	}

	if time.Now().After(oldRT.ExpiresAt) {
		return nil, domain.ErrRefreshTokenExpired
	}

	newRT.ID = uuid.New()
	newRT.UserID = oldRT.UserID
	newRT.FamilyID = oldRT.FamilyID
	newRT.FamilyStartedAt = familyStarted
	newRT.CreatedAt = time.Now()
	newRT.Revoked = false

	now := time.Now()
	oldRT.Revoked = true
	oldRT.RevokedAt = &now

	m.tokens[newRT.TokenHash] = newRT
	m.byID[newRT.ID] = newRT
	m.replacedBy[oldRT.ID] = newRT.ID

	return newRT, nil
}

func (m *memoryRefreshTokenRepo) PurgeExpiredTokens(ctx context.Context, olderThan time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := time.Now().Add(-olderThan)
	var count int64
	for hash, rt := range m.tokens {
		if rt.ExpiresAt.Before(cutoff) {
			delete(m.tokens, hash)
			delete(m.byID, rt.ID)
			count++
		}
	}
	return count, nil
}

type memoryUserRepo struct {
	users map[uuid.UUID]*domain.User
}

func (u *memoryUserRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	usr, ok := u.users[id]
	if !ok {
		return nil, ErrNoAccount
	}
	return usr, nil
}

func (u *memoryUserRepo) Create(ctx context.Context, user *domain.User) error {
	u.users[user.ID] = user
	return nil
}

func (u *memoryUserRepo) GetByPhone(ctx context.Context, phone string) (*domain.User, error) {
	for _, usr := range u.users {
		if usr.Phone == phone {
			return usr, nil
		}
	}
	return nil, ErrNoAccount
}

func (u *memoryUserRepo) GetByEmail(ctx context.Context, email string) (*domain.User, error) {
	for _, usr := range u.users {
		if usr.Email == email {
			return usr, nil
		}
	}
	return nil, ErrNoAccount
}

func (u *memoryUserRepo) GetByFirebaseUID(ctx context.Context, uid string) (*domain.User, error) {
	for _, usr := range u.users {
		if usr.FirebaseUID != nil && *usr.FirebaseUID == uid {
			return usr, nil
		}
	}
	return nil, ErrNoAccount
}

func (u *memoryUserRepo) Update(ctx context.Context, user *domain.User) error {
	u.users[user.ID] = user
	return nil
}

func (u *memoryUserRepo) Delete(ctx context.Context, id uuid.UUID) error {
	delete(u.users, id)
	return nil
}

func (u *memoryUserRepo) List(ctx context.Context) ([]*domain.User, error) {
	var list []*domain.User
	for _, usr := range u.users {
		list = append(list, usr)
	}
	return list, nil
}

func (u *memoryUserRepo) IncrementTokenVersion(ctx context.Context, id uuid.UUID) error {
	if usr, ok := u.users[id]; ok {
		usr.TokenVersion++
	}
	return nil
}

func (u *memoryUserRepo) LinkFirebaseUID(ctx context.Context, userID uuid.UUID, firebaseUID string) error {
	if usr, ok := u.users[userID]; ok {
		usr.FirebaseUID = &firebaseUID
	}
	return nil
}

func (u *memoryUserRepo) TouchLogin(ctx context.Context, id uuid.UUID) error {
	return nil
}

func (u *memoryUserRepo) SetPropertyID(ctx context.Context, userID, propertyID uuid.UUID) error {
	if usr, ok := u.users[userID]; ok {
		usr.PropertyID = &propertyID
	}
	return nil
}

func TestRefreshTokenFamilyRotation(t *testing.T) {
	ctx := context.Background()
	refreshRepo := newMemoryRefreshTokenRepo()
	userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}

	user := &domain.User{
		ID:           uuid.New(),
		Phone:        "+919876543210",
		Role:         domain.RoleOwner,
		TokenVersion: 1,
	}
	_ = userRepo.Create(ctx, user)

	svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", "jwt-secret-very-secure-1234567890")
	svc.SetRefreshTokenRepo(refreshRepo)
	svc.SetAtomicAudit(&stubAtomicAudit{})

	// Step 1: Initial Session Issuance
	accToken1, refToken1, err := svc.IssueSession(ctx, user)
	if err != nil {
		t.Fatalf("unexpected error issuing session: %v", err)
	}
	if accToken1 == "" || refToken1 == "" {
		t.Fatalf("expected non-empty access and refresh tokens")
	}

	// Verify claims of access token (TTL ~15 minutes)
	claims1, err := VerifyToken("jwt-secret-very-secure-1234567890", accToken1)
	if err != nil {
		t.Fatalf("verify access token 1 failed: %v", err)
	}
	if claims1.UserID != user.ID {
		t.Errorf("expected user id %s, got %s", user.ID, claims1.UserID)
	}

	// Step 2: First Rotation (refToken1 -> refToken2)
	accToken2, refToken2, rotatedUser, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("unexpected error rotating refresh token: %v", err)
	}
	if refToken2 == refToken1 {
		t.Errorf("expected new refresh token string after rotation")
	}
	if rotatedUser.ID != user.ID {
		t.Errorf("expected user %s, got %s", user.ID, rotatedUser.ID)
	}

	// Step 3: Second Rotation (refToken2 -> refToken3)
	accToken3, refToken3, _, err := svc.RotateRefreshToken(ctx, refToken2)
	if err != nil {
		t.Fatalf("unexpected error rotating refresh token 2: %v", err)
	}
	if refToken3 == refToken2 {
		t.Errorf("expected new refresh token string after rotation 2")
	}
	if accToken3 == accToken2 {
		t.Errorf("expected new access token")
	}
}

func TestRefreshTokenGraceWindowRetry(t *testing.T) {
	ctx := context.Background()
	refreshRepo := newMemoryRefreshTokenRepo()
	userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}

	user := &domain.User{
		ID:           uuid.New(),
		Phone:        "+919876543210",
		Role:         domain.RoleTenant,
		TokenVersion: 1,
	}
	_ = userRepo.Create(ctx, user)

	svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", "jwt-secret-very-secure-1234567890")
	svc.SetRefreshTokenRepo(refreshRepo)
	svc.SetAtomicAudit(&stubAtomicAudit{})

	// Step 1: Issue Session
	_, refToken1, err := svc.IssueSession(ctx, user)
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}

	// Step 2: First rotation (refToken1 -> refToken2)
	_, refToken2, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("first rotation: %v", err)
	}
	if refToken2 == "" {
		t.Fatalf("expected non-empty refToken2")
	}

	// Step 3: Network retransmit of refToken1 within 30s grace window heals the session by minting a child token
	accTokenRetry, refTokenRetry, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("expected grace window to tolerate retransmit, got error: %v", err)
	}
	if accTokenRetry == "" {
		t.Fatalf("expected non-empty access token on grace window retry")
	}
	if refTokenRetry == "" {
		t.Fatalf("expected non-empty refresh token on grace window retry to heal cookie, got empty")
	}
	if refTokenRetry != refToken2 {
		t.Fatalf("expected grace window retry to return exact same successor %q, got %q", refToken2, refTokenRetry)
	}
	if got := len(refreshRepo.tokens); got != 2 {
		t.Fatalf("expected grace window retry not to mint a new token (want 2 tokens, got %d)", got)
	}

	// Second retry within grace window must still return the exact same successor without minting.
	accTokenRetry2, refTokenRetry2, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("expected second grace window retry to succeed, got: %v", err)
	}
	if accTokenRetry2 == "" || refTokenRetry2 != refToken2 {
		t.Fatalf("expected second retry to return same successor %q, got %q", refToken2, refTokenRetry2)
	}
	if got := len(refreshRepo.tokens); got != 2 {
		t.Fatalf("expected repeated grace retries not to mint tokens (want 2 tokens, got %d)", got)
	}

	// Step 4: Verify the healed cookie (refTokenRetry) can be rotated cleanly
	accTokenNext, refTokenNext, _, err := svc.RotateRefreshToken(ctx, refTokenRetry)
	if err != nil {
		t.Fatalf("expected healed refresh token to rotate successfully, got: %v", err)
	}
	if accTokenNext == "" || refTokenNext == "" {
		t.Fatalf("expected valid tokens after rotating healed token")
	}
}

func TestRefreshTokenGraceWindow_ExpiredMaterialAndTamper(t *testing.T) {
	ctx := context.Background()
	refreshRepo := newMemoryRefreshTokenRepo()
	userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}

	user := &domain.User{
		ID:           uuid.New(),
		Phone:        "+919876543210",
		Role:         domain.RoleTenant,
		TokenVersion: 1,
	}
	_ = userRepo.Create(ctx, user)

	svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", "jwt-secret-very-secure-1234567890")
	svc.SetRefreshTokenRepo(refreshRepo)
	svc.SetAtomicAudit(&stubAtomicAudit{})

	_, refToken1, err := svc.IssueSession(ctx, user)
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}
	_, refToken2, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}

	// Tamper with GraceCiphertext on refToken2: retry must still succeed for access token
	// without leaking or returning a forged refresh token.
	h2 := HashRefreshToken(refToken2)
	rt2 := refreshRepo.tokens[h2]
	if len(rt2.GraceCiphertext) == 0 {
		t.Fatalf("expected AEAD GraceCiphertext to be populated on rotated token")
	}
	origCiphertext := append([]byte(nil), rt2.GraceCiphertext...)
	rt2.GraceCiphertext[len(rt2.GraceCiphertext)-1] ^= 0xff

	accTampered, refTampered, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("expected tampered grace ciphertext not to break access refresh, got %v", err)
	}
	if accTampered == "" {
		t.Fatalf("expected access token on grace retry")
	}
	if refTampered != "" {
		t.Fatalf("expected empty refresh token when grace ciphertext is tampered, got %q", refTampered)
	}

	// Restore ciphertext, but expire GraceExpiresAt: retry must not return plaintext.
	rt2.GraceCiphertext = origCiphertext
	expired := time.Now().UTC().Add(-1 * time.Second)
	rt2.GraceExpiresAt = &expired

	_, refExpired, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("expected grace retry with expired grace material to succeed for access token, got %v", err)
	}
	if refExpired != "" {
		t.Fatalf("expected empty refresh token when GraceExpiresAt has passed, got %q", refExpired)
	}
}

func TestRefreshTokenReplayAttackDetection(t *testing.T) {
	ctx := context.Background()
	refreshRepo := newMemoryRefreshTokenRepo()
	userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}

	user := &domain.User{
		ID:           uuid.New(),
		Phone:        "+919876543210",
		Role:         domain.RoleTenant,
		TokenVersion: 1,
	}
	_ = userRepo.Create(ctx, user)

	svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", "jwt-secret-very-secure-1234567890")
	svc.SetRefreshTokenRepo(refreshRepo)
	svc.SetAtomicAudit(&stubAtomicAudit{})

	// Step 1: Issue Session
	_, refToken1, err := svc.IssueSession(ctx, user)
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}

	// Step 2: Legitimate rotation (refToken1 -> refToken2)
	_, refToken2, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("legitimate rotation: %v", err)
	}

	// Fast-forward revoked_at beyond grace window to simulate delayed replay attack
	h1 := HashRefreshToken(refToken1)
	if rt1, ok := refreshRepo.tokens[h1]; ok {
		past := time.Now().Add(-1 * (domain.RefreshGraceWindow + 5*time.Second))
		rt1.RevokedAt = &past
	}

	// Step 3: Attacker replays already-used refToken1
	_, _, _, err = svc.RotateRefreshToken(ctx, refToken1)
	if err == nil || err != ErrReplayDetected {
		t.Fatalf("expected ErrReplayDetected, got %v", err)
	}

	// Step 4: Verification that entire family is invalidated
	// Even the legitimate refToken2 must now fail because family was revoked!
	_, _, _, err = svc.RotateRefreshToken(ctx, refToken2)
	if err == nil || err != ErrReplayDetected {
		t.Fatalf("expected ErrReplayDetected when using refToken2 from revoked family, got %v", err)
	}
}

func TestRefreshTokenSessionCeilingWithPurge(t *testing.T) {
	ctx := context.Background()
	userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}
	refreshRepo := newMemoryRefreshTokenRepo()

	user := &domain.User{
		ID:           uuid.New(),
		Phone:        "9876543210",
		Role:         domain.RoleTenant,
		TokenVersion: 1,
		CreatedAt:    time.Now(),
	}
	_ = userRepo.Create(ctx, user)

	svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", "jwt-secret-very-secure-1234567890")
	svc.SetRefreshTokenRepo(refreshRepo)
	svc.SetAtomicAudit(&stubAtomicAudit{})

	// Step 1: Issue Session
	_, refToken1, err := svc.IssueSession(ctx, user)
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}

	// Step 2: Rotate token to refToken2
	_, refToken2, _, err := svc.RotateRefreshToken(ctx, refToken1)
	if err != nil {
		t.Fatalf("first rotation: %v", err)
	}

	// Step 3: Simulate purge of refToken1 (as done by PurgeExpiredTokens after 24h)
	h1 := HashRefreshToken(refToken1)
	delete(refreshRepo.tokens, h1)

	// Step 4: refToken2 still retains FamilyStartedAt from refToken1
	h2 := HashRefreshToken(refToken2)
	rt2 := refreshRepo.tokens[h2]
	if rt2.FamilyStartedAt.IsZero() {
		t.Fatalf("expected rt2 to have non-zero FamilyStartedAt")
	}

	// Rotate refToken2 to refToken3 succeeds within 90 days
	_, refToken3, _, err := svc.RotateRefreshToken(ctx, refToken2)
	if err != nil {
		t.Fatalf("rotation after root purge should succeed: %v", err)
	}

	// Step 5: Fast forward FamilyStartedAt past 90 days to simulate 90-day ceiling
	h3 := HashRefreshToken(refToken3)
	rt3 := refreshRepo.tokens[h3]
	rt3.FamilyStartedAt = time.Now().Add(-91 * 24 * time.Hour)

	// Rotation of refToken3 MUST fail because family_started_at exceeds 90-day ceiling
	_, _, _, err = svc.RotateRefreshToken(ctx, refToken3)
	if !errors.Is(err, ErrRefreshTokenExpired) {
		t.Fatalf("expected ErrRefreshTokenExpired when exceeding 90-day ceiling, got %v", err)
	}
}

func TestRotateRefreshToken_TenantStatus(t *testing.T) {
	ctx := context.Background()
	jwtSecret := "jwt-secret-very-secure-1234567890"

	for _, tc := range []struct {
		name    string
		status  domain.TenantStatus
		wantErr error
	}{
		{"pending_allocation allowed", domain.TenantStatusPendingAllocation, nil},
		{"vacated denied", domain.TenantStatusVacated, ErrTenantVacated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refreshRepo := newMemoryRefreshTokenRepo()
			userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}
			tenantID := uuid.New()
			propID := uuid.New()
			user := &domain.User{
				ID:           uuid.New(),
				Phone:        "+919876543210",
				Role:         domain.RoleTenant,
				PropertyID:   &propID,
				TenantID:     &tenantID,
				TokenVersion: 1,
			}
			_ = userRepo.Create(ctx, user)
			tenants := &stubTenantsAuth{byID: map[uuid.UUID]*domain.Tenant{
				tenantID: {ID: tenantID, PropertyID: propID, Status: tc.status},
			}}
			svc := NewService(nil, userRepo, tenants, nil, nil, "otp-secret", jwtSecret)
			svc.SetRefreshTokenRepo(refreshRepo)
			svc.SetAtomicAudit(&stubAtomicAudit{})

			_, refToken, err := svc.IssueSession(ctx, user)
			if err != nil {
				t.Fatalf("IssueSession: %v", err)
			}
			_, _, _, err = svc.RotateRefreshToken(ctx, refToken)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("want %v, got %v", tc.wantErr, err)
				}
				if tc.status == domain.TenantStatusVacated {
					// Verify that token family was actively revoked
					tokens, _ := refreshRepo.ListActiveSessions(ctx, user.ID)
					if len(tokens) != 0 {
						t.Fatalf("expected all sessions in family to be revoked, found %d active", len(tokens))
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRotateRefreshToken_Vacated_GraceWindowAndPreCheck(t *testing.T) {
	ctx := context.Background()
	jwtSecret := "jwt-secret-very-secure-1234567890"

	t.Run("pre-check revokes family", func(t *testing.T) {
		refreshRepo := newMemoryRefreshTokenRepo()
		userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}
		tenantID := uuid.New()
		propID := uuid.New()
		user := &domain.User{
			ID:           uuid.New(),
			Phone:        "+919876543210",
			Role:         domain.RoleTenant,
			PropertyID:   &propID,
			TenantID:     &tenantID,
			TokenVersion: 1,
		}
		_ = userRepo.Create(ctx, user)
		tenants := &stubTenantsAuth{byID: map[uuid.UUID]*domain.Tenant{
			tenantID: {ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive},
		}}
		svc := NewService(nil, userRepo, tenants, nil, nil, "otp-secret", jwtSecret)
		svc.SetRefreshTokenRepo(refreshRepo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		_, refToken, err := svc.IssueSession(ctx, user)
		if err != nil {
			t.Fatalf("IssueSession: %v", err)
		}

		// Tenant is marked vacated before rotation attempt:
		tenants.byID[tenantID].Status = domain.TenantStatusVacated

		_, _, _, err = svc.RotateRefreshToken(ctx, refToken)
		if !errors.Is(err, ErrTenantVacated) {
			t.Fatalf("want ErrTenantVacated, got %v", err)
		}

		// Verify family is revoked:
		tokens, _ := refreshRepo.ListActiveSessions(ctx, user.ID)
		if len(tokens) != 0 {
			t.Fatalf("expected all sessions in family to be revoked in pre-check, found %d active", len(tokens))
		}
	})

	t.Run("grace window revokes family", func(t *testing.T) {
		refreshRepo := newMemoryRefreshTokenRepo()
		userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}
		tenantID := uuid.New()
		propID := uuid.New()
		user := &domain.User{
			ID:           uuid.New(),
			Phone:        "+919876543210",
			Role:         domain.RoleTenant,
			PropertyID:   &propID,
			TenantID:     &tenantID,
			TokenVersion: 1,
		}
		_ = userRepo.Create(ctx, user)
		tenants := &stubTenantsAuth{byID: map[uuid.UUID]*domain.Tenant{
			tenantID: {ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive},
		}}
		svc := NewService(nil, userRepo, tenants, nil, nil, "otp-secret", jwtSecret)
		svc.SetRefreshTokenRepo(refreshRepo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		_, refToken, err := svc.IssueSession(ctx, user)
		if err != nil {
			t.Fatalf("IssueSession: %v", err)
		}

		// First rotation succeeds
		_, nextRefToken, _, err := svc.RotateRefreshToken(ctx, refToken)
		if err != nil {
			t.Fatalf("RotateRefreshToken: %v", err)
		}

		// Now mark tenant vacated
		tenants.byID[tenantID].Status = domain.TenantStatusVacated

		// Replay old token within 15s grace window triggers grace-window branch, which must revoke family:
		_, _, _, err = svc.RotateRefreshToken(ctx, refToken)
		if !errors.Is(err, ErrTenantVacated) {
			t.Fatalf("want ErrTenantVacated in grace window, got %v", err)
		}

		// Verify family is revoked (successor token also revoked):
		tokens, _ := refreshRepo.ListActiveSessions(ctx, user.ID)
		if len(tokens) != 0 {
			t.Fatalf("expected all sessions in family to be revoked in grace window, found %d active", len(tokens))
		}

		// Re-attempting with successor token also fails:
		_, _, _, err = svc.RotateRefreshToken(ctx, nextRefToken)
		if err == nil {
			t.Fatal("expected failure rotating with successor after family revocation")
		}
	})
}

type transientRefreshRepo struct {
	*memoryRefreshTokenRepo
	getErr error
}

func (r *transientRefreshRepo) GetRefreshTokenByHash(ctx context.Context, hash string) (*domain.RefreshToken, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return r.memoryRefreshTokenRepo.GetRefreshTokenByHash(ctx, hash)
}

func TestRotateRefreshToken_PreflightNotFoundVsTransient(t *testing.T) {
	ctx := context.Background()
	jwtSecret := "test-secret-32-bytes-minimum-1234"
	userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}

	t.Run("unknown token returns ErrInvalidToken", func(t *testing.T) {
		refreshRepo := newMemoryRefreshTokenRepo()
		svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", jwtSecret)
		svc.SetRefreshTokenRepo(refreshRepo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		_, _, _, err := svc.RotateRefreshToken(ctx, "unknown-plaintext-token")
		if !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("want ErrInvalidToken for unknown token, got %v", err)
		}
	})

	t.Run("transient lookup error does not map to ErrInvalidToken", func(t *testing.T) {
		dbErr := errors.New("connection reset by peer")
		refreshRepo := &transientRefreshRepo{
			memoryRefreshTokenRepo: newMemoryRefreshTokenRepo(),
			getErr:                 dbErr,
		}
		svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", jwtSecret)
		svc.SetRefreshTokenRepo(refreshRepo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		_, _, _, err := svc.RotateRefreshToken(ctx, "some-token")
		if errors.Is(err, ErrInvalidToken) {
			t.Fatalf("transient error must not map to ErrInvalidToken, got %v", err)
		}
		if !errors.Is(err, dbErr) {
			t.Fatalf("expected wrapped dbErr, got %v", err)
		}
	})
}

func TestRevokeUserSessions_FailClosedAndFamilyInvalidation(t *testing.T) {
	ctx := context.Background()
	jwtSecret := "test-secret-32-bytes-minimum-1234"
	ResetRevokedFamilyCache()
	t.Cleanup(ResetRevokedFamilyCache)

	t.Run("nil refreshRepo fails closed", func(t *testing.T) {
		svc := NewService(nil, &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}, nil, nil, nil, "otp-secret", jwtSecret)
		if err := svc.RevokeUserSessions(ctx, uuid.New()); err == nil {
			t.Fatal("expected RevokeUserSessions to fail closed when refreshRepo is nil")
		}
	})

	t.Run("revokes tokens and invalidates active families", func(t *testing.T) {
		refreshRepo := newMemoryRefreshTokenRepo()
		userRepo := &memoryUserRepo{users: make(map[uuid.UUID]*domain.User)}
		propID := uuid.New()
		user := &domain.User{
			ID:           uuid.New(),
			Phone:        "+919876543210",
			Role:         domain.RoleManager,
			PropertyID:   &propID,
			TokenVersion: 1,
		}
		_ = userRepo.Create(ctx, user)
		svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret", jwtSecret)
		svc.SetRefreshTokenRepo(refreshRepo)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		acc1, _, err := svc.IssueSession(ctx, user)
		if err != nil {
			t.Fatalf("IssueSession 1: %v", err)
		}
		acc2, _, err := svc.IssueSession(ctx, user)
		if err != nil {
			t.Fatalf("IssueSession 2: %v", err)
		}
		c1, _ := VerifyToken(jwtSecret, acc1)
		c2, _ := VerifyToken(jwtSecret, acc2)

		if err := svc.RevokeUserSessions(ctx, user.ID); err != nil {
			t.Fatalf("RevokeUserSessions: %v", err)
		}
		if !IsFamilyRevoked(*c1.FamilyID) || !IsFamilyRevoked(*c2.FamilyID) {
			t.Fatalf("expected both session families to be invalidated in memory")
		}
		active, _ := refreshRepo.ListActiveSessions(ctx, user.ID)
		if len(active) != 0 {
			t.Fatalf("expected 0 active sessions after revocation, got %d", len(active))
		}
	})
}
