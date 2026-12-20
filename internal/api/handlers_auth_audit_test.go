package api_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/api"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type authAuditTestService struct {
	stubPIIAuthService
	verifyErr error
}

func (s *authAuditTestService) VerifyFirebaseAndIssueToken(_ context.Context, _, _ string) (string, *domain.User, error) {
	return "", nil, s.verifyErr
}

func captureSecurityAuditLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	previous := slog.Default()
	var output bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &output
}

func TestFirebaseAuthEmitsStructuredFailureAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := captureSecurityAuditLog(t)
	h := &api.Handlers{Deps: api.Deps{Auth: &authAuditTestService{verifyErr: auth.ErrNoAccount}}}
	r := gin.New()
	r.POST("/auth/firebase", h.FirebaseAuth)

	req := httptest.NewRequest(http.MethodPost, "/auth/firebase", strings.NewReader(`{"id_token":"test-token"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown Firebase account, got %d body=%s", w.Code, w.Body.String())
	}
	for _, want := range []string{"event=auth.login", "outcome=failure", "method=firebase", "reason=account_not_found"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("expected audit log to contain %q, got %q", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "test-token") {
		t.Fatalf("audit log must not contain the submitted Firebase token: %q", logs.String())
	}
}

func TestAuthRefreshReplayEmitsStructuredAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := captureSecurityAuditLog(t)
	h := &api.Handlers{Deps: api.Deps{Auth: &fakeAuthRefreshService{rotateErr: auth.ErrReplayDetected}}}
	r := gin.New()
	r.POST("/auth/refresh", h.AuthRefresh)

	req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
	req.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "refresh-secret"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for replayed refresh token, got %d body=%s", w.Code, w.Body.String())
	}
	for _, want := range []string{"event=auth.refresh_replay_detected", "outcome=blocked"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("expected audit log to contain %q, got %q", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "refresh-secret") {
		t.Fatalf("audit log must not contain the refresh token: %q", logs.String())
	}
}

func TestAuthRefresh_UnknownToken401ClearsCookie_Transient503PreservesCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("unknown token returns 401 and expires cookie", func(t *testing.T) {
		h := &api.Handlers{Deps: api.Deps{Auth: &fakeAuthRefreshService{rotateErr: auth.ErrInvalidToken}}}
		r := gin.New()
		r.POST("/auth/refresh", h.AuthRefresh)

		req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "unknown-token"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d body=%s", w.Code, w.Body.String())
		}
		var cleared bool
		for _, c := range w.Result().Cookies() {
			if c.Name == api.RefreshCookieName && c.MaxAge < 0 {
				cleared = true
			}
		}
		if !cleared {
			t.Fatalf("expected expired %s Set-Cookie header, got %+v", api.RefreshCookieName, w.Result().Cookies())
		}
	})

	t.Run("transient DB error returns 503 and preserves cookie", func(t *testing.T) {
		h := &api.Handlers{Deps: api.Deps{Auth: &fakeAuthRefreshService{rotateErr: errors.New("db connection timeout")}}}
		r := gin.New()
		r.POST("/auth/refresh", h.AuthRefresh)

		req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "valid-token"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d body=%s", w.Code, w.Body.String())
		}
		for _, c := range w.Result().Cookies() {
			if c.Name == api.RefreshCookieName {
				t.Fatalf("expected %s cookie to be preserved on 503, got Set-Cookie %+v", api.RefreshCookieName, c)
			}
		}
	})
}

func TestRevokeSessionsEmitsStructuredAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := captureSecurityAuditLog(t)
	secret := "test-secret-key-that-is-at-least-32-bytes-long"
	userID := uuid.New()
	user := &domain.User{ID: userID, Role: domain.RoleOwner, TokenVersion: 1}
	token, err := issueTestToken(secret, user)
	if err != nil {
		t.Fatalf("issue access token: %v", err)
	}
	h := &api.Handlers{Deps: api.Deps{Auth: &fakeAuthRefreshService{}}}
	r := gin.New()
	r.POST("/auth/revoke-sessions", auth.RequireOwnerOrManagerOrTenant(secret, nil), h.RevokeSessions)

	req := httptest.NewRequest(http.MethodPost, "/auth/revoke-sessions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for revoke-sessions, got %d body=%s", w.Code, w.Body.String())
	}
	for _, want := range []string{"event=auth.sessions.revoke_others", "outcome=success", "actor_user_id=" + userID.String()} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("expected audit log to contain %q, got %q", want, logs.String())
		}
	}
}

func TestDeleteSessionEmitsStructuredAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := captureSecurityAuditLog(t)
	secret := "test-secret-key-that-is-at-least-32-bytes-long"
	userID := uuid.New()
	sessionID := uuid.New()
	user := &domain.User{ID: userID, Role: domain.RoleOwner, TokenVersion: 1}
	token, err := issueTestToken(secret, user)
	if err != nil {
		t.Fatalf("issue access token: %v", err)
	}
	h := &api.Handlers{Deps: api.Deps{Auth: &fakeAuthRefreshService{}}}
	r := gin.New()
	r.DELETE("/auth/sessions/:id", auth.RequireOwnerOrManagerOrTenant(secret, nil), h.DeleteSession)

	req := httptest.NewRequest(http.MethodDelete, "/auth/sessions/"+sessionID.String(), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for session revocation, got %d body=%s", w.Code, w.Body.String())
	}
	for _, want := range []string{"event=auth.session.revoke", "outcome=success", "actor_user_id=" + userID.String(), "target_family_id=" + sessionID.String()} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("expected audit log to contain %q, got %q", want, logs.String())
		}
	}
}

func TestAuthUserOrIPRateLimitFallsBackWithoutPool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &api.Handlers{}
	r := gin.New()
	r.GET("/limited", h.UserOrIPRateLimit(0, 1), func(c *gin.Context) { c.Status(http.StatusOK) })

	first := httptest.NewRecorder()
	r.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/limited", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first request should pass fallback limiter, got %d", first.Code)
	}
	second := httptest.NewRecorder()
	r.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/limited", nil))
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second request should be limited, got %d", second.Code)
	}
}

func TestCookieOrIPRateLimitFallsBackWithoutPool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &api.Handlers{}
	r := gin.New()
	r.POST("/limited-cookie", h.CookieOrIPRateLimit(api.RefreshCookieName, 0, 1), func(c *gin.Context) { c.Status(http.StatusOK) })

	first := httptest.NewRecorder()
	firstReq := httptest.NewRequest(http.MethodPost, "/limited-cookie", nil)
	firstReq.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "same-refresh-cookie"})
	r.ServeHTTP(first, firstReq)
	if first.Code != http.StatusOK {
		t.Fatalf("first cookie request should pass fallback limiter, got %d", first.Code)
	}
	second := httptest.NewRecorder()
	secondReq := httptest.NewRequest(http.MethodPost, "/limited-cookie", nil)
	secondReq.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "same-refresh-cookie"})
	r.ServeHTTP(second, secondReq)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second cookie request should be limited, got %d", second.Code)
	}

	// A2-01 regression: rotating random cookies from the same IP must still hit the IP limit.
	h2 := &api.Handlers{}
	r2 := gin.New()
	r2.POST("/limited-cookie-ip", h2.CookieOrIPRateLimit(api.RefreshCookieName, 0, 2), func(c *gin.Context) { c.Status(http.StatusOK) })
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/limited-cookie-ip", nil)
		req.RemoteAddr = "198.51.100.10:12345"
		req.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "random-cookie-" + uuid.NewString()})
		r2.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d within IP burst should pass, got %d", i+1, w.Code)
		}
	}
	wBlocked := httptest.NewRecorder()
	reqBlocked := httptest.NewRequest(http.MethodPost, "/limited-cookie-ip", nil)
	reqBlocked.RemoteAddr = "198.51.100.10:12345"
	reqBlocked.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "random-cookie-" + uuid.NewString()})
	r2.ServeHTTP(wBlocked, reqBlocked)
	if wBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("rotating cookies from same IP must be rate limited (429), got %d", wBlocked.Code)
	}
}

func TestAuthAuditLogReasonDoesNotExposeErrorText(t *testing.T) {
	// The logger maps internal authentication errors to a stable reason code
	// rather than serializing error strings that could contain sensitive data.
	gin.SetMode(gin.TestMode)
	logs := captureSecurityAuditLog(t)
	h := &api.Handlers{Deps: api.Deps{Auth: &authAuditTestService{verifyErr: errors.New("sensitive provider detail")}}}
	r := gin.New()
	r.POST("/auth/firebase", h.FirebaseAuth)
	req := httptest.NewRequest(http.MethodPost, "/auth/firebase", strings.NewReader(`{"id_token":"test-token"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if strings.Contains(logs.String(), "sensitive provider detail") {
		t.Fatalf("audit log must not expose raw auth error details: %q", logs.String())
	}
}

type memoryAuthAuditStore struct {
	events []postgres.AuthAuditEvent
}

func (m *memoryAuthAuditStore) Record(_ context.Context, ev postgres.AuthAuditEvent) error {
	m.events = append(m.events, ev)
	return nil
}

type logoutDetailStub struct {
	fakeAuthRefreshService
	revoked *auth.RevokedSession
	err     error
}

func (s *logoutDetailStub) RevokeSessionWithDetails(_ context.Context, _ string) (*auth.RevokedSession, error) {
	return s.revoked, s.err
}

func TestAuthLogoutDurableAuditRecordsActorAndFamily(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := captureSecurityAuditLog(t)
	userID := uuid.New()
	familyID := uuid.New()
	store := &memoryAuthAuditStore{}
	h := &api.Handlers{Deps: api.Deps{
		Auth:          &logoutDetailStub{revoked: &auth.RevokedSession{UserID: userID, FamilyID: familyID}},
		AuthAudit:     store,
		AuthAuditHMAC: "test-audit-hmac-secret",
	}}
	r := gin.New()
	r.POST("/auth/logout", h.AuthLogout)

	req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: api.RefreshCookieName, Value: "raw-refresh-secret-value"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for logout, got %d body=%s", w.Code, w.Body.String())
	}
	if len(store.events) != 1 {
		t.Fatalf("expected 1 durable audit event, got %d", len(store.events))
	}
	ev := store.events[0]
	if ev.EventType != "auth.logout" || ev.Outcome != "success" {
		t.Fatalf("unexpected event/outcome: %+v", ev)
	}
	if ev.ActorID == nil || *ev.ActorID != userID {
		t.Fatalf("expected ActorID %s, got %v", userID, ev.ActorID)
	}
	if ev.SessionFamilyID == nil || *ev.SessionFamilyID != familyID {
		t.Fatalf("expected SessionFamilyID %s, got %v", familyID, ev.SessionFamilyID)
	}
	if !strings.Contains(logs.String(), "actor_user_id="+userID.String()) {
		t.Fatalf("expected logout slog to include actor_user_id, got %q", logs.String())
	}
	if strings.Contains(logs.String(), "raw-refresh-secret-value") || ev.ClientIPFingerprint == "192.0.2.1" {
		t.Fatalf("audit record must not leak raw cookie or raw IP")
	}
}

func TestFirebaseAuthFailureDurableAuditRecordsSafeEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &memoryAuthAuditStore{}
	h := &api.Handlers{Deps: api.Deps{
		Auth:          &authAuditTestService{verifyErr: auth.ErrNoAccount},
		AuthAudit:     store,
		AuthAuditHMAC: "test-audit-hmac-secret",
	}}
	r := gin.New()
	r.POST("/auth/firebase", h.FirebaseAuth)

	req := httptest.NewRequest(http.MethodPost, "/auth/firebase", strings.NewReader(`{"id_token":"secret-firebase-id-token"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
	if len(store.events) != 1 {
		t.Fatalf("expected 1 durable audit event, got %d", len(store.events))
	}
	ev := store.events[0]
	if ev.EventType != "auth.login" || ev.Outcome != "failure" || ev.ReasonCode != "account_not_found" {
		t.Fatalf("unexpected audit event: %+v", ev)
	}
	if ev.ActorID != nil || ev.PropertyID != nil {
		t.Fatalf("unauthenticated failure must have nil ActorID and PropertyID: %+v", ev)
	}
}
