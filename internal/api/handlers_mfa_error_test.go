package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

func (e *errCounterMFARepo) ConsumeRecoveryCodeAndElevateOrRecordFailure(
	ctx context.Context,
	userID, familyID uuid.UUID,
	codeHash, method string,
	expiresAt time.Time,
	maxAttempts int,
	lockDuration time.Duration,
	auditTxFn func(context.Context, pgx.Tx) (func(), error),
) (bool, *time.Time, error) {
	e.mu.Lock()
	st := e.totp[userID]
	if st == nil || !st.Enabled {
		e.mu.Unlock()
		return false, nil, nil
	}
	if st.LockedUntil != nil && st.LockedUntil.After(time.Now().UTC()) {
		lu := *st.LockedUntil
		e.mu.Unlock()
		return false, &lu, nil
	}
	codes := e.recovery[userID]
	used, ok := codes[codeHash]
	e.mu.Unlock()
	if !ok || used {
		lu, err := e.RecordFailedTOTPAttempt(ctx, userID, maxAttempts, lockDuration)
		return false, lu, err
	}
	return e.memMFARepo.ConsumeRecoveryCodeAndElevateOrRecordFailure(ctx, userID, familyID, codeHash, method, expiresAt, maxAttempts, lockDuration, auditTxFn)
}

type failingAtomicAudit struct {
	err error
}

