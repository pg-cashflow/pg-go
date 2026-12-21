package postgres

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func randomSyntheticPhone(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	n := binary.BigEndian.Uint32(b[:]) % 10000000
	return fmt.Sprintf("+91%s%07d", prefix, n)
}

func randomMaskedUID() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%04d", binary.BigEndian.Uint16(b[:])%10000)
}

// TestC308_AdvisoryLock_SerializesAndReleasesOnRollback deterministically proves:
// 1. Two transactions submitting the same normalized identity serialize on pg_advisory_xact_lock.
// 2. While Tx1 holds the advisory transaction lock, Tx2 blocks in pg_locks (locktype='advisory', granted=false).
// 3. Rolling back Tx1 releases the advisory lock so Tx2 proceeds with duplicate_detected=false.
// 4. When a second tenant commits the same normalized identity, both are flagged duplicate_detected=true symmetrically.
func TestC308_AdvisoryLock_SerializesAndReleasesOnRollback(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 120*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	runID := uuid.NewString()[:8]
	propID := uuid.New()
	reviewerID := uuid.New()
	tenantA := uuid.New()
	tenantB := uuid.New()
	inviteCode := fmt.Sprintf("AL%s", uuid.New().String()[:6])

	ownerPhone := randomSyntheticPhone("961")
	ownerEmail := fmt.Sprintf("advlock-%s@example.com", runID)
	secretV1 := "adv-secret-v1-" + runID
	maskedUID := randomMaskedUID()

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
		`, tid, propID, fmt.Sprintf("AdvLock Tenant %s %d", runID, i+1), randomSyntheticPhone(fmt.Sprintf("95%d", i+1))); err != nil {
			t.Fatalf("insert tenant %d: %v", i+1, err)
		}
	}
	t.Cleanup(func() {
		bg, bgCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer bgCancel()
		_, _ = pool.Exec(bg, `DELETE FROM kyc_identity_hash_candidates WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_verification WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_consent WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		// Synthetic tenant/property/user roots are retained when immutable kyc_audit_log
		// rows reference tenants with ON DELETE RESTRICT; drop the disposable DB after runs.
	})

	encKey := []byte("0123456789abcdef0123456789abcdef")
	repo := NewKYCRepo(pool, encKey)
	repo.SetIdentitySecrets(map[int16]string{1: secretV1})
	idHash := domain.ComputeIdentityHash(secretV1, "priya verma "+runID, "1996-08-20", "F", maskedUID)
	lockKey := fmt.Sprintf("kyc:identity:%d:%s", 1, idHash)
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2014-08-20", "masked_uid": maskedUID})

	createPending := func(tid uuid.UUID, tag string) uuid.UUID {
		t.Helper()
		c := &domain.KYCConsent{
			ID: uuid.New(), TenantID: tid, Purpose: "residency_verification_and_kyc",
			ConsentVersion: "v1.0", ConsentText: "consent", ConsentTextHash: "h-" + runID + "-" + tag, ConsentGivenAt: time.Now().UTC(),
		}
		if err := repo.RecordConsent(ctx, c, "tenant:"+tag); err != nil {
			t.Fatalf("RecordConsent %s: %v", tag, err)
		}
		v, err := repo.InitiateVerificationTx(ctx, tid, c.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", fmt.Sprintf("cf_adv_%s_%s_%s", runID, tag, uuid.NewString()[:6]), "tenant:"+tag)
		if err != nil {
			t.Fatalf("InitiateVerificationTx %s: %v", tag, err)
		}
		cands := []domain.IdentityHashCandidate{{HashKeyVersion: 1, IdentityHash: idHash}}
		if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, v.ID, maskedUID, idHash, 1, cands, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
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

// TestC308_TwoConcurrentApproveManualReviewTx_SymmetricDuplicateAndAudit races two real
// ApproveManualReviewTx calls on two distinct tenants sharing the same normalized identity.
// It asserts:
// 1. Both concurrent calls genuinely block as advisory-lock waiters in pg_locks before proceeding.
// 2. Both approvals complete without deadlock.
// 3. Both records are flagged duplicate_detected=true symmetrically.
// 4. Each tenant's duplicate_detected audit log entry is preserved.
// 5. Temporary candidate hash rows are cleaned up for both verifications.
func TestC308_TwoConcurrentApproveManualReviewTx_SymmetricDuplicateAndAudit(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 120*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	runID := uuid.NewString()[:8]
	propID := uuid.New()
	reviewerID := uuid.New()
	tenantA := uuid.New()
	tenantB := uuid.New()
	inviteCode := fmt.Sprintf("CR%s", uuid.New().String()[:6])
	ownerPhone := randomSyntheticPhone("962")
	ownerEmail := fmt.Sprintf("race-%s@example.com", runID)
	secretV1 := "race-secret-v1-" + runID
	secretV2 := "race-secret-v2-" + runID
	maskedUID := randomMaskedUID()

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_collection_mode)
		VALUES ($1, 'C308 Race Prop', '2 Race St', $2, 'race@upi', 'Owner', $3, $4, 'manual_proof')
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
		`, tid, propID, fmt.Sprintf("Race Tenant %s %d", runID, i+1), randomSyntheticPhone(fmt.Sprintf("96%d", i+3))); err != nil {
			t.Fatalf("insert tenant %d: %v", i+1, err)
		}
	}
	t.Cleanup(func() {
		bg, bgCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer bgCancel()
		_, _ = pool.Exec(bg, `DELETE FROM kyc_identity_hash_candidates WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_verification WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_consent WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		// Synthetic tenant/property/user roots are intentionally retained because immutable
		// kyc_audit_log rows reference tenants with ON DELETE RESTRICT; drop the disposable DB after runs.
	})

	encKey := []byte("0123456789abcdef0123456789abcdef")
	repo := NewKYCRepo(pool, encKey)
	repo.SetIdentitySecrets(map[int16]string{1: secretV1, 2: secretV2})
	h1 := domain.ComputeIdentityHash(secretV1, "rohan mehta "+runID, "1994-03-11", "M", maskedUID)
	h2 := domain.ComputeIdentityHash(secretV2, "rohan mehta "+runID, "1994-03-11", "M", maskedUID)
	minOCR, _ := json.Marshal(map[string]any{"document_type": "aadhaar", "majority_date": "2012-03-11", "masked_uid": maskedUID})

	lockKeys := []string{
		fmt.Sprintf("kyc:identity:%d:%s", 1, h1),
		fmt.Sprintf("kyc:identity:%d:%s", 2, h2),
	}
	sort.Strings(lockKeys)
	firstLockKey := lockKeys[0]

	createPending := func(tid uuid.UUID, tag string, reverse bool) uuid.UUID {
		t.Helper()
		c := &domain.KYCConsent{
			ID: uuid.New(), TenantID: tid, Purpose: "residency_verification_and_kyc",
			ConsentVersion: "v1.0", ConsentText: "consent", ConsentTextHash: "rh-" + runID + "-" + tag, ConsentGivenAt: time.Now().UTC(),
		}
		if err := repo.RecordConsent(ctx, c, "tenant:"+tag); err != nil {
			t.Fatalf("RecordConsent %s: %v", tag, err)
		}
		v, err := repo.InitiateVerificationTx(ctx, tid, c.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", fmt.Sprintf("cf_race_%s_%s_%s", runID, tag, uuid.NewString()[:6]), "tenant:"+tag)
		if err != nil {
			t.Fatalf("InitiateVerificationTx %s: %v", tag, err)
		}
		cands := []domain.IdentityHashCandidate{
			{HashKeyVersion: 1, IdentityHash: h1},
			{HashKeyVersion: 2, IdentityHash: h2},
		}
		if reverse {
			// Reversed order exercises deadlock-free sorted advisory lock acquisition.
			cands = []domain.IdentityHashCandidate{
				{HashKeyVersion: 2, IdentityHash: h2},
				{HashKeyVersion: 1, IdentityHash: h1},
			}
		}
		if _, err := repo.SubmitManualReviewWithCandidatesTx(ctx, v.ID, maskedUID, h2, 2, cands, string(minOCR), "", []byte{0xFF, 0xD8}, "image/jpeg", "webhook", "aadhaar"); err != nil {
			t.Fatalf("SubmitManualReviewWithCandidatesTx %s: %v", tag, err)
		}
		return v.ID
	}

	verA := createPending(tenantA, "a", false)
	verB := createPending(tenantB, "b", true)

	// Hold the first sorted advisory lock momentarily so both real ApproveManualReviewTx
	// calls overlap and visibly queue as advisory-lock waiters in pg_locks.
	gateTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin gateTx: %v", err)
	}
	if _, err := gateTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, firstLockKey); err != nil {
		_ = gateTx.Rollback(ctx)
		t.Fatalf("gateTx acquire advisory lock: %v", err)
	}

	// Barrier forces both real ApproveManualReviewTx transactions to race concurrently.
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

	deadline := time.Now().Add(10 * time.Second)
	maxWaiters := 0
	for time.Now().Before(deadline) {
		var waitingCount int
		qErr := pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_locks
			WHERE locktype = 'advisory'
			  AND granted = false
			  AND (classid::bigint << 32 | objid::bigint) = hashtextextended($1, 0)
		`, firstLockKey).Scan(&waitingCount)
		if qErr != nil {
			_ = gateTx.Rollback(ctx)
			wg.Wait()
			t.Fatalf("query pg_locks waiters: %v", qErr)
		}
		if waitingCount > maxWaiters {
			maxWaiters = waitingCount
		}
		if waitingCount >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if err := gateTx.Rollback(ctx); err != nil {
		wg.Wait()
		t.Fatalf("rollback gateTx: %v", err)
	}

	wg.Wait()

	if maxWaiters < 2 {
		t.Fatalf("expected 2 real ApproveManualReviewTx advisory-lock waiters in pg_locks for %s, saw max %d", firstLockKey, maxWaiters)
	}
	if errA != nil || errB != nil {
		t.Fatalf("expected both concurrent approvals to succeed without deadlock, got errA=%v errB=%v", errA, errB)
	}

	var dupA, dupB bool
	if err := pool.QueryRow(ctx, `SELECT duplicate_detected FROM kyc_verification WHERE id = $1`, verA).Scan(&dupA); err != nil {
		t.Fatalf("query dupA: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT duplicate_detected FROM kyc_verification WHERE id = $1`, verB).Scan(&dupB); err != nil {
		t.Fatalf("query dupB: %v", err)
	}
	if !dupA || !dupB {
		t.Fatalf("expected symmetric duplicate_detected=true for both concurrent approvals, got dupA=%v dupB=%v", dupA, dupB)
	}

	for label, tid := range map[string]uuid.UUID{"tenantA": tenantA, "tenantB": tenantB} {
		var auditCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_audit_log WHERE tenant_id = $1 AND action = 'duplicate_detected'`, tid).Scan(&auditCount); err != nil {
			t.Fatalf("query kyc_audit_log for %s: %v", label, err)
		}
		if auditCount < 1 {
			t.Fatalf("expected preserved duplicate_detected audit entry for %s, got %d", label, auditCount)
		}
	}

	var remainingCandidates int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_identity_hash_candidates WHERE verification_id IN ($1, $2)`, verA, verB).Scan(&remainingCandidates); err != nil {
		t.Fatalf("query remaining candidates: %v", err)
	}
	if remainingCandidates != 0 {
		t.Fatalf("expected 0 remaining candidate hash rows after approval, got %d", remainingCandidates)
	}
}
