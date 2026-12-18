package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type errCounterMFARepo struct {
	*memMFARepo
	recordAttemptErr error
	lockUntil        *time.Time
}

func (e *errCounterMFARepo) RecordFailedTOTPAttempt(_ context.Context, _ uuid.UUID, _ int, _ time.Duration) (*time.Time, error) {
	if e.recordAttemptErr != nil {
		return nil, e.recordAttemptErr
	}
	if e.lockUntil != nil {
		return e.lockUntil, nil
	}
	return nil, nil
}

func TestMFAHandlers_ErrorMappingAndAuditFailurePolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwtSecret := "mfa-handler-error-test-secret-32-chars"
	mfaKeyStr := "totp-encryption-key-32-chars-min"
	sum := sha256.Sum256([]byte("pg-cashflow-totp-key:" + mfaKeyStr))
	mfaKey := sum[:]

	userID := uuid.New()
	familyID := uuid.New()
	owner := &domain.User{
		ID:           userID,
		Role:         domain.RoleOwner,
		Phone:        "+919900112233",
		TokenVersion: 1,
	}

	plainSecret := "JBSWY3DPEHPK3PXP"
	ct, err := crypto.Encrypt(mfaKey, []byte(plainSecret))
	if err != nil {
		t.Fatalf("encrypt secret: %v", err)
	}

	preMFATok, err := auth.IssueAccessTokenWithFamily(jwtSecret, owner, &familyID)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	setupRouter := func(repo auth.MFARepository, audit AuthAuditStore, outbox *AuthAuditDurableOutbox) *gin.Engine {
		userLookup := &mfaUserLookup{
			users: map[uuid.UUID]*domain.User{userID: owner},
			mfa:   newMemMFARepo(),
		}
		svc := auth.NewService(nil, userLookup, nil, nil, nil, "otp-secret-32-chars-minimum-len!!", jwtSecret)
		svc.SetMFARepo(repo, mfaKeyStr)
		h := &Handlers{Deps: Deps{
			JWTSecret:       jwtSecret,
			Auth:            svc,
			AuthUserRepo:    userLookup,
			AuthAudit:       audit,
			AuthAuditOutbox: outbox,
		}}
		r := gin.New()
		pre := r.Group("/api/auth/mfa", auth.RequirePreMFAAuthenticated(jwtSecret, userLookup))
		pre.POST("/enroll/confirm", h.MFAEnrollConfirm)
		pre.POST("/verify", h.MFAVerify)
		pre.POST("/recovery", h.MFARecovery)
		return r
	}

	t.Run("verify returns 500 when failed-attempt counter persistence fails", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		repo := &errCounterMFARepo{memMFARepo: base, recordAttemptErr: errors.New("db write error")}
		r := setupRouter(repo, &failingAuthAuditStore{}, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewBufferString(`{"code":"000000"}`))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("verify returns 429 when lockout threshold is reached", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		lock := time.Now().UTC().Add(15 * time.Minute)
		repo := &errCounterMFARepo{memMFARepo: base, lockUntil: &lock}
		r := setupRouter(repo, &failingAuthAuditStore{}, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewBufferString(`{"code":"000000"}`))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("want 429, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("recovery returns 500 when failed-attempt counter persistence fails", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		repo := &errCounterMFARepo{memMFARepo: base, recordAttemptErr: errors.New("db write error")}
		r := setupRouter(repo, &failingAuthAuditStore{}, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/recovery", bytes.NewBufferString(`{"recovery_code":"BAD-CODE"}`))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("enroll confirm returns 500 when failed-attempt counter persistence fails", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: false, SecretCiphertext: ct}
		repo := &errCounterMFARepo{memMFARepo: base, recordAttemptErr: errors.New("db write error")}
		r := setupRouter(repo, &failingAuthAuditStore{}, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll/confirm", bytes.NewBufferString(`{"code":"000000"}`))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("F-07: MFA verify fails closed with 503 auth.audit_unavailable when both audit DB and spool fail", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}

		spoolPath := filepath.Join(t.TempDir(), "audit.jsonl")
		outbox, err := NewAuthAuditDurableOutbox(spoolPath)
		if err != nil {
			t.Fatalf("NewAuthAuditDurableOutbox: %v", err)
		}
		// Break the spool path on disk so Enqueue fails.
		_ = os.Remove(spoolPath)
		if err := os.Mkdir(spoolPath, 0o700); err != nil {
			t.Fatalf("mkdir blocker: %v", err)
		}

		r := setupRouter(base, &failingAuthAuditStore{failErr: errors.New("audit db down")}, outbox)
		validCode, err := auth.ComputeTOTPCode(plainSecret, time.Now().UTC().Unix()/30)
		if err != nil {
			t.Fatalf("generate totp: %v", err)
		}
		body, _ := json.Marshal(map[string]string{"code": validCode})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("want 503, got %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), string(CodeAuthAuditUnavailable)) {
			t.Fatalf("expected %s, got body=%s", CodeAuthAuditUnavailable, w.Body.String())
		}
	})

	t.Run("F-07: invalid MFA attempt preserves normal 401 even when both audit stores fail", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		r := setupRouter(base, &failingAuthAuditStore{failErr: errors.New("audit db down")}, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewBufferString(`{"code":"000000"}`))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("want 401, got %d body=%s", w.Code, w.Body.String())
		}
	})
}
