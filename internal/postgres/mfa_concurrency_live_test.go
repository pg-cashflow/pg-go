package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/requestscope"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestLiveMFA_RLSElevation_And_ConcurrentReplayProtection verifies C2-AUTH-01-B and C2-AUTH-01-D
// against a real PostgreSQL 17 database using two independent connection pools (simulating two API replicas).
func TestLiveMFA_RLSElevation_And_ConcurrentReplayProtection(t *testing.T) {
	poolA, _ := setupLiveTestPool(t, 30*time.Second)
	testDBURL := testutil.RequireDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	poolB, err := NewPool(ctx, testDBURL)
	if err != nil {
		t.Fatalf("second replica pool connect: %v", err)
	}
	defer poolB.Close()

	propID := uuid.New()
	userID := uuid.New()
	familyID := uuid.New()

	// Seed fixture property & owner user.
	_, err = poolA.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'MFA Live Prop', '10 MFA St', $2, 'mfa@upi', 'MFA Owner', $3, $4)
	`, propID, "+919900011122", "mfa-owner-"+userID.String()[:8]+"@example.com", "MFA"+userID.String()[:6])
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		_, _ = poolA.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = poolA.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID)
	}()

	_, err = poolA.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id)
		VALUES ($1, $2, $3, 'owner', $4)
	`, userID, "+919900011122", "mfa-owner-"+userID.String()[:8]+"@example.com", propID)
	if err != nil {
		t.Fatalf("seed user: %v", err)
	}

	repoA := NewMFARepo(poolA)
	repoB := NewMFARepo(poolB)
	userRepoB := NewUserRepo(poolB)

	// 1. Concurrent atomic bootstrap consumption + pending TOTP persistence across two replicas: exactly 1 succeeds.
	bootHash := "live-boot-hash-" + uuid.NewString()
	if err := repoA.CreateAdminBootstrapToken(ctx, BootstrapTokenInput{
		UserID:      userID,
		TargetRole:  "owner",
		PropertyID:  &propID,
		TokenHash:   bootHash,
		IssuerUID:   "uid-admin-cli",
		IssuerEmail: "admin@example.com",
		ExpiresAt:   time.Now().UTC().Add(15 * time.Minute),
	}); err != nil {
		t.Fatalf("create bootstrap token: %v", err)
	}

	// C2-AUTH-01-G: Same-property cross-user query as pgapp_app cannot see userID's bootstrap token.
	otherUserID := uuid.New()
	crossCtx := requestscope.WithUserID(ctx, otherUserID)
	crossCtx = requestscope.WithPropertyID(crossCtx, propID)
	var visibleCount int
	if err := WithinTx(crossCtx, poolB, func(tx pgx.Tx) error {
		return tx.QueryRow(crossCtx, `SELECT COUNT(*) FROM user_mfa_bootstrap_tokens WHERE user_id = $1`, userID).Scan(&visibleCount)
	}); err != nil {
		t.Fatalf("cross-user RLS check failed: %v", err)
	}
	if visibleCount != 0 {
		t.Fatalf("C2-AUTH-01-G violation: same-property cross-user saw %d bootstrap rows, expected 0", visibleCount)
	}

	var bootWins int
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, r := range []*MFARepo{repoA, repoB} {
		wg.Add(1)
		go func(repo *MFARepo) {
			defer wg.Done()
			<-start
			ok, cerr := repo.ConsumeBootstrapAndUpsertPendingTOTP(ctx, userID, "owner", &propID, bootHash, []byte("encrypted-secret-bytes"))
			if cerr != nil {
				t.Errorf("consume bootstrap error: %v", cerr)
				return
			}
			if ok {
				mu.Lock()
				bootWins++
				mu.Unlock()
			}
		}(r)
	}
	close(start)
	wg.Wait()
	if bootWins != 1 {
		t.Fatalf("expected exactly 1 atomic bootstrap+enroll winner across 2 replicas, got %d", bootWins)
	}

	// 2. Enable TOTP and test concurrent ConsumeTOTPStep across two replicas: exactly 1 succeeds.
	if err := repoA.EnableTOTPAndReplaceRecoveryCodes(ctx, userID, 100, []string{"hash-1"}); err != nil {
		t.Fatalf("enable totp: %v", err)
	}

	var totpWins int
	start2 := make(chan struct{})
	for _, r := range []*MFARepo{repoA, repoB} {
		wg.Add(1)
		go func(repo *MFARepo) {
			defer wg.Done()
			<-start2
			ok, cerr := repo.ConsumeTOTPStep(ctx, userID, 101)
			if cerr != nil {
				t.Errorf("consume totp step error: %v", cerr)
				return
			}
			if ok {
				mu.Lock()
				totpWins++
				mu.Unlock()
			}
		}(r)
	}
	close(start2)
	wg.Wait()
	if totpWins != 1 {
		t.Fatalf("expected exactly 1 TOTP step winner across 2 replicas, got %d", totpWins)
	}

	// 3. C2-AUTH-01-B: Replica A elevates session family; Replica B verifies via UserRepo.IsFamilyMFAElevated under FORCE RLS.
	if err := repoA.ElevateSessionFamily(ctx, userID, familyID, "totp", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("elevate session family on replica A: %v", err)
	}
	elevated, err := userRepoB.IsFamilyMFAElevated(ctx, userID, familyID)
	if err != nil {
		t.Fatalf("replica B UserRepo.IsFamilyMFAElevated error: %v", err)
	}
	if !elevated {
		t.Fatalf("expected replica B UserRepo.IsFamilyMFAElevated to return true under pgapp_app FORCE RLS")
	}

	// Revoke on replica A -> replica B immediately sees false.
	if err := repoA.RevokeFamilyElevation(ctx, userID, familyID); err != nil {
		t.Fatalf("revoke family elevation: %v", err)
	}
	elevatedAfter, err := userRepoB.IsFamilyMFAElevated(ctx, userID, familyID)
	if err != nil {
		t.Fatalf("replica B after revoke error: %v", err)
	}
	if elevatedAfter {
		t.Fatalf("expected replica B to reject revoked MFA elevation")
	}
}
