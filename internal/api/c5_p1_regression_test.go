package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestResolveRefundRequesterSource(t *testing.T) {
	if got, err := resolveRefundRequesterSource("manager"); err != nil || got != "manager" {
		t.Fatalf("expected ('manager', nil), got (%q, %v)", got, err)
	}
	if got, err := resolveRefundRequesterSource("OWNER"); err != nil || got != "owner" {
		t.Fatalf("expected ('owner', nil), got (%q, %v)", got, err)
	}
	for _, bad := range []string{"tenant", "platform_ops", "", "unknown"} {
		if _, err := resolveRefundRequesterSource(bad); err == nil {
			t.Fatalf("expected error for unsupported requester role %q", bad)
		}
	}
}

func TestBuildApprovedRefundOrderPayload(t *testing.T) {
	raw, err := buildApprovedRefundOrderPayload("ord_cf_123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if parsed["order_id"] != "ord_cf_123" {
		t.Fatalf("expected order_id=ord_cf_123, got %q", parsed["order_id"])
	}
	if _, err := buildApprovedRefundOrderPayload("   "); err == nil {
		t.Fatal("expected error for empty order_id")
	}
}

type fakeSignedBatchApprovalStore struct {
	PayoutPlatformStore
	signedCalled bool
	gotKeyID     string
	gotKeyLen    int
	gotCaseID    uuid.UUID
	gotCheckerID uuid.UUID
}

func (f *fakeSignedBatchApprovalStore) CreatePayoutBatchApprovalCase(context.Context, domain.CreatePayoutBatchApprovalCaseParams) (*domain.PlatformPayoutBatchApprovalCase, error) {
	return nil, nil
}
func (f *fakeSignedBatchApprovalStore) ListPayoutBatchApprovalCases(context.Context, *domain.PayoutBatchApprovalCaseStatus, int, int) ([]domain.PlatformPayoutBatchApprovalCase, error) {
	return nil, nil
}
func (f *fakeSignedBatchApprovalStore) GetPayoutBatchApprovalCase(context.Context, uuid.UUID) (*domain.PlatformPayoutBatchApprovalCase, error) {
	return nil, nil
}
func (f *fakeSignedBatchApprovalStore) ApprovePayoutBatchApprovalCase(context.Context, uuid.UUID, uuid.UUID, string) (*domain.PayoutBatch, error) {
	return nil, domain.ErrInvalidSigningKey
}
func (f *fakeSignedBatchApprovalStore) ApprovePayoutBatchApprovalCaseSigned(_ context.Context, caseID, checkerID uuid.UUID, _ string, signingKey []byte, keyID string) (*domain.PayoutBatch, error) {
	f.signedCalled = true
	f.gotCaseID = caseID
	f.gotCheckerID = checkerID
	f.gotKeyID = keyID
	f.gotKeyLen = len(signingKey)
	return &domain.PayoutBatch{ID: uuid.New(), Status: domain.BatchApproved}, nil
}
func (f *fakeSignedBatchApprovalStore) RejectPayoutBatchApprovalCase(context.Context, uuid.UUID, uuid.UUID, string) (*domain.PlatformPayoutBatchApprovalCase, error) {
	return nil, nil
}
func (f *fakeSignedBatchApprovalStore) HasApprovedBatchApprovalCase(context.Context, uuid.UUID) (bool, error) {
	return true, nil
}

func TestPlatformApprovePayoutBatch_UsesSignedApprovalWhenSupported(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &fakeSignedBatchApprovalStore{}
	caseID := uuid.New()
	checkerID := uuid.New()

	t.Run("fails closed with 503 when signing key unavailable", func(t *testing.T) {
		h := &Handlers{Deps: Deps{PayoutPlatformRepo: store}}
		r := gin.New()
		r.POST("/cases/:id/approve", func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: checkerID, Role: domain.RolePlatformOps})
			c.Next()
		}, h.PlatformApprovePayoutBatchApprovalCase)

		req := httptest.NewRequest(http.MethodPost, "/cases/"+caseID.String()+"/approve", bytes.NewBufferString(`{"notes":"ok"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 without signing key, got %d: %s", w.Code, w.Body.String())
		}
		if store.signedCalled {
			t.Fatal("signed approval must not be invoked without a valid signing key")
		}
	})

	t.Run("calls ApprovePayoutBatchApprovalCaseSigned with active key", func(t *testing.T) {
		key := bytes.Repeat([]byte("k"), domain.MinApprovalSigningKeyLength)
		kr, err := crypto.NewApprovalKeyRing("v2", map[string][]byte{"v2": key})
		if err != nil {
			t.Fatalf("crypto.NewApprovalKeyRing failed: %v", err)
		}
		h := &Handlers{
			Deps: Deps{
				PayoutPlatformRepo:    store,
				PayoutApprovalKeyRing: kr,
			},
		}
		r := gin.New()
		r.POST("/cases/:id/approve", func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: checkerID, Role: domain.RolePlatformOps})
			c.Next()
		}, h.PlatformApprovePayoutBatchApprovalCase)

		req := httptest.NewRequest(http.MethodPost, "/cases/"+caseID.String()+"/approve", bytes.NewBufferString(`{"notes":"verified"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}
		if !store.signedCalled || store.gotKeyID != "v2" || store.gotKeyLen != len(key) || store.gotCaseID != caseID || store.gotCheckerID != checkerID {
			t.Fatalf("unexpected signed approval call state: %+v", store)
		}
	})
}