func (f *failingAtomicAudit) RecordInTx(_ context.Context, _ pgx.Tx, _ postgres.AuthAuditEvent) (func(), error) {
	return nil, f.err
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

	build := func(repo auth.MFARepository, atomicAudit auth.AtomicAuthAudit, audit AuthAuditStore, outbox *AuthAuditDurableOutbox) *gin.Engine {
		userLookup := &mfaUserLookup{
			users: map[uuid.UUID]*domain.User{userID: owner},
			mfa:   newMemMFARepo(),
		}
		svc := auth.NewService(nil, userLookup, nil, nil, nil, "otp-secret-32-chars-minimum-len!!", jwtSecret)
		svc.SetMFARepo(repo, mfaKeyStr)
		if atomicAudit != nil {
			svc.SetAtomicAudit(atomicAudit)
		}
		h := &Handlers{Deps: Deps{
			JWTSecret:       jwtSecret,
			Auth:            svc,
			AuthUserRepo:    userLookup,
			AuthAudit:       audit,
			AuthAuditOutbox: outbox,
		}}
		r := gin.New()
		rPre := r.Group("/api/auth/mfa", auth.RequirePreMFAAuthenticated(jwtSecret, userLookup))
		rPre.POST("/enroll/confirm", h.MFAEnrollConfirm)
		rPre.POST("/verify", h.MFAVerify)
		rPre.POST("/recovery", h.MFARecovery)
		return r
	}

	t.Run("verify returns 500 when failed-attempt counter persistence fails", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		repo := &errCounterMFARepo{memMFARepo: base, recordAttemptErr: errors.New("db write error")}
		r := build(repo, noopAtomicAudit{}, &failingAuthAuditStore{}, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewBufferString(`{"code":"000000"}`))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("verify, enroll confirm, and recovery return 429 when lockout threshold is reached", func(t *testing.T) {
		lock := time.Now().UTC().Add(15 * time.Minute)
		cases := []struct {
			name    string
			path    string
			enabled bool
			body    string
		}{
			{"verify", "/api/auth/mfa/verify", true, `{"code":"000000"}`},
			{"enroll_confirm", "/api/auth/mfa/enroll/confirm", false, `{"code":"000000"}`},
			{"recovery", "/api/auth/mfa/recovery", true, `{"recovery_code":"BAD-CODE"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				base := newMemMFARepo()
				base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: tc.enabled, SecretCiphertext: ct}
				repo := &errCounterMFARepo{memMFARepo: base, lockUntil: &lock}
				r := build(repo, noopAtomicAudit{}, &failingAuthAuditStore{}, nil)

				req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(tc.body))
				req.Header.Set("Authorization", "Bearer "+preMFATok)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != http.StatusTooManyRequests {
					t.Fatalf("%s: want 429, got %d body=%s", tc.name, w.Code, w.Body.String())
				}
			})
		}
	})

	t.Run("recovery returns 500 when failed-attempt counter persistence fails", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		repo := &errCounterMFARepo{memMFARepo: base, recordAttemptErr: errors.New("db write error")}
		r := build(repo, noopAtomicAudit{}, &failingAuthAuditStore{}, nil)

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
		r := build(repo, noopAtomicAudit{}, &failingAuthAuditStore{}, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll/confirm", bytes.NewBufferString(`{"code":"000000"}`))
		req.Header.Set("Authorization", "Bearer "+preMFATok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("F-07A: verify, recovery, and enroll confirm roll back state and return 503 when atomic audit fails", func(t *testing.T) {
		validCode, err := auth.ComputeTOTPCode(plainSecret, time.Now().UTC().Unix()/30)
		if err != nil {
			t.Fatalf("compute totp: %v", err)
		}

		// 1. Verify: no elevation persisted
		base1 := newMemMFARepo()
		base1.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		r1 := build(base1, &failingAtomicAudit{err: auth.ErrAtomicAuditUnavailable}, &failingAuthAuditStore{}, nil)
		body1, _ := json.Marshal(map[string]string{"code": validCode})
		req1 := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", bytes.NewReader(body1))
		req1.Header.Set("Authorization", "Bearer "+preMFATok)
		req1.Header.Set("Content-Type", "application/json")
		w1 := httptest.NewRecorder()
		r1.ServeHTTP(w1, req1)
		if w1.Code != http.StatusServiceUnavailable || !strings.Contains(w1.Body.String(), string(CodeAuthAuditUnavailable)) {
			t.Fatalf("verify: want 503 %s, got %d body=%s", CodeAuthAuditUnavailable, w1.Code, w1.Body.String())
		}
		if _, elevated := base1.elevations[familyID]; elevated {
			t.Fatal("F-07A violation: session family was elevated despite atomic audit failure")
		}

		// 2. Recovery: recovery code remains unused and no elevation persisted
		base2 := newMemMFARepo()
		base2.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		rawRec := "ABCD-EFGH"
		recHash := auth.HashRecoveryCode(rawRec)
		base2.recovery[userID] = map[string]bool{recHash: false}
		r2 := build(base2, &failingAtomicAudit{err: auth.ErrAtomicAuditUnavailable}, &failingAuthAuditStore{}, nil)
		body2, _ := json.Marshal(map[string]string{"recovery_code": rawRec})
		req2 := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/recovery", bytes.NewReader(body2))
		req2.Header.Set("Authorization", "Bearer "+preMFATok)
		req2.Header.Set("Content-Type", "application/json")
		w2 := httptest.NewRecorder()
		r2.ServeHTTP(w2, req2)
		if w2.Code != http.StatusServiceUnavailable {
			t.Fatalf("recovery: want 503, got %d body=%s", w2.Code, w2.Body.String())
		}
		if base2.recovery[userID][recHash] {
			t.Fatal("F-07A violation: recovery code was consumed despite atomic audit failure")
		}
		if _, elevated := base2.elevations[familyID]; elevated {
			t.Fatal("F-07A violation: session family was elevated on recovery despite atomic audit failure")
		}

		// 3. Enroll confirm: TOTP remains disabled and no elevation persisted
		base3 := newMemMFARepo()
		base3.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: false, SecretCiphertext: ct}
		r3 := build(base3, &failingAtomicAudit{err: auth.ErrAtomicAuditUnavailable}, &failingAuthAuditStore{}, nil)
		req3 := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/enroll/confirm", bytes.NewReader(body1))
		req3.Header.Set("Authorization", "Bearer "+preMFATok)
		req3.Header.Set("Content-Type", "application/json")
		w3 := httptest.NewRecorder()
		r3.ServeHTTP(w3, req3)
		if w3.Code != http.StatusServiceUnavailable {
			t.Fatalf("enroll confirm: want 503, got %d body=%s", w3.Code, w3.Body.String())
		}
		if base3.totp[userID].Enabled {
			t.Fatal("F-07A violation: TOTP was enabled despite atomic audit failure")
		}
		if _, elevated := base3.elevations[familyID]; elevated {
			t.Fatal("F-07A violation: session family was elevated on enroll confirm despite atomic audit failure")
		}
	})

	t.Run("F-07: invalid MFA attempt preserves normal 401 even when both audit stores fail", func(t *testing.T) {
		base := newMemMFARepo()
		base.totp[userID] = &postgres.TOTPState{UserID: userID, Enabled: true, SecretCiphertext: ct}
		r := build(base, noopAtomicAudit{}, &failingAuthAuditStore{failErr: errors.New("audit db down")}, nil)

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
