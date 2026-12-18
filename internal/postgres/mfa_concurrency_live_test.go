package postgres

import (
	"context"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
	// Ensure pgapp_maint is used for admin bootstrap issuance (C2-AUTH-01-E-DB).
	maintPool := openLiveMaintPool(t, ctx, poolA, testDBURL)
	if err := NewMFARepo(maintPool).CreateAdminBootstrapToken(ctx, BootstrapTokenInput{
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

func openLiveMaintPool(t *testing.T, ctx context.Context, adminPool *pgxpool.Pool, testDBURL string) *pgxpool.Pool {
	t.Helper()
	if explicit := os.Getenv("TEST_MAINT_DATABASE_URL"); explicit != "" {
		p, err := NewPool(ctx, explicit)
		if err != nil {
			t.Fatalf("connect TEST_MAINT_DATABASE_URL: %v", err)
		}
		t.Cleanup(func() { p.Close() })
		return p
	}
	// On disposable local test DB, ensure pgapp_maint can log in for this test.
	maintPass := "pgapp_maint_live_test_pw"
	if _, err := adminPool.Exec(ctx, `ALTER ROLE pgapp_maint WITH LOGIN PASSWORD 'pgapp_maint_live_test_pw'`); err != nil {
		t.Fatalf("configure pgapp_maint login on test db: %v", err)
	}
	u, err := url.Parse(testDBURL)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	u.User = url.UserPassword("pgapp_maint", maintPass)
	p, err := NewPool(ctx, u.String())
	if err != nil {
		t.Fatalf("connect as pgapp_maint: %v", err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// TestLiveMFA_MaintCLI_PermissionsAndRLS verifies C2-AUTH-01-E-DB, C2-AUTH-01-E-SECRET revocation/audit,
// and single-active-token concurrency under the real pgapp_maint role on PostgreSQL 17.
func TestLiveMFA_MaintCLI_PermissionsAndRLS(t *testing.T) {
	adminPool, _ := setupLiveTestPool(t, 30*time.Second)
	testDBURL := testutil.RequireDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	maintPool := openLiveMaintPool(t, ctx, adminPool, testDBURL)
	if err := ValidateMaintBootstrapRole(ctx, maintPool); err != nil {
		t.Fatalf("ValidateMaintBootstrapRole failed for pgapp_maint: %v", err)
	}

	propID := uuid.New()
	ownerID := uuid.New()
	mgrID := uuid.New()
	ops1ID := uuid.New()
	ops2ID := uuid.New()

	_, err := adminPool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Maint Live Prop', '20 Maint St', '+919900022211', 'maint@upi', 'Maint Owner', $2, $3)
	`, propID, "maint-owner-"+ownerID.String()[:8]+"@example.com", "MNT"+ownerID.String()[:6])
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		_, _ = adminPool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ownerID, mgrID, ops1ID, ops2ID})
		_, _ = adminPool.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID)
	}()

	_, err = adminPool.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id, firebase_uid) VALUES
		($1, '+919900022211', 'maint-owner@example.com', 'owner', $5, 'fb-owner-1'),
		($2, '+919900022212', 'maint-mgr@example.com', 'manager', $5, 'fb-mgr-1'),
		($3, '+919900022213', 'ops1@example.com', 'platform_ops', NULL, 'fb-ops-1'),
		($4, '+919900022214', 'ops2@example.com', 'platform_ops', NULL, 'fb-ops-2')
	`, ownerID, mgrID, ops1ID, ops2ID, propID)
	if err != nil {
		t.Fatalf("seed users: %v", err)
	}

	// 1. Direct unscoped users query and direct bootstrap insert MUST be blocked/denied for pgapp_maint.
	var directRole string
	if err := maintPool.QueryRow(ctx, `SELECT role::text FROM users WHERE id = $1`, ownerID).Scan(&directRole); err == nil {
		t.Fatalf("expected unscoped users query as pgapp_maint to return 0 rows under RLS, got %q", directRole)
	}
	if _, err := maintPool.Exec(ctx, `
		INSERT INTO user_mfa_bootstrap_tokens (user_id, target_role, property_id, token_hash, issued_by, expires_at)
		VALUES ($1, 'owner', $2, 'direct-hash', 'uid', NOW() + interval '15 minutes')
	`, ownerID, propID); err == nil {
		t.Fatalf("expected direct INSERT on user_mfa_bootstrap_tokens as pgapp_maint to be denied")
	}

	maintRepo := NewMFARepo(maintPool)

	// 2. Narrowly scoped SECURITY DEFINER lookups succeed as pgapp_maint.
	role, pID, err := maintRepo.LookupBootstrapTarget(ctx, ownerID)
	if err != nil || role != "owner" || pID == nil || *pID != propID {
		t.Fatalf("LookupBootstrapTarget failed: role=%q prop=%v err=%v", role, pID, err)
	}
	admID, admEmail, admRole, active, err := maintRepo.LookupAdminByFirebaseUID(ctx, "fb-ops-1")
	if err != nil || admID != ops1ID || admEmail != "ops1@example.com" || admRole != "platform_ops" || !active {
		t.Fatalf("LookupAdminByFirebaseUID failed: id=%s email=%q role=%q active=%v err=%v", admID, admEmail, admRole, active, err)
	}

	// 3. Create + revoke + audit (crisis simulation) as pgapp_maint.
	appUID := "fb-ops-2"
	appEmail := "ops2@example.com"
	tokID, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:        ops1ID,
		TargetRole:    "platform_ops",
		TokenHash:     "ops-hash-" + uuid.NewString(),
		IssuerUID:     "fb-ops-1",
		IssuerEmail:   "ops1@example.com",
		ApproverUID:   &appUID,
		ApproverEmail: &appEmail,
		ExpiresAt:     time.Now().UTC().Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateAdminBootstrapTokenWithID failed: %v", err)
	}
	revoked, err := maintRepo.RevokeAdminBootstrapToken(ctx, tokID, "delivery_failed")
	if err != nil || !revoked {
		t.Fatalf("RevokeAdminBootstrapToken failed: revoked=%v err=%v", revoked, err)
	}
	if err := maintRepo.RecordBootstrapDeliveryAudit(ctx, tokID, "output-file", "failure", "revoked"); err != nil {
		t.Fatalf("RecordBootstrapDeliveryAudit failed: %v", err)
	}

	// 4. Concurrent manager bootstrap reissuance leaves exactly 1 active unrevoked token.
	appRepoA := NewMFARepo(adminPool)
	appRepoB := NewMFARepo(adminPool)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		r := appRepoA
		if i == 1 {
			r = appRepoB
		}
		go func(repo *MFARepo) {
			defer wg.Done()
			<-start
			_ = repo.CreateManagerBootstrapToken(ctx, ownerID, propID, mgrID, "mgr-hash-"+uuid.NewString(), ownerID.String(), time.Now().UTC().Add(15*time.Minute))
		}(r)
	}
	close(start)
	wg.Wait()

	var activeMgrTokens int
	if err := adminPool.QueryRow(ctx, `
		SELECT COUNT(*) FROM user_mfa_bootstrap_tokens
		WHERE user_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL
	`, mgrID).Scan(&activeMgrTokens); err != nil {
		t.Fatalf("count active manager tokens: %v", err)
	}
	if activeMgrTokens != 1 {
		t.Fatalf("expected exactly 1 active manager bootstrap token after concurrent reissuance, got %d", activeMgrTokens)
	}
}
