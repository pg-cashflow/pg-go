package postgres

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// TestLiveKYCRepo_DigiLockerDocFetchAtomicityAndBoundaries verifies KYC-02-R1,
// KYC-02-R2, and KYC-03-R1 directly against PostgreSQL (pg_test).
func TestLiveKYCRepo_DigiLockerDocFetchAtomicityAndBoundaries(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 120*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	cryptoKey := make([]byte, 32)
	_, _ = rand.Read(cryptoKey)
	repo := NewKYCRepo(pool, cryptoKey)

	propID := uuid.New()
	tenantID := uuid.New()
	consentID := uuid.New()
	verifFresh := uuid.New()
	verifExpired := uuid.New()
	verifTooNew := uuid.New()
	verifMid := uuid.New()

	inviteCode := fmt.Sprintf("D%s", uuid.New().String()[:7])
	_, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_collection_mode)
		VALUES ($1, 'Live DocFetch Test Property', '1 Test Rd', '+919999900099', 'docfetch@upi', 'Owner', 'docfetch@test.com', $2, 'manual_proof')
		ON CONFLICT (id) DO NOTHING
	`, propID, inviteCode)
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}

	defer func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM kyc_identity_hash_candidates WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_audit_log WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_verification WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM kyc_consent WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(bg, `DELETE FROM properties WHERE id = $1`, propID)
	}()

	_, err = pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, status, rent_amount, deposit_amount)
		VALUES ($1, $2, 'DocFetch Tenant', '+919999900098', 'active', 10000, 20000)
	`, tenantID, propID)
	if err != nil {
		t.Fatalf("seed tenant: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO kyc_consent (id, tenant_id, purpose, consent_text, consent_version, locale, granted_at)
		VALUES ($1, $2, 'residency_verification_and_kyc', 'test consent', 'v1.0', 'en-IN', NOW())
	`, consentID, tenantID)
	if err != nil {
		t.Fatalf("seed consent: %v", err)
	}

	insertDGL := func(id uuid.UUID, createdAgo time.Duration, ref string) {
		t.Helper()
		_, iErr := pool.Exec(ctx, `
			INSERT INTO kyc_verification (
				id, tenant_id, consent_id, method, status, vendor_name, vendor_reference_id,
				created_at, updated_at, digilocker_doc_fetch_status
			)
			VALUES ($1, $2, $3, 'digilocker', 'pending', 'cashfree', $4, NOW() - $5::interval, NOW() - $5::interval, 'not_started')
		`, id, tenantID, consentID, ref, fmt.Sprintf("%d seconds", int(createdAgo.Seconds())))
		if iErr != nil {
			t.Fatalf("insert verification %s: %v", ref, iErr)
		}
	}

	// 1. Concurrent claim race: 8 goroutines contend for ONE pending DigiLocker row.
	insertDGL(verifFresh, 3*time.Minute, "cf_live_race_"+uuid.NewString()[:8])

	var wins atomic.Int32
	var winningClaim atomic.Value
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cid := uuid.New()
			<-start
			ok, cErr := repo.ClaimDigiLockerDocFetchTx(ctx, verifFresh, cid)
			if cErr != nil {
				t.Errorf("claim error: %v", cErr)
				return
			}
			if ok {
				wins.Add(1)
				winningClaim.Store(cid)
			}
		}()
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 winning PostgreSQL claim, got %d", wins.Load())
	}
	winCID := winningClaim.Load().(uuid.UUID)

	// 2. Claim mismatch must be rejected without mutating status or fetch state.
	wrongCID := uuid.New()
	_, err = repo.SubmitManualReviewAndMarkFetchedTx(
		ctx, verifFresh, wrongCID,
		"xxxxxxxx1234", "hash_wrong", 1,
		[]domain.IdentityHashCandidate{{HashKeyVersion: 1, IdentityHash: "hash_wrong"}},
		`{"source":"digilocker"}`, []byte("jpeg-bytes"), "image/jpeg", "test:mismatch",
	)
	if err == nil {
		t.Fatal("expected claim mismatch error, got nil")
	}

	var curStatus, curFetch string
	if err := pool.QueryRow(ctx, `SELECT status, digilocker_doc_fetch_status FROM kyc_verification WHERE id = $1`, verifFresh).Scan(&curStatus, &curFetch); err != nil {
		t.Fatalf("query after mismatch: %v", err)
	}
	if curStatus != "pending" || curFetch != "in_flight" {
		t.Fatalf("after mismatch expected pending/in_flight, got %s/%s", curStatus, curFetch)
	}

	// 3. Matching claimID commits evidence, pending_manual_review, and fetched atomically.
	updated, err := repo.SubmitManualReviewAndMarkFetchedTx(
		ctx, verifFresh, winCID,
		"xxxxxxxx1234", "hash_ok_live", 1,
		[]domain.IdentityHashCandidate{{HashKeyVersion: 1, IdentityHash: "hash_ok_live"}},
		`{"source":"digilocker","masked_uid":"xxxxxxxx1234"}`, []byte("jpeg-bytes"), "image/jpeg", "test:ok",
	)
	if err != nil {
		t.Fatalf("SubmitManualReviewAndMarkFetchedTx failed: %v", err)
	}
	if updated.Status != domain.KYCStatusPendingManualReview {
		t.Fatalf("expected pending_manual_review, got %s", updated.Status)
	}
	if err := pool.QueryRow(ctx, `SELECT status, digilocker_doc_fetch_status FROM kyc_verification WHERE id = $1`, verifFresh).Scan(&curStatus, &curFetch); err != nil {
		t.Fatalf("query after commit: %v", err)
	}
	if curStatus != "pending_manual_review" || curFetch != "fetched" {
		t.Fatalf("after commit expected pending_manual_review/fetched, got %s/%s", curStatus, curFetch)
	}

	// 4. Expired session (>10m) cannot be claimed.
	insertDGL(verifExpired, 10*time.Minute+5*time.Second, "cf_live_exp_"+uuid.NewString()[:8])
	okExp, err := repo.ClaimDigiLockerDocFetchTx(ctx, verifExpired, uuid.New())
	if err != nil {
		t.Fatalf("claim expired error: %v", err)
	}
	if okExp {
		t.Fatal("expected ClaimDigiLockerDocFetchTx to reject session older than 10 minutes")
	}

	// 5. ListStalePendingVerifications enforces both 2m lower and 10m upper bounds.
	insertDGL(verifTooNew, 90*time.Second, "cf_live_new_"+uuid.NewString()[:8])
	insertDGL(verifMid, 5*time.Minute, "cf_live_mid_"+uuid.NewString()[:8])

	list, err := repo.ListStalePendingVerifications(ctx, time.Now().UTC().Add(-2*time.Minute), 100)
	if err != nil {
		t.Fatalf("ListStalePendingVerifications error: %v", err)
	}
	seen := make(map[uuid.UUID]bool, len(list))
	for _, item := range list {
		seen[item.ID] = true
	}
	if !seen[verifMid] {
		t.Errorf("expected 5m-old session %s to be returned", verifMid)
	}
	if seen[verifTooNew] {
		t.Errorf("expected 90s-old session %s to be excluded", verifTooNew)
	}
	if seen[verifExpired] {
		t.Errorf("expected >10m-old session %s to be excluded", verifExpired)
	}
}
