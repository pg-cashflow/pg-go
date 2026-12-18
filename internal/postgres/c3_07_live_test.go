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

func TestC307_ExpireStaleManualReviews_DeletesCandidatesAtomically(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 180*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	propID := uuid.New()
	tenantID := uuid.New()
	inviteCode := fmt.Sprintf("E7%s", uuid.New().String()[:6])

	if _, err := pool.Exec(ctx, `INSERT INTO properties (id, name, invite_code, owner_name) VALUES ($1, 'C307 Prop', $2, 'Owner')`, propID, inviteCode); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, property_id, full_name, phone, status, kyc_status) VALUES ($1, $2, 'C307 Tenant', $3, 'active', 'pending')`, tenantID, propID, fmt.Sprintf("+91911111%04d", time.Now().Nanosecond()%10000)); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	repo := NewKYCRepo(pool)
	consent := &domain.KYCConsent{
		ID: uuid.New(), TenantID: tenantID, Purpose: "kyc_verification",
		ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: "h1", ConsentGivenAt: time.Now().UTC(),
	}
	if err := repo.RecordConsent(ctx, consent, "tenant:c307"); err != nil {
		t.Fatalf("RecordConsent: %v", err)
	}
	v, err := repo.InitiateVerificationTx(ctx, tenantID, consent.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_c307_"+uuid.NewString()[:6], "tenant:c307")
	if err != nil {
		t.Fatalf("InitiateVerificationTx: %v", err)
	}

	h1 := domain.ComputeIdentityHash("v1-secret", "c307 tenant", "1995-05-15", "M", "5678")
	h2 := domain.ComputeIdentityHash("v2-secret", "c307 tenant", "1995-05-15", "M", "5678")
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2013-05-15", "masked_uid": "5678"})
	if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, v.ID, "5678", h2, 2, []domain.IdentityHashCandidate{
		{HashKeyVersion: 1, IdentityHash: h1},
		{HashKeyVersion: 2, IdentityHash: h2},
	}, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewWithCandidatesTx: %v", err)
	}

	staleAt := time.Now().UTC().Add(-72 * time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE kyc_verification SET updated_at = $2 WHERE id = $1`, v.ID, staleAt); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}

	expired, err := repo.ExpireStaleManualReviews(ctx, time.Now().UTC().Add(-48*time.Hour))
	if err != nil {
		t.Fatalf("ExpireStaleManualReviews: %v", err)
	}
	if expired < 1 {
		t.Fatalf("expected at least 1 expired verification, got %d", expired)
	}

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM kyc_verification WHERE id = $1`, v.ID).Scan(&status); err != nil {
		t.Fatalf("query verification status: %v", err)
	}
	if status != string(domain.KYCStatusExpired) {
		t.Fatalf("expected status expired, got %s", status)
	}

	var candCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_identity_hash_candidates WHERE verification_id = $1`, v.ID).Scan(&candCount); err != nil {
		t.Fatalf("count candidate hashes: %v", err)
	}
	if candCount != 0 {
		t.Fatalf("C3-07 defect: expected 0 candidate rows after manual-review expiry, got %d", candCount)
	}
}

func TestC307_ExpireStaleManualReviews_AuditFailureRollsBack(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 180*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	propID := uuid.New()
	tenantID := uuid.New()
	inviteCode := fmt.Sprintf("R7%s", uuid.New().String()[:6])

	if _, err := pool.Exec(ctx, `INSERT INTO properties (id, name, invite_code, owner_name) VALUES ($1, 'C307 Rollback', $2, 'Owner')`, propID, inviteCode); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, property_id, full_name, phone, status, kyc_status) VALUES ($1, $2, 'C307 RB', $3, 'active', 'pending')`, tenantID, propID, fmt.Sprintf("+91922222%04d", time.Now().Nanosecond()%10000)); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	repo := NewKYCRepo(pool)
	consent := &domain.KYCConsent{
		ID: uuid.New(), TenantID: tenantID, Purpose: "kyc_verification",
		ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: "h1", ConsentGivenAt: time.Now().UTC(),
	}
	if err := repo.RecordConsent(ctx, consent, "tenant:rb"); err != nil {
		t.Fatalf("RecordConsent: %v", err)
	}
	v, err := repo.InitiateVerificationTx(ctx, tenantID, consent.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_rb_"+uuid.NewString()[:6], "tenant:rb")
	if err != nil {
		t.Fatalf("InitiateVerificationTx: %v", err)
	}

	h1 := domain.ComputeIdentityHash("v1-secret", "c307 rb", "1995-05-15", "M", "5678")
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2013-05-15", "masked_uid": "5678"})
	if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, v.ID, "5678", h1, 1, []domain.IdentityHashCandidate{
		{HashKeyVersion: 1, IdentityHash: h1},
	}, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewWithCandidatesTx: %v", err)
	}

	staleAt := time.Now().UTC().Add(-72 * time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE kyc_verification SET updated_at = $2 WHERE id = $1`, v.ID, staleAt); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}

	// Inject an audit-insert failure trigger for manual_review_expired.
	if _, err := pool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION fail_manual_review_expired_audit() RETURNS trigger AS $$
		BEGIN
			IF NEW.action = 'manual_review_expired' THEN
				RAISE EXCEPTION 'injected audit failure';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		DROP TRIGGER IF EXISTS trg_fail_c307_audit ON kyc_audit_log;
		CREATE TRIGGER trg_fail_c307_audit
			BEFORE INSERT ON kyc_audit_log
			FOR EACH ROW EXECUTE FUNCTION fail_manual_review_expired_audit();
	`); err != nil {
		t.Fatalf("create audit failure trigger: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS trg_fail_c307_audit ON kyc_audit_log; DROP FUNCTION IF EXISTS fail_manual_review_expired_audit();`)
	})

	if _, err := repo.ExpireStaleManualReviews(ctx, time.Now().UTC().Add(-48*time.Hour)); err == nil {
		t.Fatal("expected ExpireStaleManualReviews to fail when audit insert fails")
	}

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM kyc_verification WHERE id = $1`, v.ID).Scan(&status); err != nil {
		t.Fatalf("query verification status: %v", err)
	}
	if status != string(domain.KYCStatusPendingManualReview) {
		t.Fatalf("expected rollback to keep pending_manual_review, got %s", status)
	}

	var candCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_identity_hash_candidates WHERE verification_id = $1`, v.ID).Scan(&candCount); err != nil {
		t.Fatalf("count candidate hashes: %v", err)
	}
	if candCount != 1 {
		t.Fatalf("expected rollback to preserve 1 candidate row, got %d", candCount)
	}
}

