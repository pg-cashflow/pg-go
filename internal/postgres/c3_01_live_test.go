package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestC301_CandidateHashes_CrossVersionCollisionAndCleanup(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 180*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	propID := uuid.New()
	reviewerID := uuid.New()
	tenant1 := uuid.New()
	tenant2 := uuid.New()
	tenant3 := uuid.New()
	tenant4 := uuid.New()

	inviteCode := fmt.Sprintf("C1%s", uuid.New().String()[:6])
	_, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, invite_code, owner_name)
		VALUES ($1, 'C301 Test Property', $2, 'Test Owner')
	`, propID, inviteCode)
	if err != nil {
		t.Fatalf("insert property: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, email, full_name, role, status)
		VALUES ($1, $2, 'Test Owner', 'owner', 'active')
	`, reviewerID, fmt.Sprintf("owner-%s@example.com", reviewerID.String()[:8]))
	if err != nil {
		t.Fatalf("insert reviewer user: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO property_owners (property_id, user_id, role, is_active)
		VALUES ($1, $2, 'owner', true)
	`, propID, reviewerID)
	if err != nil {
		t.Fatalf("insert property owner: %v", err)
	}

	for i, tid := range []uuid.UUID{tenant1, tenant2, tenant3, tenant4} {
		_, err = pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, full_name, phone, status, kyc_status)
			VALUES ($1, $2, $3, $4, 'active', 'pending')
		`, tid, propID, fmt.Sprintf("Tenant %d", i+1), fmt.Sprintf("+91900000%04d", i+1))
		if err != nil {
			t.Fatalf("insert tenant %d: %v", i+1, err)
		}
	}

	repo := NewKYCRepo(pool)
	secrets := map[int16]string{1: "v1-secret", 2: "v2-secret"}
	repo.SetIdentitySecrets(secrets)

	v1Hash := domain.ComputeIdentityHash("v1-secret", "aarav sharma", "1995-05-15", "M", "xxxxxxxx5678")
	v2Hash := domain.ComputeIdentityHash("v2-secret", "aarav sharma", "1995-05-15", "M", "xxxxxxxx5678")

	// Tenant 1: verified under v1
	c1 := &domain.KYCConsent{
		ID: uuid.New(), TenantID: tenant1, Purpose: "kyc_verification",
		ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: "h1", ConsentGivenAt: time.Now().UTC(),
	}
	if err := repo.RecordConsent(ctx, c1, "tenant:1"); err != nil {
		t.Fatalf("RecordConsent 1: %v", err)
	}
	ver1, err := repo.InitiateVerificationTx(ctx, tenant1, c1.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_1_"+uuid.NewString()[:6], "tenant:1")
	if err != nil {
		t.Fatalf("InitiateVerificationTx 1: %v", err)
	}
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2013-05-15", "masked_uid": "xxxxxxxx5678"})
	if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, ver1.ID, "xxxxxxxx5678", v1Hash, 1, []domain.IdentityHashCandidate{{HashKeyVersion: 1, IdentityHash: v1Hash}}, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewWithCandidatesTx 1: %v", err)
	}
	if _, err := repo.ApproveManualReviewTx(ctx, ver1.ID, propID, reviewerID, "owner:1"); err != nil {
		t.Fatalf("ApproveManualReviewTx 1: %v", err)
	}

	// Tenant 2: same person submits under v2 with minimized OCRData and precomputed v1+v2 candidates
	c2 := &domain.KYCConsent{
		ID: uuid.New(), TenantID: tenant2, Purpose: "kyc_verification",
		ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: "h2", ConsentGivenAt: time.Now().UTC(),
	}
	if err := repo.RecordConsent(ctx, c2, "tenant:2"); err != nil {
		t.Fatalf("RecordConsent 2: %v", err)
	}
	ver2, err := repo.InitiateVerificationTx(ctx, tenant2, c2.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_2_"+uuid.NewString()[:6], "tenant:2")
	if err != nil {
		t.Fatalf("InitiateVerificationTx 2: %v", err)
	}
	cands2 := []domain.IdentityHashCandidate{
		{HashKeyVersion: 1, IdentityHash: v1Hash},
		{HashKeyVersion: 2, IdentityHash: v2Hash},
	}
	if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, ver2.ID, "xxxxxxxx5678", v2Hash, 2, cands2, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewWithCandidatesTx 2: %v", err)
	}
	approved2, err := repo.ApproveManualReviewTx(ctx, ver2.ID, propID, reviewerID, "owner:2")
	if err != nil {
		t.Fatalf("ApproveManualReviewTx 2: %v", err)
	}
	if !approved2.DuplicateDetected {
		t.Fatal("expected cross-version duplicate_detected=true on tenant 2")
	}

	var candCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_identity_hash_candidates WHERE verification_id = $1`, ver2.ID).Scan(&candCount); err != nil {
		t.Fatalf("count candidates after approval: %v", err)
	}
	if candCount != 0 {
		t.Fatalf("expected 0 candidate rows after approval, got %d", candCount)
	}

	// Tenant 3: candidate cleanup on RejectManualReviewTx
	c3 := &domain.KYCConsent{
		ID: uuid.New(), TenantID: tenant3, Purpose: "kyc_verification",
		ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: "h3", ConsentGivenAt: time.Now().UTC(),
	}
	if err := repo.RecordConsent(ctx, c3, "tenant:3"); err != nil {
		t.Fatalf("RecordConsent 3: %v", err)
	}
	ver3, err := repo.InitiateVerificationTx(ctx, tenant3, c3.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_3_"+uuid.NewString()[:6], "tenant:3")
	if err != nil {
		t.Fatalf("InitiateVerificationTx 3: %v", err)
	}
	if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, ver3.ID, "xxxxxxxx5678", v2Hash, 2, cands2, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewWithCandidatesTx 3: %v", err)
	}
	if _, err := repo.RejectManualReviewTx(ctx, ver3.ID, propID, reviewerID, "blurry", "owner:3"); err != nil {
		t.Fatalf("RejectManualReviewTx 3: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_identity_hash_candidates WHERE verification_id = $1`, ver3.ID).Scan(&candCount); err != nil {
		t.Fatalf("count candidates after rejection: %v", err)
	}
	if candCount != 0 {
		t.Fatalf("expected 0 candidate rows after rejection, got %d", candCount)
	}

	// Tenant 4: candidate cleanup on RevokeConsent
	c4 := &domain.KYCConsent{
		ID: uuid.New(), TenantID: tenant4, Purpose: "kyc_verification",
		ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: "h4", ConsentGivenAt: time.Now().UTC(),
	}
	if err := repo.RecordConsent(ctx, c4, "tenant:4"); err != nil {
		t.Fatalf("RecordConsent 4: %v", err)
	}
	ver4, err := repo.InitiateVerificationTx(ctx, tenant4, c4.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_4_"+uuid.NewString()[:6], "tenant:4")
	if err != nil {
		t.Fatalf("InitiateVerificationTx 4: %v", err)
	}
	if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, ver4.ID, "xxxxxxxx5678", v2Hash, 2, cands2, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewWithCandidatesTx 4: %v", err)
	}
	if err := repo.RevokeConsent(ctx, tenant4, "tenant:4"); err != nil {
		t.Fatalf("RevokeConsent 4: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_identity_hash_candidates WHERE tenant_id = $1`, tenant4).Scan(&candCount); err != nil {
		t.Fatalf("count candidates after revocation: %v", err)
	}
	if candCount != 0 {
		t.Fatalf("expected 0 candidate rows after consent revocation, got %d", candCount)
	}
}
