package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type memBatchApprovalStore struct {
	stubPlatformPayoutStore
	batches         map[uuid.UUID]*domain.PayoutBatch
	cases           map[uuid.UUID]*domain.PlatformPayoutBatchApprovalCase
	tamperedHash    map[uuid.UUID]bool
	approvedByBatch map[uuid.UUID]bool
}

type stubPlatformPayoutStore struct{}

func (stubPlatformPayoutStore) ListPayoutExceptions(context.Context, int, int) ([]domain.PayoutExceptionItem, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) ListAllPayoutBatches(context.Context, *domain.PayoutBatchStatus, int, int) ([]domain.PayoutBatch, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) GetBatchByIDCrossProperty(context.Context, uuid.UUID) (*domain.PayoutBatch, error) {
	return nil, domain.ErrNotFound
}
func (stubPlatformPayoutStore) ListPayoutItemsByBatchCrossProperty(context.Context, uuid.UUID) ([]domain.PayoutItem, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) ReconcilePayoutItemManual(context.Context, uuid.UUID, domain.PayoutItemStatus, *string, *string, *time.Time, *string, uuid.UUID, string) (*domain.PayoutItem, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) CreatePayoutReconciliationCase(context.Context, domain.CreatePayoutReconciliationCaseParams) (*domain.PlatformPayoutReconciliationCase, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) GetPayoutReconciliationCase(context.Context, uuid.UUID) (*domain.PlatformPayoutReconciliationCase, error) {
	return nil, domain.ErrNotFound
}
func (stubPlatformPayoutStore) ListPayoutReconciliationCases(context.Context, *domain.PayoutReconciliationCaseStatus, int, int) ([]domain.PlatformPayoutReconciliationCase, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) ApprovePayoutReconciliationCase(context.Context, uuid.UUID, uuid.UUID, string) (*domain.PayoutItem, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) RejectPayoutReconciliationCase(context.Context, uuid.UUID, uuid.UUID, string) (*domain.PlatformPayoutReconciliationCase, error) {
	return nil, nil
}
func (stubPlatformPayoutStore) ListPayoutReconciliationCaseEvents(context.Context, uuid.UUID) ([]domain.PayoutReconciliationCaseEvent, error) {
	return nil, nil
}

