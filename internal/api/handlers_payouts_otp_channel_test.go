package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type stubPayoutBatchRepo struct {
	batch *domain.PayoutBatch
}

func (s *stubPayoutBatchRepo) GetBatchByID(_ context.Context, id uuid.UUID) (*domain.PayoutBatch, error) {
	if s.batch != nil && s.batch.ID == id {
		return s.batch, nil
	}
	return nil, domain.ErrNotFound
}

type stubPayoutAuthService struct {
	channel     string
	destination string
	err         error
	calledPhone string
}

func (s *stubPayoutAuthService) RequestOTP(context.Context, string) error { return nil }
func (s *stubPayoutAuthService) RequestOTPWithPurpose(context.Context, string, string) error {
	return nil
}
func (s *stubPayoutAuthService) RequestStepUpOTP(context.Context, string, string, *uuid.UUID) error {
	return nil
}
func (s *stubPayoutAuthService) RequestStepUpOTPWithChannel(_ context.Context, phone, _ string, _ *uuid.UUID) (string, string, error) {
	s.calledPhone = phone
	return s.channel, s.destination, s.err
}
func (s *stubPayoutAuthService) VerifyStepUpOTP(context.Context, string, string) error { return nil }
func (s *stubPayoutAuthService) VerifyStepUpOTPSpecific(context.Context, string, string, string, *uuid.UUID) error {
	return nil
}
func (s *stubPayoutAuthService) VerifyFirebaseAndIssueToken(context.Context, string, string) (string, *domain.User, error) {
	return "", nil, nil
}
func (s *stubPayoutAuthService) VerifyFirebaseStepUp(context.Context, string, time.Duration) (auth.FirebaseIdentity, error) {
	return auth.FirebaseIdentity{}, nil
}
func (s *stubPayoutAuthService) IssueSession(context.Context, *domain.User) (string, string, error) {
	return "", "", nil
}
func (s *stubPayoutAuthService) RotateRefreshToken(context.Context, string) (string, string, *domain.User, error) {
	return "", "", nil, nil
}
func (s *stubPayoutAuthService) RevokeSession(context.Context, string) error         { return nil }
func (s *stubPayoutAuthService) RevokeUserSessions(context.Context, uuid.UUID) error { return nil }
func (s *stubPayoutAuthService) IssueSessionWithClient(context.Context, *domain.User, string, string) (string, string, error) {
	return "", "", nil
}
func (s *stubPayoutAuthService) RotateRefreshTokenWithClient(context.Context, string, string, string) (string, string, *domain.User, error) {
	return "", "", nil, nil
}
func (s *stubPayoutAuthService) ListSessions(context.Context, uuid.UUID, *uuid.UUID, string) ([]domain.ActiveSession, error) {
	return nil, nil
}
func (s *stubPayoutAuthService) RevokeDeviceSession(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}
func (s *stubPayoutAuthService) RevokeOtherSessions(context.Context, uuid.UUID, *uuid.UUID, string) error {
	return nil
}

type stubPayoutUserStore struct {
	user *domain.User
}

func (s *stubPayoutUserStore) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if s.user != nil && s.user.ID == id {
		return s.user, nil
	}
	return nil, domain.ErrNotFound
}
func (s *stubPayoutUserStore) GetByPhone(context.Context, string) (*domain.User, error) {
	return nil, nil
}
func (s *stubPayoutUserStore) GetByPropertyAndRole(context.Context, uuid.UUID, domain.Role) ([]domain.User, error) {
	return nil, nil
}
func (s *stubPayoutUserStore) Create(context.Context, *domain.User) error                { return nil }
func (s *stubPayoutUserStore) SetPropertyID(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (s *stubPayoutUserStore) IncrementTokenVersion(context.Context, uuid.UUID) error    { return nil }

func TestOwnerPayoutBatchApprovalRoutesRemoved(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret-key-with-sufficient-length-32"
	pid := uuid.New()
	uid := uuid.New()
	batchID := uuid.New()
	owner := &domain.User{ID: uid, Role: domain.RoleOwner, PropertyID: &pid, Phone: "+919876543210", TokenVersion: 1}
	tok, err := issueTestToken(secret, owner)
	if err != nil {
		t.Fatalf("issue owner token: %v", err)
	}
	userStore := &scopeTestUserStore{users: map[uuid.UUID]*domain.User{uid: owner}}
	propStore := &scopeTestPropertyStore{
		props:  map[uuid.UUID]*domain.Property{pid: {ID: pid, OwnerPhone: owner.Phone}},
		owners: map[uuid.UUID]map[uuid.UUID]bool{pid: {uid: true}},
	}
	router := NewRouter(Deps{
		JWTSecret:     secret,
		PropertyStore: propStore,
		UserStore:     userStore,
		AuthUserRepo:  userStore,
	})
	for _, path := range []string{
		"/api/owner/payouts/batches/" + batchID.String() + "/approve",
		"/api/owner/payouts/batches/" + batchID.String() + "/approve/request-otp",
	} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte("{}")))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for removed route %s (PAYOUT-02), got %d body=%s", path, w.Code, w.Body.String())
		}
	}
}
