package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/gamification"
	"github.com/pg-cashflow/pg-go/internal/kyc"
	"github.com/pg-cashflow/pg-go/internal/postgres"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

func TestB4_U03_03_Live_HeldRewardRecoveredOnKYCApproval(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live database test in short mode")
	}
	dbURL := testutil.RequireValidatedDB(t, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := postgres.NewPool(ctx, dbURL)
	if err != nil {
		testutil.FailOnSkipIfDBRequired(t, fmt.Sprintf("cannot connect to Postgres: %v", err))
	}
	defer pool.Close()

	ownerID := uuid.New()
	mgrID := uuid.New()
	propID := uuid.New()
	tenantID := uuid.New()
	hazardID := uuid.New()
	consentID := uuid.New()
	verID := uuid.New()
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'U03-03 Prop', '10 Recovery Rd', $2, 'u0303@upi', 'Owner', 'u0303@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "U33"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id, token_version)
		VALUES ($1, $3, 'owner', $5, 1), ($2, $4, 'manager', $5, 1)
	`, ownerID, mgrID, fmt.Sprintf("+919%09d", base+1), fmt.Sprintf("+919%09d", base+2), propID); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO property_owners (property_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING
	`, propID, ownerID); err != nil {
		t.Fatalf("seed property_owners: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO manager_capabilities (property_id, user_id, capability, granted_by)
		VALUES ($1, $2, 'complaints.respond', $3), ($1, $2, 'inspections.write', $3)
		ON CONFLICT DO NOTHING
	`, propID, mgrID, ownerID); err != nil {
		t.Fatalf("seed manager capabilities: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status, majority_date)
		VALUES ($1, $2, 'Unknown Age Tenant', $3, 500000, 'active', NULL)
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+3)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenant_streaks (tenant_id, property_id, cached_balance) VALUES ($1, $2, 0)
		ON CONFLICT (tenant_id) DO NOTHING
	`, tenantID, propID); err != nil {
		t.Fatalf("seed streak: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hazards (id, property_id, reported_by_tenant_id, category, description, status)
		VALUES ($1, $2, $3, 'electrical', 'Loose switch', 'open')
	`, hazardID, propID, tenantID); err != nil {
		t.Fatalf("seed hazard: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO property_gamification_settings (property_id, point_value_paise, earn_cap_per_tenant, expiry_days)
		VALUES ($1, 100, 100, 180) ON CONFLICT DO NOTHING
	`, propID); err != nil {
		t.Fatalf("seed gamification settings: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO point_rules (property_id, code, name, description, points, monthly_cap, is_rsvp, active)
		VALUES ($1, 'HAZARD_REPORT', 'Hazard Report', 'Hazard report reward', 25, 100, FALSE, TRUE)
		ON CONFLICT (property_id, code) DO NOTHING
	`, propID); err != nil {
		t.Fatalf("seed HAZARD_REPORT rule: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO kyc_consent (id, tenant_id, purpose, consent_text, consent_text_hash)
		VALUES ($1, $2, 'tenant_verification', 'consent', 'hash')
	`, consentID, tenantID); err != nil {
		t.Fatalf("seed kyc_consent: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO kyc_verification (
			id, tenant_id, consent_id, vendor_name, vendor_reference_id, method, status,
			masked_uid, identity_hash, hash_key_version, is_dedupable, ocr_data,
			document_bytes, document_content_type, document_url
		) VALUES (
			$1, $2, $3, 'cashfree', $4, 'ocr', 'pending_manual_review',
			'1234', $5, 1, TRUE, '{"majority_date":"2010-01-01"}'::jsonb,
			$6, 'image/jpeg', '/api/owner/kyc/doc'
		)
	`, verID, tenantID, consentID, "cf_ocr_"+uuid.NewString()[:8], "hash_"+verID.String()[:12], []byte("doc")); err != nil {
		t.Fatalf("seed kyc_verification: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_verification WHERE id = $1`, verID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_consent WHERE id = $1`, consentID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM points_ledger WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenant_streaks WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM outbox_events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM events WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM hazards WHERE id = $1`, hazardID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM manager_capabilities WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM property_owners WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM point_rules WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM property_gamification_settings WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id IN ($1, $2)`, ownerID, mgrID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	gamRepo := postgres.NewGamificationRepo(pool)
	tenantRepo := postgres.NewTenantRepo(pool)
	dueRepo := postgres.NewDueRepo(pool)
	gamSvc := gamification.NewService(gamRepo, tenantRepo, dueRepo, events.NoopPublisher{}, gamification.NewBlobStore())

	kycRepo := postgres.NewKYCRepo(pool, nil)
	kycSvc := kyc.NewService(kycRepo, nil, kyc.Config{
		IdentitySecret:           "live-test-kyc-secret-32-bytes!!!!",
		HashKeyVersion:           1,
		VerificationValidityDays: 365,
	})
	kycSvc.SetOnVerificationCompleted(func(hookCtx context.Context, pID, tID uuid.UUID) {
		if err := gamSvc.RetryHeldHazardRewardsForTenant(hookCtx, pID, tID); err != nil {
			t.Errorf("recovery hook failed: %v", err)
		}
	})

	jwtSecret := "live-test-u03-03-jwt-secret-32b!!"
	userRepo := postgres.NewUserRepo(pool)
	propRepo := postgres.NewPropertyRepo(pool)
	router := NewRouter(Deps{
		JWTSecret:         jwtSecret,
		AuthUserRepo:      userRepo,
		PropertyStore:     propRepo,
		CapabilityStore:   postgres.NewCapabilityRepo(pool),
		Gamification:      gamSvc,
		GamificationStore: gamRepo,
		KYCSvc:            kycSvc,
		Pool:              pool,
	})

	mgrTok, err := auth.IssueAccessToken(jwtSecret, &domain.User{
		ID:           mgrID,
		Role:         domain.RoleManager,
		PropertyID:   &propID,
		TokenVersion: 1,
	})
	if err != nil {
		t.Fatalf("issue manager token: %v", err)
	}
	ownerTok, err := auth.IssueAccessToken(jwtSecret, &domain.User{
		ID:           ownerID,
		Role:         domain.RoleOwner,
		PropertyID:   &propID,
		TokenVersion: 1,
	})
	if err != nil {
		t.Fatalf("issue owner token: %v", err)
	}

	// 1. Resolve hazard through normal API while tenant age is unknown -> held_age_verification, 0 ledger rows.
	req1 := httptest.NewRequest(http.MethodPost, "/api/manager/hazards/"+hazardID.String()+"/resolve", bytes.NewBufferString(`{"status":"resolved"}`))
	req1.Header.Set("Authorization", "Bearer "+mgrTok)
	req1.Header.Set("Content-Type", "application/json")
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("resolve hazard status=%d body=%s", w1.Code, w1.Body.String())
	}

	hz1, err := gamRepo.GetHazardByID(ctx, hazardID)
	if err != nil || hz1.RewardStatus != "held_age_verification" || hz1.PointsAwarded {
		t.Fatalf("expected held_age_verification before KYC, got %+v err=%v", hz1, err)
	}

	// 2. Approve KYC through normal owner API -> automatic recovery awards exactly 1 ledger credit.
	req2 := httptest.NewRequest(http.MethodPost, "/api/owner/kyc/"+verID.String()+"/approve", nil)
	req2.Header.Set("Authorization", "Bearer "+ownerTok)
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("approve kyc status=%d body=%s", w2.Code, w2.Body.String())
	}

	hz2, err := gamRepo.GetHazardByID(ctx, hazardID)
	if err != nil || hz2.RewardStatus != "awarded" || !hz2.PointsAwarded {
		t.Fatalf("expected automatic recovery to awarded after KYC approval, got %+v err=%v", hz2, err)
	}
	var ledgerCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM points_ledger WHERE tenant_id=$1 AND ref_type='hazard' AND ref_id=$2`, tenantID, hazardID.String()).Scan(&ledgerCount); err != nil {
		t.Fatalf("count ledger: %v", err)
	}
	if ledgerCount != 1 {
		t.Fatalf("expected exactly 1 ledger credit, got %d", ledgerCount)
	}
}