func TestC307_ConcurrentApprovalAndExpiry_NoOrphanCandidates(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 180*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	propID := uuid.New()
	reviewerID := uuid.New()
	tenantID := uuid.New()
	inviteCode := fmt.Sprintf("C7%s", uuid.New().String()[:6])

	if _, err := pool.Exec(ctx, `INSERT INTO properties (id, name, invite_code, owner_name) VALUES ($1, 'C307 Race', $2, 'Owner')`, propID, inviteCode); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, email, full_name, role, status) VALUES ($1, $2, 'Owner', 'owner', 'active')`, reviewerID, fmt.Sprintf("owner-%s@example.com", reviewerID.String()[:8])); err != nil {
		t.Fatalf("insert reviewer: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO property_owners (property_id, user_id, role, is_active) VALUES ($1, $2, 'owner', true)`, propID, reviewerID); err != nil {
		t.Fatalf("insert property_owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, property_id, full_name, phone, status, kyc_status) VALUES ($1, $2, 'C307 Race', $3, 'active', 'pending')`, tenantID, propID, fmt.Sprintf("+91933333%04d", time.Now().Nanosecond()%10000)); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	repo := NewKYCRepo(pool)
	consent := &domain.KYCConsent{
		ID: uuid.New(), TenantID: tenantID, Purpose: "kyc_verification",
		ConsentVersion: "v1", ConsentText: "consent", ConsentTextHash: "h1", ConsentGivenAt: time.Now().UTC(),
	}
	if err := repo.RecordConsent(ctx, consent, "tenant:race"); err != nil {
		t.Fatalf("RecordConsent: %v", err)
	}
	v, err := repo.InitiateVerificationTx(ctx, tenantID, consent.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_race_"+uuid.NewString()[:6], "tenant:race")
	if err != nil {
		t.Fatalf("InitiateVerificationTx: %v", err)
	}

	h1 := domain.ComputeIdentityHash("v1-secret", "c307 race", "1995-05-15", "M", "5678")
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2013-05-15", "masked_uid": "5678"})
	if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, v.ID, "5678", h1, 1, []domain.IdentityHashCandidate{
		{HashKeyVersion: 1, IdentityHash: h1},
	}, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewWithCandidatesTx: %v", err)
	}

	staleAt := time.Now().UTC().Add(-72 * time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE kyc_verification SET updated_at = $2 WHERE id = $1`, v.ID, staleAt); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = repo.ApproveManualReviewTx(ctx, v.ID, propID, reviewerID, "owner:race")
	}()
	go func() {
		defer wg.Done()
		_, _ = repo.ExpireStaleManualReviews(ctx, time.Now().UTC().Add(-48*time.Hour))
	}()
	wg.Wait()

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM kyc_verification WHERE id = $1`, v.ID).Scan(&status); err != nil {
		t.Fatalf("query verification status: %v", err)
	}
	if status != string(domain.KYCStatusVerified) && status != string(domain.KYCStatusExpired) {
		t.Fatalf("expected verified or expired, got %s", status)
	}

	var candCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_identity_hash_candidates WHERE verification_id = $1`, v.ID).Scan(&candCount); err != nil {
		t.Fatalf("count candidate hashes: %v", err)
	}
	if candCount != 0 {
		t.Fatalf("expected 0 orphan candidate rows after concurrent approval/expiry, got %d", candCount)
	}
}
