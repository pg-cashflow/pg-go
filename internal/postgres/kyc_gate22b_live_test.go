package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestLiveKYCRepo_Gate22B_NameMismatchAndEvidenceAudit(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 45*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	phone := "+9198" + uuid.New().String()[:8]
	inviteCode := "G22B" + uuid.New().String()[:6]

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'KYC G22B Prop', '1 Test Rd', '+919800000001', 'o@upi', 'Owner', 'o@example.com', $2)
	`, propID, inviteCode); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, due_day, status)
		VALUES ($1, $2, 'Rajesh Kumar', $3, 100000, 1, 'active')
	`, tenantID, propID, phone); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_audit_log WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_verification WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_consent WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	repo := NewKYCRepo(pool, make([]byte, 32))
	consent := &domain.KYCConsent{
		TenantID:       tenantID,
		Purpose:        "aadhaar_kyc",
		ConsentVersion: "v1",
		ConsentText:    "I consent",
	}
	if err := repo.RecordConsent(ctx, consent, "tenant:"+tenantID.String()); err != nil {
		t.Fatalf("RecordConsent: %v", err)
	}

	v, err := repo.InitiateVerificationTx(ctx, tenantID, consent.ID, domain.KYCMethodOCR, "manual", "ocr_g22b_"+uuid.New().String()[:8], "tenant")
	if err != nil {
		t.Fatalf("InitiateVerificationTx: %v", err)
	}

	updated, err := repo.SubmitManualReviewTx(ctx, v.ID, "1234", "hash_g22b", `{"name_mismatch":true,"name":"Rajesh Sharma"}`, "", []byte("%PDF-1.4 test"), "application/pdf", "tenant", "aadhaar")
	if err != nil {
		t.Fatalf("SubmitManualReviewTx: %v", err)
	}
	if !updated.NameMismatch {
		t.Fatal("expected persisted NameMismatch=true on kyc_verification row")
	}

	if err := repo.RecordEvidenceAccess(ctx, tenantID, v.ID, "owner:"+uuid.NewString(), "kyc_document"); err != nil {
		t.Fatalf("RecordEvidenceAccess: %v", err)
	}
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kyc_audit_log WHERE tenant_id = $1 AND action = 'evidence_accessed'`, tenantID).Scan(&auditCount); err != nil {
		t.Fatalf("query evidence_accessed audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("expected 1 evidence_accessed audit row, got %d", auditCount)
	}
}