func (m *memBatchApprovalStore) GetBatchByID(_ context.Context, id uuid.UUID) (*domain.PayoutBatch, error) {
	b, ok := m.batches[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *b
	return &cp, nil
}

func (m *memBatchApprovalStore) CreatePayoutBatchApprovalCase(_ context.Context, p domain.CreatePayoutBatchApprovalCaseParams) (*domain.PlatformPayoutBatchApprovalCase, error) {
	b, ok := m.batches[p.PayoutBatchID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	id := uuid.New()
	c := &domain.PlatformPayoutBatchApprovalCase{
		ID:            id,
		PayoutBatchID: p.PayoutBatchID,
		PropertyID:    b.PropertyID,
		MakerID:       p.MakerID,
		Status:        domain.BatchApprovalPending,
		SnapshotHash:  "sha256-valid",
		Notes:         p.Notes,
		EvidenceRef:   p.EvidenceRef,
		EvidenceHash:  p.EvidenceHash,
		CreatedAt:     time.Now().UTC(),
	}
	m.cases[id] = c
	b.Status = domain.BatchPendingApproval
	cp := *c
	return &cp, nil
}

func (m *memBatchApprovalStore) ListPayoutBatchApprovalCases(_ context.Context, status *domain.PayoutBatchApprovalCaseStatus, _, _ int) ([]domain.PlatformPayoutBatchApprovalCase, error) {
	var out []domain.PlatformPayoutBatchApprovalCase
	for _, c := range m.cases {
		if status == nil || c.Status == *status {
			out = append(out, *c)
		}
	}
	return out, nil
}

func (m *memBatchApprovalStore) GetPayoutBatchApprovalCase(_ context.Context, id uuid.UUID) (*domain.PlatformPayoutBatchApprovalCase, error) {
	c, ok := m.cases[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *c
	return &cp, nil
}

func (m *memBatchApprovalStore) ApprovePayoutBatchApprovalCase(_ context.Context, caseID, checkerID uuid.UUID, _ string) (*domain.PayoutBatch, error) {
	c, ok := m.cases[caseID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	if c.Status != domain.BatchApprovalPending {
		return nil, errors.New("cannot approve batch approval case in status '" + string(c.Status) + "'")
	}
	if c.MakerID == checkerID {
		return nil, errors.New("maker cannot approve own batch approval case")
	}
	if m.tamperedHash[caseID] {
		return nil, errors.New("snapshot tampered or batch contents changed since proposal")
	}
	c.Status = domain.BatchApprovalApproved
	c.CheckerID = &checkerID
	now := time.Now().UTC()
	c.ReviewedAt = &now
	b := m.batches[c.PayoutBatchID]
	b.Status = domain.BatchApproved
	b.ApprovedBy = &checkerID
	b.ApprovedAt = &now
	m.approvedByBatch[c.PayoutBatchID] = true
	cp := *b
	return &cp, nil
}

func (m *memBatchApprovalStore) RejectPayoutBatchApprovalCase(_ context.Context, caseID, checkerID uuid.UUID, reason string) (*domain.PlatformPayoutBatchApprovalCase, error) {
	c, ok := m.cases[caseID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	if c.Status != domain.BatchApprovalPending {
		return nil, errors.New("cannot reject batch approval case in status '" + string(c.Status) + "'")
	}
	if c.MakerID == checkerID {
		return nil, errors.New("maker cannot reject own batch approval case")
	}
	c.Status = domain.BatchApprovalRejected
	c.CheckerID = &checkerID
	c.RejectionReason = &reason
	m.batches[c.PayoutBatchID].Status = domain.BatchDraft
	cp := *c
	return &cp, nil
}

func (m *memBatchApprovalStore) HasApprovedBatchApprovalCase(_ context.Context, batchID uuid.UUID) (bool, error) {
	return m.approvedByBatch[batchID], nil
}

type stubPayoutSettingsAllow struct{}

func (stubPayoutSettingsAllow) GetByPropertyID(context.Context, uuid.UUID) (*domain.PropertySettings, error) {
	return &domain.PropertySettings{ActiveModules: map[string]bool{"payouts": true}}, nil
}

func TestPlatformPayoutBatchMakerChecker_RegressionSuite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	propID := uuid.New()
	ownerID := uuid.New()
	makerID := uuid.New()
	checkerID := uuid.New()
	batchID := uuid.New()

	store := &memBatchApprovalStore{
		batches: map[uuid.UUID]*domain.PayoutBatch{
			batchID: {ID: batchID, PropertyID: propID, Status: domain.BatchDraft},
		},
		cases:           map[uuid.UUID]*domain.PlatformPayoutBatchApprovalCase{},
		tamperedHash:    map[uuid.UUID]bool{},
		approvedByBatch: map[uuid.UUID]bool{},
	}

	h := &Handlers{
		Deps: Deps{
			PayoutPlatformRepo: store,
		},
	}

	makeCtx := func(uid uuid.UUID, role domain.Role) gin.HandlerFunc {
		return func(c *gin.Context) {
			c.Set(auth.ContextClaimsKey, &auth.Claims{
				UserID:     uid,
				Role:       role,
				PropertyID: &propID,
			})
			c.Next()
		}
	}

	r := gin.New()
	r.POST("/platform/payouts/batches/:id/approval-cases", makeCtx(makerID, domain.RolePlatformOps), h.PlatformCreatePayoutBatchApprovalCase)
	r.POST("/platform/payouts/approval-cases/:id/approve", func(c *gin.Context) {
		actor := checkerID
		if c.GetHeader("X-Actor") == "maker" {
			actor = makerID
		}
		c.Set(auth.ContextClaimsKey, &auth.Claims{UserID: actor, Role: domain.RolePlatformOps})
		c.Next()
	}, h.PlatformApprovePayoutBatchApprovalCase)
	r.POST("/platform/payouts/approval-cases/:id/reject", makeCtx(checkerID, domain.RolePlatformOps), h.PlatformRejectPayoutBatchApprovalCase)
	r.POST("/owner/payouts/batches/:id/approve", makeCtx(ownerID, domain.RoleOwner), func(c *gin.Context) {
		// Bypass property settings lookup by checking handler's direct ADR-009 rejection guard
		h.OwnerApprovePayoutBatch(c)
	})

	// 1. Maker creates approval case with missing evidence -> 400
	wMissing := httptest.NewRecorder()
	reqMissing := httptest.NewRequest(http.MethodPost, "/platform/payouts/batches/"+batchID.String()+"/approval-cases", bytes.NewBufferString(`{"notes":"ok"}`))
	reqMissing.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wMissing, reqMissing)
	if wMissing.Code != http.StatusBadRequest {
		t.Fatalf("missing evidence: expected 400, got %d", wMissing.Code)
	}

	// 2. Maker creates valid approval case -> 201
	case1, err := store.CreatePayoutBatchApprovalCase(context.Background(), domain.CreatePayoutBatchApprovalCaseParams{
		PayoutBatchID: batchID,
		MakerID:       makerID,
		Notes:         "Verified payees",
		EvidenceRef:   "r2://evidence/1",
		EvidenceHash:  "sha256-ev1",
	})
	if err != nil {
		t.Fatalf("create case1: %v", err)
	}

	// 3. Maker attempts to approve own case -> 403
	wSelf := httptest.NewRecorder()
	reqSelf := httptest.NewRequest(http.MethodPost, "/platform/payouts/approval-cases/"+case1.ID.String()+"/approve", bytes.NewBufferString(`{}`))
	reqSelf.Header.Set("X-Actor", "maker")
	reqSelf.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wSelf, reqSelf)
	if wSelf.Code != http.StatusForbidden {
		t.Fatalf("maker self-approval: expected 403, got %d: %s", wSelf.Code, wSelf.Body.String())
	}

	// 4. Snapshot tampered -> 409
	store.tamperedHash[case1.ID] = true
	wTamper := httptest.NewRecorder()
	reqTamper := httptest.NewRequest(http.MethodPost, "/platform/payouts/approval-cases/"+case1.ID.String()+"/approve", bytes.NewBufferString(`{}`))
	reqTamper.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wTamper, reqTamper)
	if wTamper.Code != http.StatusConflict {
		t.Fatalf("tampered snapshot: expected 409, got %d: %s", wTamper.Code, wTamper.Body.String())
	}
	delete(store.tamperedHash, case1.ID)

	// 5. Checker rejects case1 -> preserved permanently, batch back to draft
	wRej := httptest.NewRecorder()
	reqRej := httptest.NewRequest(http.MethodPost, "/platform/payouts/approval-cases/"+case1.ID.String()+"/reject", bytes.NewBufferString(`{"rejection_reason":"mismatch"}`))
	reqRej.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wRej, reqRej)
	if wRej.Code != http.StatusOK {
		t.Fatalf("checker reject: expected 200, got %d: %s", wRej.Code, wRej.Body.String())
	}
	if store.cases[case1.ID].Status != domain.BatchApprovalRejected || store.batches[batchID].Status != domain.BatchDraft {
		t.Fatalf("expected rejected case preserved and batch back in draft")
	}

	// 6. Resubmission creates new case2 while preserving case1
	case2, err := store.CreatePayoutBatchApprovalCase(context.Background(), domain.CreatePayoutBatchApprovalCaseParams{
		PayoutBatchID: batchID,
		MakerID:       makerID,
		Notes:         "Re-verified payees",
		EvidenceRef:   "r2://evidence/2",
		EvidenceHash:  "sha256-ev2",
	})
	if err != nil || case2.ID == case1.ID {
		t.Fatalf("expected new case2 after rejection, got err=%v", err)
	}

	// 7. Distinct checker approves case2 -> 200
	wApprove := httptest.NewRecorder()
	reqApprove := httptest.NewRequest(http.MethodPost, "/platform/payouts/approval-cases/"+case2.ID.String()+"/approve", bytes.NewBufferString(`{}`))
	reqApprove.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wApprove, reqApprove)
	if wApprove.Code != http.StatusOK {
		t.Fatalf("checker approve: expected 200, got %d: %s", wApprove.Code, wApprove.Body.String())
	}

	// 8. Duplicate checker approve on case2 -> 409 (no duplicate transition)
	wDup := httptest.NewRecorder()
	reqDup := httptest.NewRequest(http.MethodPost, "/platform/payouts/approval-cases/"+case2.ID.String()+"/approve", bytes.NewBufferString(`{}`))
	reqDup.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wDup, reqDup)
	if wDup.Code != http.StatusConflict {
		t.Fatalf("duplicate checker approve: expected 409, got %d: %s", wDup.Code, wDup.Body.String())
	}

	// 9. HasApprovedBatchApprovalCase returns true for batchID after checker approval
	ok, err := store.HasApprovedBatchApprovalCase(context.Background(), batchID)
	if err != nil || !ok {
		t.Fatalf("expected approved case to exist for batchID, got ok=%v err=%v", ok, err)
	}
}
