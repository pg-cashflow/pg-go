package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type memBootstrap struct {
	userID     uuid.UUID
	role       string
	propertyID *uuid.UUID
	expiresAt  time.Time
	consumed   bool
}

type memMFARepo struct {
	mu         sync.Mutex
	totp       map[uuid.UUID]*postgres.TOTPState
	recovery   map[uuid.UUID]map[string]bool // userID -> hash -> used
	elevations map[uuid.UUID]uuid.UUID       // familyID -> userID
	bootstrap  map[string]*memBootstrap      // tokenHash -> rec
	failUpsert bool
}

func newMemMFARepo() *memMFARepo {
	return &memMFARepo{
		totp:       make(map[uuid.UUID]*postgres.TOTPState),
		recovery:   make(map[uuid.UUID]map[string]bool),
		elevations: make(map[uuid.UUID]uuid.UUID),
		bootstrap:  make(map[string]*memBootstrap),
	}
}

func (m *memMFARepo) GetTOTP(_ context.Context, userID uuid.UUID) (*postgres.TOTPState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.totp[userID]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	cp := *st
	return &cp, nil
}

func (m *memMFARepo) UpsertPendingTOTP(_ context.Context, userID uuid.UUID, secretCiphertext []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.totp[userID]; ok && st.Enabled {
		return postgres.ErrMFAAlreadyEnrolled
	}
	m.totp[userID] = &postgres.TOTPState{
		UserID:           userID,
		SecretCiphertext: append([]byte(nil), secretCiphertext...),
		Enabled:          false,
	}
	return nil
}

func (m *memMFARepo) EnableTOTPAndReplaceRecoveryCodes(_ context.Context, userID uuid.UUID, step int64, codeHashes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.totp[userID]
	if !ok {
		return pgx.ErrNoRows
	}
	now := time.Now().UTC()
	st.Enabled = true
	st.EnrolledAt = &now
	if step > st.LastUsedStep {
		st.LastUsedStep = step
	}
	st.FailedAttempts = 0
	st.LockedUntil = nil
	codes := make(map[string]bool, len(codeHashes))
	for _, h := range codeHashes {
		codes[h] = false
	}
	m.recovery[userID] = codes
	return nil
}

func (m *memMFARepo) ConsumeTOTPStep(_ context.Context, userID uuid.UUID, step int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.totp[userID]
	if !ok || !st.Enabled || st.LastUsedStep >= step {
		return false, nil
	}
	if st.LockedUntil != nil && st.LockedUntil.After(time.Now().UTC()) {
		return false, nil
	}
	st.LastUsedStep = step
	st.FailedAttempts = 0
	st.LockedUntil = nil
	return true, nil
}

func (m *memMFARepo) RecordFailedTOTPAttempt(_ context.Context, userID uuid.UUID, maxAttempts int, lockDuration time.Duration) (*time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.totp[userID]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	st.FailedAttempts++
	if st.FailedAttempts >= maxAttempts {
		until := time.Now().UTC().Add(lockDuration)
		st.LockedUntil = &until
	}
	return st.LockedUntil, nil
}

func (m *memMFARepo) ConsumeRecoveryCode(_ context.Context, userID uuid.UUID, codeHash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	codes := m.recovery[userID]
	used, ok := codes[codeHash]
	if !ok || used {
		return false, nil
	}
	codes[codeHash] = true
	return true, nil
}

func (m *memMFARepo) ElevateSessionFamily(_ context.Context, userID, familyID uuid.UUID, _ string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.elevations[familyID] = userID
	return nil
}

func (m *memMFARepo) IsFamilyMFAElevated(_ context.Context, userID, familyID uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	uid, ok := m.elevations[familyID]
	return ok && uid == userID, nil
}

func (m *memMFARepo) RevokeFamilyElevation(_ context.Context, userID, familyID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if uid, ok := m.elevations[familyID]; ok && uid == userID {
		delete(m.elevations, familyID)
	}
	return nil
}

func (m *memMFARepo) RevokeAllUserElevations(_ context.Context, userID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for fam, uid := range m.elevations {
		if uid == userID {
			delete(m.elevations, fam)
		}
	}
	return nil
}

