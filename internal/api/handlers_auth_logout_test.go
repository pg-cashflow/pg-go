package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

const logoutTestJWTSecret = "logout-test-secret-with-at-least-32-bytes"

type logoutContractAuthService struct {
	stubAuthService
	detailedSession *auth.RevokedSession
	detailedErr     error
	cookieRevoker   func(context.Context, string) (*auth.RevokedSession, error)
	deviceErr       error
	deviceCalls     int
	deviceUserID    uuid.UUID
	deviceFamilyID  uuid.UUID
}

func (s *logoutContractAuthService) RevokeSessionWithDetails(ctx context.Context, rawToken string) (*auth.RevokedSession, error) {
	if s.cookieRevoker != nil {
		return s.cookieRevoker(ctx, rawToken)
	}
	return s.detailedSession, s.detailedErr
}

func (s *logoutContractAuthService) RevokeDeviceSession(_ context.Context, userID, familyID uuid.UUID) error {
	s.deviceCalls++
	s.deviceUserID = userID
	s.deviceFamilyID = familyID
	return s.deviceErr
}

type logoutAuditRecorder struct {
	events []postgres.AuthAuditEvent
}

func (r *logoutAuditRecorder) Record(_ context.Context, event postgres.AuthAuditEvent) error {
	r.events = append(r.events, event)
	return nil
}

func successfulLogoutContractService() *logoutContractAuthService {
	return &logoutContractAuthService{
		detailedSession: &auth.RevokedSession{UserID: uuid.New(), FamilyID: uuid.New()},
	}
}

func issueLogoutAccessToken(t *testing.T, userID, familyID uuid.UUID) string {
	t.Helper()
	user := &domain.User{ID: userID, Role: domain.RoleTenant, TokenVersion: 1}
	token, err := auth.IssueAccessTokenWithFamily(logoutTestJWTSecret, user, &familyID)
	if err != nil {
		t.Fatalf("issue access token: %v", err)
	}
	return token
}

func issueExpiredLogoutAccessToken(t *testing.T, userID, familyID uuid.UUID) string {
	t.Helper()
	claims := auth.Claims{
		UserID:       userID,
		Role:         domain.RoleTenant,
		TokenVersion: 1,
		FamilyID:     &familyID,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID.String(),
			Issuer:    auth.JWTIssuer,
			Audience:  jwt.ClaimStrings{auth.JWTAudience},
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(logoutTestJWTSecret))
	if err != nil {
		t.Fatalf("sign expired access token: %v", err)
	}
	return signed
}

func performLogoutRequest(t *testing.T, handler *Handlers, cookie, bearer string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	router := gin.New()
	router.POST("/auth/logout", handler.AuthLogout)
	request := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	if cookie != "" {
		request.AddCookie(&http.Cookie{Name: RefreshCookieName, Value: cookie})
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode logout response: %v; body=%s", err, response.Body.String())
	}
	return response, body
}

func requireLogoutResponse(t *testing.T, body map[string]any, wantRevoked bool) {
	t.Helper()
	if body["ok"] != true {
		t.Fatalf("expected ok=true, got %#v", body)
	}
	if body["revoked"] != wantRevoked {
		t.Fatalf("expected revoked=%t, got %#v", wantRevoked, body["revoked"])
	}
}

func TestAuthLogoutCookieUnknownFamilyIsNotConfirmed(t *testing.T) {
	service := &logoutContractAuthService{}
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{Auth: service, AuthAudit: audit}}
	validBearer := issueLogoutAccessToken(t, uuid.New(), uuid.New())

	response, body := performLogoutRequest(t, handler, "unknown-refresh-token", validBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
	}
	requireLogoutResponse(t, body, false)
	if service.deviceCalls != 0 {
		t.Fatalf("bearer fallback must not run when a refresh cookie is present, got %d calls", service.deviceCalls)
	}
	if cookie := response.Header().Get("Set-Cookie"); !strings.Contains(cookie, "Max-Age=0") {
		t.Fatalf("expected unknown refresh cookie to be cleared, got %q", cookie)
	}
	if len(audit.events) != 1 {
		t.Fatalf("expected one audit event, got %d", len(audit.events))
	}
	if audit.events[0].ReasonCode != "unknown_or_already_revoked" || audit.events[0].Outcome != "not_found" {
		t.Fatalf("unexpected unknown-family audit: %+v", audit.events[0])
	}
}

func TestAuthLogoutCookieConfirmsOnlyResolvedFamily(t *testing.T) {
	userID := uuid.New()
	familyID := uuid.New()
	service := &logoutContractAuthService{
		detailedSession: &auth.RevokedSession{UserID: userID, FamilyID: familyID},
	}
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{Auth: service, AuthAudit: audit}}

	response, body := performLogoutRequest(t, handler, "known-refresh-token", "")
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
	}
	requireLogoutResponse(t, body, true)
	if len(audit.events) != 1 || audit.events[0].Outcome != "success" {
		t.Fatalf("expected a confirmed logout audit event, got %+v", audit.events)
	}
	if audit.events[0].ActorID == nil || *audit.events[0].ActorID != userID {
		t.Fatalf("expected actor %s, got %+v", userID, audit.events[0].ActorID)
	}
	if audit.events[0].SessionFamilyID == nil || *audit.events[0].SessionFamilyID != familyID {
		t.Fatalf("expected family %s, got %+v", familyID, audit.events[0].SessionFamilyID)
	}
}

