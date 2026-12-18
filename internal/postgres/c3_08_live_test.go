package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestC308_ConcurrentApprovals_SameIdentityDifferentTenants_SymmetricDuplicateFlag(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 180*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	propID := uuid.New()
	reviewerID := uuid.New()
	tenantA := uuid.New()
	tenantB := uuid.New()
	inviteCode := fmt.Sprintf("D8%s", uuid.New().String()[:6])

	if _, err := pool.Exec(ctx, `INSERT INTO properties (id, name, invite_code, owner_name) VALUES ($1, 'C308 Prop', $2, 'Owner')`, propID, inviteCode); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, email, full_name, role, status) VALUES ($1, $2, 'Owner', 'owner', 'active')`, reviewerID, fmt.Sprintf("owner-%s@example.com", reviewerID.String()[:8])); err != nil {
		t.Fatalf("insert reviewer: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO property_owners (property_id, user_id, role, is_active) VALUES ($1, $2, 'owner', true)`, propID, reviewerID); err != nil {
		t.Fatalf("insert property_owner: %v", err)
	}
	for i, tid := range []uuid.UUID{tenantA, tenantB} {
		if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, property_id, full_name, phone, status, kyc_status) VALUES ($1, $2, $3, $4, 'active', 'pending')`,
			tid, propID, fmt.Sprintf("C308 Tenant %d", i+1), fmt.Sprintf("+91944444%04d", (time.Now().Nanosecond()+i)%10000)); err != nil {
			t.Fatalf("insert tenant %d: %v", i+1, err)
		}
	}

	repo := NewKYCRepo(pool)
	repo.SetIdentitySecrets(map[int16]string{1: "v1-secret", 2: "v2-secret"})
	h1 := domain.ComputeIdentityHash("v1-secret", "aarav sharma", "1995-05-15", "M", "5678")
	h2 := domain.ComputeIdentityHash("v2-secret", "aarav sharma", "1995-05-15", "M", "5678")
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2013-05-15", "masked_uid": "5678"})

	var verA, verB uuid.UUID
	for i, tid := range []uuid.UUID{tenantA, tenantB} {
		c := &domain.KYCConsent{
			ID: uuid.New(), TenantID: tid, Purpose: "kyc_verification",
			ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: fmt.Sprintf("h-%d", i), ConsentGivenAt: time.Now().UTC(),
		}
		if err := repo.RecordConsent(ctx, c, fmt.Sprintf("tenant:%d", i)); err != nil {
			t.Fatalf("RecordConsent %d: %v", i, err)
		}
		v, err := repo.InitiateVerificationTx(ctx, tid, c.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", fmt.Sprintf("cf_c308_%d_%s", i, uuid.NewString()[:6]), fmt.Sprintf("tenant:%d", i))
		if err != nil {
			t.Fatalf("InitiateVerificationTx %d: %v", i, err)
		}
		cands := []domain.IdentityHashCandidate{
			{HashKeyVersion: 1, IdentityHash: h1},
			{HashKeyVersion: 2, IdentityHash: h2},
		}
		if i == 1 {
			// Reverse candidate insertion order on tenantB to exercise deadlock-free sorting.
			cands = []domain.IdentityHashCandidate{
				{HashKeyVersion: 2, IdentityHash: h2},
				{HashKeyVersion: 1, IdentityHash: h1},
			}
		}
		if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, v.ID, "5678", h2, 2, cands, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
			t.Fatalf("SubmitManualReviewWithCandidatesTx %d: %v", i, err)
		}
		if i == 0 {
			verA = v.ID
		} else {
			verB = v.ID
		}
	}

	// Barrier to force both independent connections into ApproveManualReviewTx simultaneously.
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, errA = repo.ApproveManualReviewTx(ctx, verA, propID, reviewerID, "owner:a")
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errB = repo.ApproveManualReviewTx(ctx, verB, propID, reviewerID, "owner:b")
	}()
	close(start)
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("unexpected approval errors: errA=%v errB=%v", errA, errB)
	}

	var dupA, dupB bool
	if err := pool.QueryRow(ctx, `SELECT duplicate_detected FROM kyc_verification WHERE id = $1`, verA).Scan(&dupA); err != nil {
		t.Fatalf("query dupA: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT duplicate_detected FROM kyc_verification WHERE id = $1`, verB).Scan(&dupB); err != nil {
		t.Fatalf("query dupB: %v", err)
	}
	if !dupA || !dupB {
		t.Fatalf("C3-08 race defect: expected both concurrent approvals to be flagged duplicate_detected=true, got dupA=%v dupB=%v", dupA, dupB)
	}
}