func (m *memMFARepo) ConfirmTOTPEnrollmentAndElevate(ctx context.Context, userID, familyID uuid.UUID, step int64, codeHashes []string, method string, expiresAt time.Time, auditTxFn func(context.Context, pgx.Tx) (func(), error)) error {
	onCommit, err := auditTxFn(ctx, nil)
	if err != nil {
		return err
	}
	if err := m.EnableTOTPAndReplaceRecoveryCodes(ctx, userID, step, codeHashes); err != nil {
		return err
	}
	if err := m.ElevateSessionFamily(ctx, userID, familyID, method, expiresAt); err != nil {
		return err
	}
	if onCommit != nil {
		onCommit()
	}
	return nil
}

func (m *memMFARepo) ConsumeTOTPStepAndElevate(ctx context.Context, userID, familyID uuid.UUID, step int64, method string, expiresAt time.Time, auditTxFn func(context.Context, pgx.Tx) (func(), error)) (bool, error) {
	m.mu.Lock()
	st, ok := m.totp[userID]
	if !ok || !st.Enabled || st.LastUsedStep >= step {
		m.mu.Unlock()
		return false, nil
	}
	m.mu.Unlock()
	onCommit, err := auditTxFn(ctx, nil)
	if err != nil {
		return false, err
	}
	consumed, err := m.ConsumeTOTPStep(ctx, userID, step)
	if err != nil || !consumed {
		return consumed, err
	}
	if err := m.ElevateSessionFamily(ctx, userID, familyID, method, expiresAt); err != nil {
		return false, err
	}
	if onCommit != nil {
		onCommit()
	}
	return true, nil
}

func (m *memMFARepo) ConsumeRecoveryCodeAndElevate(ctx context.Context, userID, familyID uuid.UUID, codeHash, method string, expiresAt time.Time, auditTxFn func(context.Context, pgx.Tx) (func(), error)) (bool, error) {
	m.mu.Lock()
	codes := m.recovery[userID]
	used, ok := codes[codeHash]
	if !ok || used {
		m.mu.Unlock()
		return false, nil
	}
	m.mu.Unlock()
	onCommit, err := auditTxFn(ctx, nil)
	if err != nil {
		return false, err
	}
	consumed, err := m.ConsumeRecoveryCode(ctx, userID, codeHash)
	if err != nil || !consumed {
		return consumed, err
	}
	if err := m.ElevateSessionFamily(ctx, userID, familyID, method, expiresAt); err != nil {
		return false, err
	}
	if onCommit != nil {
		onCommit()
	}
	return true, nil
}

