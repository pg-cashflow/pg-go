package postgres

import (
	"context"
	"errors"
	"os"
	"strings"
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
		INSERT INTO users (id, phone, email, role, property_id, firebase_uid)
		VALUES ($1, $2, $3, 'owner', $4, 'uid-admin-cli')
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
	maintPool := openLiveMaintPool(t, ctx)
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

func openLiveMaintPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	explicit := strings.TrimSpace(os.Getenv("TEST_MAINT_DATABASE_URL"))
	if explicit == "" {
		explicit = strings.TrimSpace(os.Getenv("TEST_DATABASE_MAINT_URL"))
	}
	if explicit == "" {
		if os.Getenv("REQUIRE_DB") == "1" {
			t.Fatalf("REQUIRE_DB=1 but TEST_MAINT_DATABASE_URL / TEST_DATABASE_MAINT_URL is missing or empty")
		}
		t.Skip("TEST_MAINT_DATABASE_URL not set, skipping live pgapp_maint test")
	}
	if err := testutil.ValidateTestURL(explicit); err != nil {
		t.Fatalf("TEST_MAINT_DATABASE_URL rejected by live test safety guard: %v", err)
	}
	p, err := NewPool(ctx, explicit)
	if err != nil {
		t.Fatalf("connect TEST_MAINT_DATABASE_URL: %v", err)
	}
	t.Cleanup(func() { p.Close() })
	if err := ValidateMaintBootstrapRole(ctx, p); err != nil {
		t.Fatalf("TEST_MAINT_DATABASE_URL failed ValidateMaintBootstrapRole: %v", err)
	}
	return p
}

