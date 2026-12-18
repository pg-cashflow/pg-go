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

func TestC302_ApproveManualReviewTx_PersistsMajorityDateAtomically(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 180*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	migrationsDir := filepath.Join("..", "..", "migrations")
	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	propID := uuid.New()
	tenantID := uuid.New()
	reviewerID := uuid.New()

	inviteCode := fmt.Sprintf("C3%s", uuid.New().String()[:6])
	_, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code, payment_collection_mode)
		VALUES ($1, 'C302 Live Property', '123 Test St', '+919999900002', 'c302@upi', 'C302 Owner', 'c302@test.com', $2, 'manual_proof')
		ON CONFLICT (id) DO NOTHING
	`, propID, inviteCode)
	if err != nil {
		t.Fatalf("seed property: %v", err)
	}

	reviewerPhone := fmt.Sprintf("+9197%08d", time.Now().UnixNano()%100000000)
	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, phone, role)
		VALUES ($1, $2, 'owner')
		ON CONFLICT (id) DO NOTHING
	`, reviewerID, reviewerPhone)
	if err != nil {
		t.Fatalf("seed reviewer: %v", err)
	}

	testPhone := fmt.Sprintf("+9196%08d", time.Now().UnixNano()%100000000)
	_, err = pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, status, rent_amount, due_day)
		VALUES ($1, $2, 'C302 Adult Tenant', $3, 'active', 10000, 5)
		ON CONFLICT (id) DO NOTHING
	`, tenantID, propID, testPhone)
	if err != nil {
		t.Fatalf("seed tenant: %v", err)
	}

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM kyc_verification WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM kyc_consent WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, reviewerID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM properties WHERE id = $1`, propID)
	}()

	encKey := []byte("0123456789abcdef0123456789abcdef")
	repo := NewKYCRepo(pool, encKey)

	consent := &domain.KYCConsent{
		ID:             uuid.New(),
		TenantID:       tenantID,
		ConsentVersion: "v1.0",
		Purpose:        "residency_verification_and_kyc",
	}
	if err := repo.RecordConsent(ctx, consent, "tenant:c302"); err != nil {
		t.Fatalf("RecordConsent: %v", err)
	}

	v, err := repo.InitiateVerificationTx(ctx, tenantID, consent.ID, domain.KYCMethodDigiLocker, "cashfree_secure_id", "cf_dgl_"+uuid.NewString()[:8], "tenant:c302")
	if err != nil {
		t.Fatalf("InitiateVerificationTx: %v", err)
	}

	ocrBytes, _ := json.Marshal(map[string]any{
		"document_type": "aadhaar",
		"source":        "digilocker",
		"majority_date": "2013-05-15",
		"masked_uid":    "xxxxxxxx1234",
	})
	if _, err := repo.SubmitManualReviewTx(ctx, v.ID, "xxxxxxxx1234", "hash_c302_1", string(ocrBytes), "", []byte{0xFF, 0xD8}, "image/jpeg", "cashfree:webhook", "aadhaar"); err != nil {
		t.Fatalf("SubmitManualReviewTx: %v", err)
	}

	approved, err := repo.ApproveManualReviewTx(ctx, v.ID, propID, reviewerID, "owner:c302")
	if err != nil {
		t.Fatalf("ApproveManualReviewTx: %v", err)
	}
	if approved.Status != domain.KYCStatusVerified {
		t.Fatalf("expected verified status, got %s", approved.Status)
	}

	var storedMD *time.Time
	if err := pool.QueryRow(ctx, `SELECT majority_date FROM tenants WHERE id = $1`, tenantID).Scan(&storedMD); err != nil {
		t.Fatalf("query tenant majority_date: %v", err)
	}
	if storedMD == nil || storedMD.Format("2006-01-02") != "2013-05-15" {
		t.Fatalf("expected persisted majority_date 2013-05-15, got %v", storedMD)
	}
	if (domain.Tenant{ID: tenantID, MajorityDate: storedMD}).AgeStatus(time.Now().UTC()) != domain.AgeStateAdult {
		t.Fatalf("expected AgeStateAdult for persisted majority_date")
	}
}