func (m *memMFARepo) ConsumeRecoveryCodeAndElevateOrRecordFailure(
	ctx context.Context,
	userID, familyID uuid.UUID,
	codeHash, method string,
	expiresAt time.Time,
	maxAttempts int,
	lockDuration time.Duration,
	auditTxFn func(context.Context, pgx.Tx) (func(), error),
) (bool, *time.Time, error) {
	m.mu.Lock()
	st := m.totp[userID]
	if st == nil || !st.Enabled {
		m.mu.Unlock()
		return false, nil, nil
	}
	if st.LockedUntil != nil && st.LockedUntil.After(time.Now().UTC()) {
		lu := *st.LockedUntil
		m.mu.Unlock()
		return false, &lu, nil
	}
	codes := m.recovery[userID]
	used, ok := codes[codeHash]
	if !ok || used {
		m.mu.Unlock()
		lu, err := m.RecordFailedTOTPAttempt(ctx, userID, maxAttempts, lockDuration)
		return false, lu, err
	}
	m.mu.Unlock()

	onCommit, err := auditTxFn(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	m.mu.Lock()
	codes[codeHash] = true
	st.FailedAttempts = 0
	st.LockedUntil = nil
	m.mu.Unlock()
	if err := m.ElevateSessionFamily(ctx, userID, familyID, method, expiresAt); err != nil {
		return false, nil, err
	}
	if onCommit != nil {
		onCommit()
	}
	return true, nil, nil
}

type noopAtomicAudit struct{}

func (noopAtomicAudit) RecordInTx(context.Context, pgx.Tx, postgres.AuthAuditEvent) (func(), error) {
	return func() {}, nil
}

func (m *memMFARepo) CreateManagerBootstrapToken(_ context.Context, _, ownerPropID, managerID uuid.UUID, tokenHash, _ string, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bootstrap[tokenHash] = &memBootstrap{
		userID:     managerID,
		role:       "manager",
		propertyID: &ownerPropID,
		expiresAt:  expiresAt,
	}
	return nil
}

func (m *memMFARepo) ConsumeBootstrapAndUpsertPendingTOTP(_ context.Context, userID uuid.UUID, targetRole string, propertyID *uuid.UUID, tokenHash string, secretCiphertext []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.totp[userID]; ok && st.Enabled {
		return false, postgres.ErrMFAAlreadyEnrolled
	}
	b, ok := m.bootstrap[tokenHash]
	if !ok || b.consumed || !b.expiresAt.After(time.Now().UTC()) {
		return false, nil
	}
	if b.userID != userID || b.role != targetRole {
		return false, nil
	}
	if targetRole == "manager" && (propertyID == nil || b.propertyID == nil || *b.propertyID != *propertyID) {
		return false, nil
	}
	// Simulate atomic transaction rollback if secret persistence fails (C2-AUTH-01-F).
	if m.failUpsert {
		return false, context.DeadlineExceeded
	}
	b.consumed = true
	m.totp[userID] = &postgres.TOTPState{
		UserID:           userID,
		SecretCiphertext: append([]byte(nil), secretCiphertext...),
		Enabled:          false,
	}
	return true, nil
}

type mfaUserLookup struct {
	users map[uuid.UUID]*domain.User
	mfa   *memMFARepo
}

func (l *mfaUserLookup) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	u, ok := l.users[id]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	return u, nil
}

func (l *mfaUserLookup) GetByPhone(_ context.Context, _ string) (*domain.User, error) {
	return nil, pgx.ErrNoRows
}

func (l *mfaUserLookup) GetByEmail(_ context.Context, _ string) (*domain.User, error) {
	return nil, pgx.ErrNoRows
}

func (l *mfaUserLookup) GetByFirebaseUID(_ context.Context, _ string) (*domain.User, error) {
	return nil, pgx.ErrNoRows
}

func (l *mfaUserLookup) Create(_ context.Context, _ *domain.User) error  { return nil }
func (l *mfaUserLookup) TouchLogin(_ context.Context, _ uuid.UUID) error { return nil }
func (l *mfaUserLookup) IncrementTokenVersion(_ context.Context, _ uuid.UUID) error {
	return nil
}
func (l *mfaUserLookup) LinkFirebaseUID(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}
func (l *mfaUserLookup) SetPropertyID(_ context.Context, _, _ uuid.UUID) error {
	return nil
}
func (l *mfaUserLookup) IsFamilyActive(_ context.Context, _ uuid.UUID) (bool, error) {
	return true, nil
}
func (l *mfaUserLookup) IsFamilyMFAElevated(ctx context.Context, userID, familyID uuid.UUID) (bool, error) {
	return l.mfa.IsFamilyMFAElevated(ctx, userID, familyID)
}