// TestLiveMFA_MaintCLI_PermissionsAndRLS verifies C2-AUTH-01-E-DB, C2-AUTH-01-E-DB-01/03,
// C2-AUTH-01-E-SECRET revocation/audit, C2-AUTH-01-AUDIT-01 typed identities, and single-active-token
// concurrency under the real pgapp_maint role on PostgreSQL 17.
func TestLiveMFA_MaintCLI_PermissionsAndRLS(t *testing.T) {
	adminPool, _ := setupLiveTestPool(t, 30*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	maintPool := openLiveMaintPool(t, ctx)

	// Verify C2-AUTH-01-E-DB-01: pgapp_auth_writer has narrow SELECT (disabled_at) on public.users.
	var hasDisabledAtPriv bool
	if err := adminPool.QueryRow(ctx, `
		SELECT has_column_privilege('pgapp_auth_writer', 'public.users', 'disabled_at', 'SELECT')
	`).Scan(&hasDisabledAtPriv); err != nil {
		t.Fatalf("check has_column_privilege: %v", err)
	}
	if !hasDisabledAtPriv {
		t.Fatalf("expected pgapp_auth_writer to have SELECT (disabled_at) on public.users")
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
	// Active legacy identity (no user_identities row) succeeds.
	admID, admEmail, admRole, active, err := maintRepo.LookupAdminByFirebaseUID(ctx, "proj-1", "fb-ops-1")
	if err != nil || admID != ops1ID || admEmail != "ops1@example.com" || admRole != "platform_ops" || !active {
		t.Fatalf("LookupAdminByFirebaseUID legacy failed: id=%s email=%q role=%q active=%v err=%v", admID, admEmail, admRole, active, err)
	}

	// Active secondary identity in user_identities succeeds for matching project, rejects wrong project.
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO user_identities (user_id, firebase_project_id, firebase_uid, status, link_method)
		VALUES ($1, 'proj-1', 'fb-ops-1-google', 'active', 'firebase_link')
	`, ops1ID); err != nil {
		t.Fatalf("seed secondary identity: %v", err)
	}
	secID, _, _, secActive, err := maintRepo.LookupAdminByFirebaseUID(ctx, "proj-1", "fb-ops-1-google")
	if err != nil || secID != ops1ID || !secActive {
		t.Fatalf("LookupAdminByFirebaseUID secondary failed: id=%s active=%v err=%v", secID, secActive, err)
	}
	if _, _, _, _, err := maintRepo.LookupAdminByFirebaseUID(ctx, "proj-wrong", "fb-ops-1-google"); !errors.Is(err, ErrAdminIdentityNotFound) {
		t.Fatalf("expected ErrAdminIdentityNotFound for wrong firebase project, got: %v", err)
	}

	// Revoked identity in user_identities MUST NOT fall back to legacy users.firebase_uid.
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO user_identities (user_id, firebase_project_id, firebase_uid, status, link_method)
		VALUES ($1, 'proj-1', 'fb-owner-1', 'revoked', 'signup')
	`, ownerID); err != nil {
		t.Fatalf("seed revoked identity: %v", err)
	}
	if _, _, _, _, err := maintRepo.LookupAdminByFirebaseUID(ctx, "proj-1", "fb-owner-1"); !errors.Is(err, ErrAdminIdentityNotFound) {
		t.Fatalf("expected revoked identity to return ErrAdminIdentityNotFound without legacy fallback, got: %v", err)
	}

	// 3. Create + revoke + audit (crisis simulation) as pgapp_maint.
	appUID := "fb-ops-2"
	appEmail := "ops2@example.com"
	tokID, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:            ops1ID,
		TargetRole:        "platform_ops",
		TokenHash:         "ops-hash-" + uuid.NewString(),
		FirebaseProjectID: "proj-1",
		IssuerUID:         "fb-ops-1-google",
		IssuerEmail:       "ops1@example.com",
		ApproverUID:       &appUID,
		ApproverEmail:     &appEmail,
		ExpiresAt:         time.Now().UTC().Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateAdminBootstrapTokenWithID failed: %v", err)
	}
	// Initial owner bootstrap must reject when a second active owner already exists (C2-AUTH-01-INITIAL-TEST-01).
	secondOwnerID := uuid.New()
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id)
		VALUES ($1, '+919900022299', 'second-owner@example.com', 'owner', $2)
	`, secondOwnerID, propID); err != nil {
		t.Fatalf("seed second active owner: %v", err)
	}
	defer func() {
		_, _ = adminPool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, secondOwnerID)
	}()
	if _, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:                     ownerID,
		TargetRole:                 "owner",
		PropertyID:                 &propID,
		TokenHash:                  "init-owner-hash-" + uuid.NewString(),
		FirebaseProjectID:          "proj-1",
		IssuerUID:                  "fb-unregistered-init",
		IssuerEmail:                "init@example.com",
		ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
		AllowInitialOwnerBootstrap: true,
	}); err == nil {
		t.Fatalf("expected initial-owner bootstrap to fail when a second active owner exists")
	}
	revoked, err := maintRepo.RevokeAdminBootstrapToken(ctx, tokID, "delivery_failed")
	if err != nil || !revoked {
		t.Fatalf("RevokeAdminBootstrapToken failed: revoked=%v err=%v", revoked, err)
	}
	if err := maintRepo.RecordBootstrapDeliveryAudit(ctx, tokID, "output-file", "failure", "revoked"); err != nil {
		t.Fatalf("RecordBootstrapDeliveryAudit failed: %v", err)
	}

	// Verify typed admin issuer/approver columns (C2-AUTH-01-AUDIT-01).
	var gotIssuerUID, gotApproverUID *uuid.UUID
	var gotIssuerFB, gotApproverFB *string
	if err := adminPool.QueryRow(ctx, `
		SELECT issuer_user_id, issuer_firebase_uid, approver_user_id, approver_firebase_uid
		FROM user_mfa_bootstrap_tokens
		WHERE id = $1
	`, tokID).Scan(&gotIssuerUID, &gotIssuerFB, &gotApproverUID, &gotApproverFB); err != nil {
		t.Fatalf("inspect admin typed issuer columns: %v", err)
	}
	if gotIssuerUID == nil || *gotIssuerUID != ops1ID || gotIssuerFB == nil || *gotIssuerFB != "fb-ops-1-google" {
		t.Fatalf("unexpected admin issuer columns: user_id=%v fb=%v", gotIssuerUID, gotIssuerFB)
	}
	if gotApproverUID == nil || *gotApproverUID != ops2ID || gotApproverFB == nil || *gotApproverFB != "fb-ops-2" {
		t.Fatalf("unexpected admin approver columns: user_id=%v fb=%v", gotApproverUID, gotApproverFB)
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

	// Verify typed manager issuer columns (C2-AUTH-01-AUDIT-01): issuer_user_id set, issuer_firebase_uid NULL.
	var mgrIssuerUID *uuid.UUID
	var mgrIssuerFB *string
	if err := adminPool.QueryRow(ctx, `
		SELECT issuer_user_id, issuer_firebase_uid
		FROM user_mfa_bootstrap_tokens
		WHERE user_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL
	`, mgrID).Scan(&mgrIssuerUID, &mgrIssuerFB); err != nil {
		t.Fatalf("inspect manager typed issuer columns: %v", err)
	}
	if mgrIssuerUID == nil || *mgrIssuerUID != ownerID || mgrIssuerFB != nil {
		t.Fatalf("unexpected manager issuer columns: user_id=%v fb=%v", mgrIssuerUID, mgrIssuerFB)
	}
}

// TestLiveMFA_InitialOwnerStateMachine verifies C2-AUTH-01-INITIAL-01 and C2-AUTH-01-INITIAL-02
// against real PostgreSQL 17 using pgapp_maint for CLI issuance and pgapp_app for TOTP completion.
func TestLiveMFA_InitialOwnerStateMachine(t *testing.T) {
	adminPool, _ := setupLiveTestPool(t, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	maintPool := openLiveMaintPool(t, ctx)
	maintRepo := NewMFARepo(maintPool)
	appRepo := NewMFARepo(adminPool)

	// Clean up any pre-existing test owners/state on the disposable test DB.
	var existingOwners int
	if err := adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE role = 'owner' AND disabled_at IS NULL`).Scan(&existingOwners); err != nil {
		t.Fatalf("check existing owners: %v", err)
	}
	if existingOwners > 0 {
		t.Skip("skipping TestLiveMFA_InitialOwnerStateMachine: disposable test DB has pre-existing active owners")
	}

	propID := uuid.New()
	initOwnerID := uuid.New()
	regOpsID := uuid.New()

	if _, err := adminPool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'Init Prop', '1 Init St', '+919900033311', 'init@upi', 'Init Owner', $2, $3)
	`, propID, "init-owner-"+initOwnerID.String()[:8]+"@example.com", "INI"+initOwnerID.String()[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		_, _ = adminPool.Exec(context.Background(), `DELETE FROM mfa_bootstrap_state WHERE id = 1`)
		_, _ = adminPool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{initOwnerID, regOpsID})
		_, _ = adminPool.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID)
	}()

	if _, err := adminPool.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id, firebase_uid) VALUES
		($1, '+919900033311', 'init-owner@example.com', 'owner', $3, NULL),
		($2, '+919900033312', 'reg-ops@example.com', 'platform_ops', NULL, 'fb-reg-ops')
	`, initOwnerID, regOpsID, propID); err != nil {
		t.Fatalf("seed users: %v", err)
	}

	// 1. Registered issuer cannot use initial-owner exception (C2-AUTH-01-INITIAL-02).
	if _, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:                     initOwnerID,
		TargetRole:                 "owner",
		PropertyID:                 &propID,
		TokenHash:                  "reg-init-hash-" + uuid.NewString(),
		FirebaseProjectID:          "proj-1",
		IssuerUID:                  "fb-reg-ops",
		IssuerEmail:                "reg-ops@example.com",
		ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
		AllowInitialOwnerBootstrap: true,
	}); err == nil {
		t.Fatalf("expected registered issuer to be rejected when AllowInitialOwnerBootstrap=true")
	}

	// 2. Concurrent initial-owner issuance produces exactly 1 winner.
	var wins int
	var firstTokID uuid.UUID
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			id, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
				UserID:                     initOwnerID,
				TargetRole:                 "owner",
				PropertyID:                 &propID,
				TokenHash:                  "conc-init-hash-" + uuid.NewString(),
				FirebaseProjectID:          "proj-1",
				IssuerUID:                  "fb-init-admin-" + string(rune('a'+idx)),
				IssuerEmail:                "init@example.com",
				ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
				AllowInitialOwnerBootstrap: true,
			})
			if err == nil {
				mu.Lock()
				wins++
				firstTokID = id
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if wins != 1 {
		t.Fatalf("expected exactly 1 concurrent initial-owner winner, got %d", wins)
	}

	// 3. Active pending token blocks a second issuance.
	if _, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:                     initOwnerID,
		TargetRole:                 "owner",
		PropertyID:                 &propID,
		TokenHash:                  "dup-init-hash-" + uuid.NewString(),
		FirebaseProjectID:          "proj-1",
		IssuerUID:                  "fb-init-admin-a",
		IssuerEmail:                "init@example.com",
		ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
		AllowInitialOwnerBootstrap: true,
	}); err == nil {
		t.Fatalf("expected second issuance while pending token is active to be rejected")
	}

	// 4. Revoke pending token -> state becomes 'revoked' -> reissuance succeeds.
	if revoked, err := maintRepo.RevokeAdminBootstrapToken(ctx, firstTokID, "delivery_failed"); err != nil || !revoked {
		t.Fatalf("revoke initial token failed: revoked=%v err=%v", revoked, err)
	}
	tok2Hash := "reissue-revoked-" + uuid.NewString()
	tok2ID, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:                     initOwnerID,
		TargetRole:                 "owner",
		PropertyID:                 &propID,
		TokenHash:                  tok2Hash,
		FirebaseProjectID:          "proj-1",
		IssuerUID:                  "fb-init-admin-a",
		IssuerEmail:                "init@example.com",
		ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
		AllowInitialOwnerBootstrap: true,
	})
	if err != nil {
		t.Fatalf("expected reissuance after revocation to succeed, got: %v", err)
	}

	// 5. Expired pending token -> reissuance succeeds.
	if _, err := adminPool.Exec(ctx, `UPDATE user_mfa_bootstrap_tokens SET expires_at = NOW() - interval '1 minute' WHERE id = $1`, tok2ID); err != nil {
		t.Fatalf("expire tok2: %v", err)
	}
	tok3Hash := "reissue-expired-" + uuid.NewString()
	if _, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:                     initOwnerID,
		TargetRole:                 "owner",
		PropertyID:                 &propID,
		TokenHash:                  tok3Hash,
		FirebaseProjectID:          "proj-1",
		IssuerUID:                  "fb-init-admin-a",
		IssuerEmail:                "init@example.com",
		ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
		AllowInitialOwnerBootstrap: true,
	}); err != nil {
		t.Fatalf("expected reissuance after expiry to succeed, got: %v", err)
	}

	// 6. Consumed token with pending TOTP blocks reissuance.
	ok, err := appRepo.ConsumeBootstrapAndUpsertPendingTOTP(ctx, initOwnerID, "owner", &propID, tok3Hash, []byte("secret-bytes"))
	if err != nil || !ok {
		t.Fatalf("ConsumeBootstrapAndUpsertPendingTOTP failed: ok=%v err=%v", ok, err)
	}
	if _, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:                     initOwnerID,
		TargetRole:                 "owner",
		PropertyID:                 &propID,
		TokenHash:                  "while-totp-pending-" + uuid.NewString(),
		FirebaseProjectID:          "proj-1",
		IssuerUID:                  "fb-init-admin-a",
		IssuerEmail:                "init@example.com",
		ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
		AllowInitialOwnerBootstrap: true,
	}); err == nil {
		t.Fatalf("expected reissuance while TOTP enrollment is pending to be rejected")
	}

	// 7. Crisis rollback: recovery-code persistence failure must roll back TOTP activation,
	//    recovery codes, and bootstrap completion, leaving mfa_bootstrap_state recoverable ('pending').
	if err := appRepo.EnableTOTPAndReplaceRecoveryCodes(ctx, initOwnerID, 200, []string{"rc-hash-1", "rc-hash-1"}); err == nil {
		t.Fatalf("expected duplicate recovery code hash to fail persistence")
	}
	var totpEnabledAfterFail bool
	var rcCountAfterFail int
	var stateAfterFail string
	if err := adminPool.QueryRow(ctx, `SELECT enabled FROM user_mfa_totp WHERE user_id = $1`, initOwnerID).Scan(&totpEnabledAfterFail); err != nil {
		t.Fatalf("check totp after rollback: %v", err)
	}
	if err := adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM user_mfa_recovery_codes WHERE user_id = $1`, initOwnerID).Scan(&rcCountAfterFail); err != nil {
		t.Fatalf("check recovery codes after rollback: %v", err)
	}
	if err := adminPool.QueryRow(ctx, `SELECT status FROM mfa_bootstrap_state WHERE id = 1`).Scan(&stateAfterFail); err != nil {
		t.Fatalf("check bootstrap state after rollback: %v", err)
	}
	if totpEnabledAfterFail || rcCountAfterFail != 0 || stateAfterFail != "pending" {
		t.Fatalf("expected full rollback (enabled=false, rc=0, status=pending), got enabled=%v rc=%d status=%q",
			totpEnabledAfterFail, rcCountAfterFail, stateAfterFail)
	}

	// 8. Successful retry enables TOTP + recovery codes -> state becomes 'completed' -> permanently rejected thereafter.
	if err := appRepo.EnableTOTPAndReplaceRecoveryCodes(ctx, initOwnerID, 200, []string{"rc-hash-1", "rc-hash-2"}); err != nil {
		t.Fatalf("EnableTOTPAndReplaceRecoveryCodes retry failed: %v", err)
	}
	var stateStatus string
	if err := adminPool.QueryRow(ctx, `SELECT status FROM mfa_bootstrap_state WHERE id = 1`).Scan(&stateStatus); err != nil || stateStatus != "completed" {
		t.Fatalf("expected mfa_bootstrap_state.status='completed', got %q (err=%v)", stateStatus, err)
	}
	if _, err := maintRepo.CreateAdminBootstrapTokenWithID(ctx, BootstrapTokenInput{
		UserID:                     initOwnerID,
		TargetRole:                 "owner",
		PropertyID:                 &propID,
		TokenHash:                  "after-completed-" + uuid.NewString(),
		FirebaseProjectID:          "proj-1",
		IssuerUID:                  "fb-init-admin-a",
		IssuerEmail:                "init@example.com",
		ExpiresAt:                  time.Now().UTC().Add(15 * time.Minute),
		AllowInitialOwnerBootstrap: true,
	}); err == nil {
		t.Fatalf("expected initial-owner bootstrap to be permanently rejected after completion")
	}
}

// TestLiveMFA_RecoveryCodeAtomicFailureLockout_Concurrent verifies A-05 against a real
// PostgreSQL 17 database using two independent connection pools. Because failure accounting
// runs inside the same FOR UPDATE transaction on user_mfa_totp, 20 parallel invalid recovery
// attempts lock out strictly at maxAttempts (5) and even a valid recovery code is rejected
// while locked.
func TestLiveMFA_RecoveryCodeAtomicFailureLockout_Concurrent(t *testing.T) {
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
	validHash := "a05-valid-recovery-" + uuid.NewString()

	if _, err := poolA.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'A05 MFA Prop', '1 Lockout St', $2, 'a05@upi', 'A05 Owner', $3, $4)
	`, propID, "+919900055566", "a05-"+userID.String()[:8]+"@example.com", "A05"+userID.String()[:6]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		_, _ = poolA.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = poolA.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID)
	}()

	if _, err := poolA.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id, firebase_uid)
		VALUES ($1, $2, $3, 'owner', $4, $5)
	`, userID, "+919900055566", "a05-"+userID.String()[:8]+"@example.com", propID, "uid-a05-"+userID.String()[:8]); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	repoA := NewMFARepo(poolA)
	repoB := NewMFARepo(poolB)
	if err := repoA.UpsertPendingTOTP(ctx, userID, []byte("enc-secret")); err != nil {
		t.Fatalf("upsert pending totp: %v", err)
	}
	if err := repoA.EnableTOTPAndReplaceRecoveryCodes(ctx, userID, 1, []string{validHash}); err != nil {
		t.Fatalf("enable totp: %v", err)
	}

	const (
		attempts     = 20
		maxAttempts  = 5
		lockDuration = 15 * time.Minute
	)
	noopAudit := func(_ context.Context, _ pgx.Tx) (func(), error) { return func() {}, nil }

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < attempts; i++ {
		repo := repoA
		if i%2 == 1 {
			repo = repoB
		}
		wg.Add(1)
		go func(r *MFARepo, idx int) {
			defer wg.Done()
			<-start
			consumed, _, cerr := r.ConsumeRecoveryCodeAndElevateOrRecordFailure(
				ctx, userID, familyID, "wrong-hash-"+uuid.NewString(), "recovery_code",
				time.Now().UTC().Add(time.Hour), maxAttempts, lockDuration, noopAudit,
			)
			if cerr != nil {
				t.Errorf("attempt %d unexpected error: %v", idx, cerr)
			}
			if consumed {
				t.Errorf("attempt %d unexpectedly consumed an invalid recovery code", idx)
			}
		}(repo, i)
	}
	close(start)
	wg.Wait()

	state, err := repoA.GetTOTP(ctx, userID)
	if err != nil {
		t.Fatalf("GetTOTP after concurrent invalid attempts: %v", err)
	}
	if state.FailedAttempts != maxAttempts {
		t.Fatalf("A-05 regression: expected failed_attempts capped strictly at %d, got %d", maxAttempts, state.FailedAttempts)
	}
	if state.LockedUntil == nil || !state.LockedUntil.After(time.Now().UTC()) {
		t.Fatalf("A-05 regression: expected active locked_until after %d invalid attempts, got %v", maxAttempts, state.LockedUntil)
	}

	// Even a valid recovery code must be rejected while locked.
	consumed, lockedUntil, err := repoB.ConsumeRecoveryCodeAndElevateOrRecordFailure(
		ctx, userID, familyID, validHash, "recovery_code",
		time.Now().UTC().Add(time.Hour), maxAttempts, lockDuration, noopAudit,
	)
	if err != nil {
		t.Fatalf("valid code while locked returned error: %v", err)
	}
	if consumed || lockedUntil == nil || !lockedUntil.After(time.Now().UTC()) {
		t.Fatalf("expected valid recovery code to be rejected while locked, got consumed=%v lockedUntil=%v", consumed, lockedUntil)
	}
}

// TestLiveMFA_ExpiredLockoutRearmsAfterMaxAttempts verifies A05-02 against PostgreSQL:
// once a previous lockout expires, the first invalid attempt resets failed_attempts to 1
// AND clears the expired locked_until to NULL, so subsequent invalid attempts increment
// normally (2, 3, 4, 5) and re-trigger a new future lockout at maxAttempts.
func TestLiveMFA_ExpiredLockoutRearmsAfterMaxAttempts(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	propID := uuid.New()
	userID := uuid.New()
	familyID := uuid.New()
	validHash := "a05-02-valid-recovery-" + uuid.NewString()

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'A05-02 MFA Prop', '2 Lockout St', $2, 'a0502@upi', 'A05-02 Owner', $3, $4)
	`, propID, "+919900055577", "a0502-"+userID.String()[:8]+"@example.com", "A052"+userID.String()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID)
	}()

	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, email, role, property_id, firebase_uid)
		VALUES ($1, $2, $3, 'owner', $4, $5)
	`, userID, "+919900055577", "a0502-"+userID.String()[:8]+"@example.com", propID, "uid-a0502-"+userID.String()[:8]); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	repo := NewMFARepo(pool)
	if err := repo.UpsertPendingTOTP(ctx, userID, []byte("enc-secret")); err != nil {
		t.Fatalf("upsert pending totp: %v", err)
	}
	if err := repo.EnableTOTPAndReplaceRecoveryCodes(ctx, userID, 1, []string{validHash}); err != nil {
		t.Fatalf("enable totp: %v", err)
	}

	// Seed 5 failed attempts and an expired lockout.
	if _, err := pool.Exec(ctx, `
		UPDATE user_mfa_totp
		SET failed_attempts = 5, locked_until = NOW() - INTERVAL '1 minute'
		WHERE user_id = $1
	`, userID); err != nil {
		t.Fatalf("seed expired lockout: %v", err)
	}

	const (
		maxAttempts  = 5
		lockDuration = 15 * time.Minute
	)
	noopAudit := func(_ context.Context, _ pgx.Tx) (func(), error) { return func() {}, nil }

	for i := 1; i <= maxAttempts; i++ {
		consumed, lu, err := repo.ConsumeRecoveryCodeAndElevateOrRecordFailure(
			ctx, userID, familyID, "wrong-hash-"+uuid.NewString(), "recovery_code",
			time.Now().UTC().Add(time.Hour), maxAttempts, lockDuration, noopAudit,
		)
		if err != nil {
			t.Fatalf("attempt %d unexpected error: %v", i, err)
		}
		if consumed {
			t.Fatalf("attempt %d unexpectedly consumed an invalid recovery code", i)
		}
		if i < maxAttempts && lu != nil {
			t.Fatalf("A05-02 regression: attempt %d must clear expired locked_until to NULL, got %v", i, lu)
		}
	}

	state, err := repo.GetTOTP(ctx, userID)
	if err != nil {
		t.Fatalf("GetTOTP after 5 post-expiry attempts: %v", err)
	}
	if state.FailedAttempts != maxAttempts {
		t.Fatalf("A05-02 regression: expected failed_attempts=%d after expired lockout, got %d", maxAttempts, state.FailedAttempts)
	}
	if state.LockedUntil == nil || !state.LockedUntil.After(time.Now().UTC()) {
		t.Fatalf("A05-02 regression: expected new future locked_until, got %v", state.LockedUntil)
	}

	// Verify a valid recovery code remains blocked under the fresh lockout.
	consumed, lockedUntil, err := repo.ConsumeRecoveryCodeAndElevateOrRecordFailure(
		ctx, userID, familyID, validHash, "recovery_code",
		time.Now().UTC().Add(time.Hour), maxAttempts, lockDuration, noopAudit,
	)
	if err != nil {
		t.Fatalf("valid code while re-locked returned error: %v", err)
	}
	if consumed || lockedUntil == nil || !lockedUntil.After(time.Now().UTC()) {
		t.Fatalf("expected valid recovery code to stay blocked under fresh lockout, got consumed=%v lockedUntil=%v", consumed, lockedUntil)
	}
}
