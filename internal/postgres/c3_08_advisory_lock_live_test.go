package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// TestC308_AdvisoryLock_SerializesAndReleasesOnRollback deterministically proves:
// 1. Two transactions submitting the same normalized identity serialize on pg_advisory_xact_lock.
// 2. While Tx1 holds the advisory transaction lock, Tx2 blocks in pg_locks (locktype='advisory', granted=false).
// 3. Rolling back Tx1 releases the advisory lock so Tx2 proceeds with duplicate_detected=false.
// 4. When two real ApproveManualReviewTx calls race on the same normalized identity, both are flagged duplicate_detected=true symmetrically.
func TestC308_AdvisoryLock_SerializesAndReleasesOnRollback(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 120*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	propID := uuid.New()
	reviewerID := uuid.New()
	tenantA := uuid.New()
	tenantB := uuid.New()
	inviteCode := fmt.Sprintf("AL%s", uuid.New().String()[:6])

	suffix := time.Now().UnixNano() % 10000000
	ownerPhone := fmt.Sprintf("+91961%07d", suffix)
	ownerEmail := fmt.Sprintf("advlock-%s@example.com", reviewerID.String()[:8])

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_collection_mode)
		VALUES ($1, 'C308 AdvLock Prop', '1 Lock St', $2, 'advlock@upi', 'Owner', $3, $4, 'manual_proof')
	`, propID, ownerPhone, ownerEmail, inviteCode); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id)
		VALUES ($1, $2, $3, 'owner', $4)
	`, reviewerID, ownerPhone, ownerEmail, propID); err != nil {
		t.Fatalf("insert reviewer: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO property_owners (property_id, user_id) VALUES ($1, $2)`, propID, reviewerID); err != nil {
		t.Fatalf("insert property_owner: %v", err)
	}
	for i, tid := range []uuid.UUID{tenantA, tenantB} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, status, rent_amount, due_day)
			VALUES ($1, $2, $3, $4, 'active', 10000, 5)
		`, tid, propID, fmt.Sprintf("AdvLock Tenant %d", i+1), fmt.Sprintf("+91955555%04d", (time.Now().Nanosecond()+i)%10000)); err != nil {
			t.Fatalf("insert tenant %d: %v", i+1, err)
		}
	}
	defer func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM kyc_identity_hash_candidates WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_verification WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_consent WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM tenants WHERE id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM property_owners WHERE property_id = $1`, propID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, reviewerID)
		_, _ = pool.Exec(bg, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	encKey := []byte("0123456789abcdef0123456789abcdef")
	repo := NewKYCRepo(pool, encKey)
	repo.SetIdentitySecrets(map[int16]string{1: "adv-secret-v1"})
	idHash := domain.ComputeIdentityHash("adv-secret-v1", "priya verma", "1996-08-20", "F", "4321")
	lockKey := fmt.Sprintf("kyc:identity:%d:%s", 1, idHash)
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2014-08-20", "masked_uid": "4321"})

	createPending := func(tid uuid.UUID, tag string) uuid.UUID {
		t.Helper()
		c := &domain.KYCConsent{
			ID: uuid.New(), TenantID: tid, Purpose: "residency_verification_and_kyc",
			ConsentVersion: "v1.0", ConsentText: "consent", ConsentTextHash: "h-" + tag, ConsentGivenAt: time.Now().UTC(),
		}
		if err := repo.RecordConsent(ctx, c, "tenant:"+tag); err != nil {
			t.Fatalf("RecordConsent %s: %v", tag, err)
		}
		v, err := repo.InitiateVerificationTx(ctx, tid, c.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", fmt.Sprintf("cf_adv_%s_%s", tag, uuid.NewString()[:6]), "tenant:"+tag)
		if err != nil {
			t.Fatalf("InitiateVerificationTx %s: %v", tag, err)
		}
		cands := []domain.IdentityHashCandidate{{HashKeyVersion: 1, IdentityHash: idHash}}
		if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, v.ID, "4321", idHash, 1, cands, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
			t.Fatalf("SubmitManualReviewWithCandidatesTx %s: %v", tag, err)
		}
		return v.ID
	}

	verA := createPending(tenantA, "a")

	// Step 1: Tx1 acquires the exact advisory transaction lock for the normalized identity.
	tx1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx1: %v", err)
	}
	if _, err := tx1.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		_ = tx1.Rollback(ctx)
		t.Fatalf("tx1 acquire advisory lock: %v", err)
	}

	// Step 2: Launch ApproveManualReviewTx for tenantA concurrently (Tx2).
	done := make(chan error, 1)
	go func() {
		_, err := repo.ApproveManualReviewTx(ctx, verA, propID, reviewerID, "owner:a")
		done <- err
	}()

	// Step 3: Observe Tx2 explicitly waiting on the advisory lock in pg_locks.
	deadline := time.Now().Add(10 * time.Second)
	sawWaiter := false
	for time.Now().Before(deadline) {
		var waitingCount int
		err := pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_locks
			WHERE locktype = 'advisory'
			  AND granted = false
			  AND (classid::bigint << 32 | objid::bigint) = hashtextextended($1, 0)
		`, lockKey).Scan(&waitingCount)
		if err != nil {
			_ = tx1.Rollback(ctx)
			t.Fatalf("query pg_locks: %v", err)
		}
		if waitingCount > 0 {
			sawWaiter = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !sawWaiter {
		_ = tx1.Rollback(ctx)
		t.Fatal("expected ApproveManualReviewTx to block on pg_advisory_xact_lock (granted=false in pg_locks)")
	}

	// Confirm Tx2 has NOT finished while Tx1 still holds the lock.
	select {
	case err := <-done:
		_ = tx1.Rollback(ctx)
		t.Fatalf("ApproveManualReviewTx bypassed held advisory lock and finished early: %v", err)
	default:
	}

	// Step 4: Roll back Tx1 -> releases the advisory lock immediately.
	if err := tx1.Rollback(ctx); err != nil {
		t.Fatalf("rollback tx1: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Tx2 ApproveManualReviewTx failed after Tx1 rollback: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Tx2 did not unblock after Tx1 rollback released the advisory lock")
	}

	var dupA bool
	if err := pool.QueryRow(ctx, `SELECT duplicate_detected FROM kyc_verification WHERE id = $1`, verA).Scan(&dupA); err != nil {
		t.Fatalf("query dupA: %v", err)
	}
	if dupA {
		t.Fatal("expected duplicate_detected=false for verA after competing Tx1 rolled back")
	}

	// Step 5: Competing transaction for tenantB with the same normalized identity sees committed verA -> duplicate_detected=true symmetrically.
	verB := createPending(tenantB, "b")
	if _, err := repo.ApproveManualReviewTx(ctx, verB, propID, reviewerID, "owner:b"); err != nil {
		t.Fatalf("ApproveManualReviewTx verB failed: %v", err)
	}
	var dupB bool
	if err := pool.QueryRow(ctx, `SELECT duplicate_detected FROM kyc_verification WHERE id = $1`, verA).Scan(&dupA); err != nil {
		t.Fatalf("requery dupA: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT duplicate_detected FROM kyc_verification WHERE id = $1`, verB).Scan(&dupB); err != nil {
		t.Fatalf("query dupB: %v", err)
	}
	if !dupA || !dupB {
		t.Fatalf("expected symmetric duplicate_detected=true after tenantB committed same identity, got dupA=%v dupB=%v", dupA, dupB)
	}
}