func TestPrivilegedTOTP_Enforcement_ReplayProtection_Recovery_And_Lockout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-jwt-secret-32-chars-minimum-len"
	propID := uuid.New()
	ownerID := uuid.New()
	mgrID := uuid.New()
	opsID := uuid.New()
	tenantID := uuid.New()
	famOwner := uuid.New()
	famMgr := uuid.New()
	famOps := uuid.New()

	mfaRepo := newMemMFARepo()
	users := &mfaUserLookup{
		mfa: mfaRepo,
		users: map[uuid.UUID]*domain.User{
			ownerID:  {ID: ownerID, Role: domain.RoleOwner, PropertyID: &propID, Email: "owner@example.com", TokenVersion: 1},
			mgrID:    {ID: mgrID, Role: domain.RoleManager, PropertyID: &propID, Email: "mgr@example.com", TokenVersion: 1},
			opsID:    {ID: opsID, Role: domain.RolePlatformOps, Email: "ops@example.com", TokenVersion: 1},
			tenantID: {ID: tenantID, Role: domain.RoleTenant, PropertyID: &propID, TenantID: &tenantID, TokenVersion: 1},
		},
	}

	authSvc := auth.NewService(nil, users, nil, nil, nil, "otp-secret-32-chars-minimum-len!!", secret)
	authSvc.SetMFARepo(mfaRepo, "totp-encryption-key-32-chars-min!")
	authSvc.SetAtomicAudit(noopAtomicAudit{})

	h := &Handlers{
		Deps: Deps{
			Auth:         authSvc,
			AuthUserRepo: users,
			JWTSecret:    secret,
		},
	}

	r := gin.New()
	preMFA := r.Group("/api/auth/mfa", auth.RequireAuthoritativeAuth(), auth.RequirePreMFAAuthenticated(secret, users))
	preMFA.GET("/status", h.MFAStatus)
	preMFA.POST("/enroll", h.MFAEnrollBegin)
	preMFA.POST("/enroll/confirm", h.MFAEnrollConfirm)
	preMFA.POST("/verify", h.MFAVerify)
	preMFA.POST("/recovery", h.MFARecovery)

	r.GET("/api/owner/ping", auth.RequireAuthoritativeAuth(), auth.RequireOwner(secret, users), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET("/api/manager/ping", auth.RequireAuthoritativeAuth(), auth.RequireManagerOrOwner(secret, users), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET("/api/platform/ping", auth.RequireAuthoritativeAuth(), auth.RequirePlatformOps(secret, users), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET("/api/search", auth.RequireAuthenticatedRole(secret, users), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// 1. Pre-MFA tokens for globally privileged roles (owner, platform_ops) are blocked.
	// Per A2-04 (internal/auth/jwt.go:50-55), managers are excluded from global MFA and
	// instead require route-level step-up elevation on sensitive capabilities.
	preOwnerTok, err := auth.IssueRestrictedPreMFAAccessToken(secret, users.users[ownerID], &famOwner)
	if err != nil {
		t.Fatalf("issue pre-MFA owner token: %v", err)
	}
	preMgrTok, _ := auth.IssueRestrictedPreMFAAccessToken(secret, users.users[mgrID], &famMgr)
	preOpsTok, _ := auth.IssueRestrictedPreMFAAccessToken(secret, users.users[opsID], &famOps)

	for _, tc := range []struct {
		path     string
		tok      string
		wantCode int
	}{
		{"/api/owner/ping", preOwnerTok, http.StatusForbidden},
		{"/api/manager/ping", preMgrTok, http.StatusOK},
		{"/api/platform/ping", preOpsTok, http.StatusForbidden},
		{"/api/search", preOwnerTok, http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != tc.wantCode {
			t.Fatalf("expected %d for pre-MFA token on %s, got %d (%s)", tc.wantCode, tc.path, w.Code, w.Body.String())
		}
	}

	// 2. Tenant cannot enroll in privileged TOTP.
	tenantTok, _ := auth.IssueAccessToken(secret, users.users[tenantID])
	reqTenEnroll := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll", nil)
	reqTenEnroll.Header.Set("Authorization", "Bearer "+tenantTok)
	wTenEnroll := httptest.NewRecorder()
	r.ServeHTTP(wTenEnroll, reqTenEnroll)
	if wTenEnroll.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for tenant MFA enroll, got %d", wTenEnroll.Code)
	}

	// 3. First-factor-only enrollment WITHOUT a valid bootstrap token is rejected (400 missing / 403 invalid).
	reqNoBoot := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll", bytes.NewReader([]byte(`{}`)))
	reqNoBoot.Header.Set("Authorization", "Bearer "+preOwnerTok)
	reqNoBoot.Header.Set("Content-Type", "application/json")
	wNoBoot := httptest.NewRecorder()
	r.ServeHTTP(wNoBoot, reqNoBoot)
	if wNoBoot.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for enrollment without bootstrap_token, got %d (%s)", wNoBoot.Code, wNoBoot.Body.String())
	}

	// Issue a valid single-use bootstrap token for ownerID; verify another user cannot consume it.
	bootPlain, bootHash, err := auth.GenerateBootstrapToken()
	if err != nil {
		t.Fatalf("generate bootstrap token: %v", err)
	}
	mfaRepo.mu.Lock()
	mfaRepo.bootstrap[bootHash] = &memBootstrap{
		userID:     ownerID,
		role:       string(domain.RoleOwner),
		propertyID: &propID,
		expiresAt:  time.Now().UTC().Add(15 * time.Minute),
	}
	mfaRepo.mu.Unlock()

	bootBody, _ := json.Marshal(map[string]string{"bootstrap_token": bootPlain})
	reqWrongUser := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll", bytes.NewReader(bootBody))
	reqWrongUser.Header.Set("Authorization", "Bearer "+preMgrTok)
	reqWrongUser.Header.Set("Content-Type", "application/json")
	wWrongUser := httptest.NewRecorder()
	r.ServeHTTP(wWrongUser, reqWrongUser)
	if wWrongUser.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when wrong user attempts to consume owner bootstrap token, got %d", wWrongUser.Code)
	}

	// C2-AUTH-01-F: If secret persistence fails, bootstrap token remains unconsumed and reusable.
	mfaRepo.mu.Lock()
	mfaRepo.failUpsert = true
	mfaRepo.mu.Unlock()
	reqFailPersist := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll", bytes.NewReader(bootBody))
	reqFailPersist.Header.Set("Authorization", "Bearer "+preOwnerTok)
	reqFailPersist.Header.Set("Content-Type", "application/json")
	wFailPersist := httptest.NewRecorder()
	r.ServeHTTP(wFailPersist, reqFailPersist)
	if wFailPersist.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on persistence failure, got %d", wFailPersist.Code)
	}
	mfaRepo.mu.Lock()
	mfaRepo.failUpsert = false
	mfaRepo.mu.Unlock()

	// Owner enrolls with valid bootstrap token and confirms TOTP -> receives recovery codes + elevated privileged token.
	reqEnroll := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll", bytes.NewReader(bootBody))
	reqEnroll.Header.Set("Authorization", "Bearer "+preOwnerTok)
	reqEnroll.Header.Set("Content-Type", "application/json")
	wEnroll := httptest.NewRecorder()
	r.ServeHTTP(wEnroll, reqEnroll)
	if wEnroll.Code != http.StatusOK {
		t.Fatalf("enroll failed: %d %s", wEnroll.Code, wEnroll.Body.String())
	}

	// Reusing the same bootstrap token fails (403).
	reqReuseBoot := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll", bytes.NewReader(bootBody))
	reqReuseBoot.Header.Set("Authorization", "Bearer "+preOwnerTok)
	reqReuseBoot.Header.Set("Content-Type", "application/json")
	wReuseBoot := httptest.NewRecorder()
	r.ServeHTTP(wReuseBoot, reqReuseBoot)
	if wReuseBoot.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on reused bootstrap token, got %d", wReuseBoot.Code)
	}
	var enrollResp struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(wEnroll.Body.Bytes(), &enrollResp)
	if enrollResp.Secret == "" {
		t.Fatalf("expected non-empty TOTP secret")
	}

	step0 := time.Now().UTC().Unix() / 30
	code0, err := auth.ComputeTOTPCode(enrollResp.Secret, step0)
	if err != nil {
		t.Fatalf("compute totp: %v", err)
	}
	confirmBody, _ := json.Marshal(map[string]string{"code": code0})
	reqConfirm := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll/confirm", bytes.NewReader(confirmBody))
	reqConfirm.Header.Set("Authorization", "Bearer "+preOwnerTok)
	reqConfirm.Header.Set("Content-Type", "application/json")
	wConfirm := httptest.NewRecorder()
	r.ServeHTTP(wConfirm, reqConfirm)
	if wConfirm.Code != http.StatusOK {
		t.Fatalf("enroll confirm failed: %d %s", wConfirm.Code, wConfirm.Body.String())
	}
	var confirmResp struct {
		Token         string   `json:"token"`
		RecoveryCodes []string `json:"recovery_codes"`
	}
	_ = json.Unmarshal(wConfirm.Body.Bytes(), &confirmResp)
	if confirmResp.Token == "" || len(confirmResp.RecoveryCodes) != 8 {
		t.Fatalf("expected elevated token and 8 recovery codes, got len=%d", len(confirmResp.RecoveryCodes))
	}

	// Elevated owner token now passes /api/owner/ping.
	reqPing := httptest.NewRequest(http.MethodGet, "/api/owner/ping", nil)
	reqPing.Header.Set("Authorization", "Bearer "+confirmResp.Token)
	wPing := httptest.NewRecorder()
	r.ServeHTTP(wPing, reqPing)
	if wPing.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/owner/ping after TOTP, got %d (%s)", wPing.Code, wPing.Body.String())
	}

	// 4. Cross-replica TOTP replay protection: reusing code0 on a second session fails with 401.
	famOwner2 := uuid.New()
	preOwnerTok2, _ := auth.IssueRestrictedPreMFAAccessToken(secret, users.users[ownerID], &famOwner2)
	verifyBody, _ := json.Marshal(map[string]string{"code": code0})
	reqReplay := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewReader(verifyBody))
	reqReplay.Header.Set("Authorization", "Bearer "+preOwnerTok2)
	reqReplay.Header.Set("Content-Type", "application/json")
	wReplay := httptest.NewRecorder()
	r.ServeHTTP(wReplay, reqReplay)
	if wReplay.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed TOTP code, got %d (%s)", wReplay.Code, wReplay.Body.String())
	}

	// 5. Single-use recovery code: first use succeeds, second use fails.
	recBody, _ := json.Marshal(map[string]string{"recovery_code": confirmResp.RecoveryCodes[0]})
	reqRec1 := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/recovery", bytes.NewReader(recBody))
	reqRec1.Header.Set("Authorization", "Bearer "+preOwnerTok2)
	reqRec1.Header.Set("Content-Type", "application/json")
	wRec1 := httptest.NewRecorder()
	r.ServeHTTP(wRec1, reqRec1)
	if wRec1.Code != http.StatusOK {
		t.Fatalf("expected 200 on first recovery code use, got %d (%s)", wRec1.Code, wRec1.Body.String())
	}

	reqRec2 := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/recovery", bytes.NewReader(recBody))
	reqRec2.Header.Set("Authorization", "Bearer "+preOwnerTok2)
	reqRec2.Header.Set("Content-Type", "application/json")
	wRec2 := httptest.NewRecorder()
	r.ServeHTTP(wRec2, reqRec2)
	if wRec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on reused recovery code, got %d (%s)", wRec2.Code, wRec2.Body.String())
	}

	// 6. Failed verification lockout after 5 wrong attempts (reqRec2 above was attempt 1).
	badBody, _ := json.Marshal(map[string]string{"code": "000000"})
	for i := 0; i < 3; i++ {
		reqBad := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewReader(badBody))
		reqBad.Header.Set("Authorization", "Bearer "+preOwnerTok2)
		reqBad.Header.Set("Content-Type", "application/json")
		wBad := httptest.NewRecorder()
		r.ServeHTTP(wBad, reqBad)
		if wBad.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, wBad.Code)
		}
	}
	reqLock := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewReader(badBody))
	reqLock.Header.Set("Authorization", "Bearer "+preOwnerTok2)
	reqLock.Header.Set("Content-Type", "application/json")
	wLock := httptest.NewRecorder()
	r.ServeHTTP(wLock, reqLock)
	if wLock.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 lockout on 5th failure, got %d (%s)", wLock.Code, wLock.Body.String())
	}

	// 7. Revoking family elevation immediately causes authoritative middleware to reject confirmResp.Token.
	_ = mfaRepo.RevokeFamilyElevation(context.Background(), ownerID, famOwner)
	reqAfterRevoke := httptest.NewRequest(http.MethodGet, "/api/owner/ping", nil)
	reqAfterRevoke.Header.Set("Authorization", "Bearer "+confirmResp.Token)
	wAfterRevoke := httptest.NewRecorder()
	r.ServeHTTP(wAfterRevoke, reqAfterRevoke)
	if wAfterRevoke.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after family MFA elevation revoked, got %d", wAfterRevoke.Code)
	}
}