func TestAuthLogoutCookieErrSessionNotFoundIsNotConfirmed(t *testing.T) {
	service := &logoutContractAuthService{detailedErr: auth.ErrSessionNotFound}
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{Auth: service, AuthAudit: audit}}

	response, body := performLogoutRequest(t, handler, "old-refresh-token", "")
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
	}
	requireLogoutResponse(t, body, false)
	if len(audit.events) != 1 || audit.events[0].ReasonCode != "unknown_or_already_revoked" {
		t.Fatalf("expected unknown_or_already_revoked audit, got %+v", audit.events)
	}
}

func TestAuthLogoutBearerFallbackRevokesVerifiedUserFamily(t *testing.T) {
	userID := uuid.New()
	familyID := uuid.New()
	service := &logoutContractAuthService{}
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{
		JWTSecret: logoutTestJWTSecret,
		Auth:      service,
		AuthAudit: audit,
	}}
	token := issueLogoutAccessToken(t, userID, familyID)

	response, body := performLogoutRequest(t, handler, "", token)
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
	}
	requireLogoutResponse(t, body, true)
	if service.deviceCalls != 1 {
		t.Fatalf("expected one device-family revocation, got %d", service.deviceCalls)
	}
	if service.deviceUserID != userID || service.deviceFamilyID != familyID {
		t.Fatalf("revocation scope mismatch: user=%s family=%s", service.deviceUserID, service.deviceFamilyID)
	}
	if len(audit.events) != 1 || audit.events[0].AuthMethod != "bearer" || audit.events[0].Outcome != "success" {
		t.Fatalf("unexpected bearer logout audit: %+v", audit.events)
	}
}

func TestAuthLogoutBearerErrSessionNotFoundIsNotConfirmed(t *testing.T) {
	userID := uuid.New()
	familyID := uuid.New()
	service := &logoutContractAuthService{deviceErr: auth.ErrSessionNotFound}
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{
		JWTSecret: logoutTestJWTSecret,
		Auth:      service,
		AuthAudit: audit,
	}}
	token := issueLogoutAccessToken(t, userID, familyID)

	response, body := performLogoutRequest(t, handler, "", token)
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
	}
	requireLogoutResponse(t, body, false)
	if len(audit.events) != 1 {
		t.Fatalf("expected one not-found audit, got %d", len(audit.events))
	}
	event := audit.events[0]
	if event.ReasonCode != "unknown_or_already_revoked" || event.Outcome != "not_found" {
		t.Fatalf("unexpected not-found audit: %+v", event)
	}
	if event.ActorID == nil || *event.ActorID != userID || event.SessionFamilyID == nil || *event.SessionFamilyID != familyID {
		t.Fatalf("expected verified user and family attribution, got %+v", event)
	}
}

func TestAuthLogoutBearerRejectsInvalidOrUnboundTokens(t *testing.T) {
	userID := uuid.New()
	service := &logoutContractAuthService{}
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{
		JWTSecret: logoutTestJWTSecret,
		Auth:      service,
		AuthAudit: audit,
	}}
	validTokenWithoutFamily, err := auth.IssueAccessToken(logoutTestJWTSecret, &domain.User{
		ID: userID, Role: domain.RoleTenant, TokenVersion: 1,
	})
	if err != nil {
		t.Fatalf("issue unbound access token: %v", err)
	}

	for _, tc := range []struct {
		name   string
		token  string
		reason string
	}{
		{name: "malformed token", token: "not-a-jwt", reason: "invalid_bearer_token"},
		{name: "missing family claim", token: validTokenWithoutFamily, reason: "missing_family_id"},
		{name: "expired token", token: issueExpiredLogoutAccessToken(t, userID, uuid.New()), reason: "invalid_bearer_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audit.events = nil
			response, body := performLogoutRequest(t, handler, "", tc.token)
			if response.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
			}
			requireLogoutResponse(t, body, false)
			if service.deviceCalls != 0 {
				t.Fatalf("invalid token must not call family revocation, calls=%d", service.deviceCalls)
			}
			if len(audit.events) != 1 || audit.events[0].ReasonCode != tc.reason {
				t.Fatalf("expected audit reason %q, got %+v", tc.reason, audit.events)
			}
		})
	}
}

func TestAuthLogoutBearerInfrastructureFailureReturns503(t *testing.T) {
	service := &logoutContractAuthService{deviceErr: errors.New("database unavailable")}
	handler := &Handlers{Deps: Deps{JWTSecret: logoutTestJWTSecret, Auth: service}}
	token := issueLogoutAccessToken(t, uuid.New(), uuid.New())

	response := httptest.NewRecorder()
	router := gin.New()
	router.POST("/auth/logout", handler.AuthLogout)
	request := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	router.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for repository failure, got %d: %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "database unavailable") {
		t.Fatalf("response must not expose repository details: %s", response.Body.String())
	}
}

func TestAuthLogoutWithoutCredentialsReturnsUnconfirmed(t *testing.T) {
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{AuthAudit: audit}}

	response, body := performLogoutRequest(t, handler, "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
	}
	requireLogoutResponse(t, body, false)
	if len(audit.events) != 1 || audit.events[0].ReasonCode != "no_session_credentials" {
		t.Fatalf("expected no_session_credentials audit, got %+v", audit.events)
	}
}

func TestAuthLogoutLegacyServiceCannotClaimConfirmedRevocation(t *testing.T) {
	service := &stubAuthService{}
	audit := &logoutAuditRecorder{}
	handler := &Handlers{Deps: Deps{Auth: service, AuthAudit: audit}}

	response, body := performLogoutRequest(t, handler, "legacy-refresh-token", "")
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body.String())
	}
	requireLogoutResponse(t, body, false)
	if len(audit.events) != 1 || audit.events[0].ReasonCode != "unknown_or_already_revoked" {
		t.Fatalf("legacy method must not claim confirmation without family details, got %+v", audit.events)
	}
}
