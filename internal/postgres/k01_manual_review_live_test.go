package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestK01_ApproveManualReviewTx_MajorityDateLifecycle(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 20*time.Second)
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo := NewKYCRepo(pool)

	seedTenantAndReview := func(t *testing.T, ocrJSON string) (uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		propID := uuid.New()
		ownerID := uuid.New()
		tenantID := uuid.New()
		consentID := uuid.New()
		verifID := uuid.New()
		base := time.Now().UnixNano() % 100000000
		ownerPhone := fmt.Sprintf("+919%09d", base)
		tenantPhone := fmt.Sprintf("+918%09d", base+1)

		if _, err := pool.Exec(ctx, `
			INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
			VALUES ($1, 'K01 Prop', '10 K01 Rd', $2, 'k01@upi', 'K01 Owner', 'k01@test.com', $3)
		`, propID, ownerPhone, "K01"+uuid.NewString()[:5]); err != nil {
			t.Fatalf("seed property: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone, role, property_id) VALUES ($1, $2, 'owner', $3)`, ownerID, ownerPhone, propID); err != nil {
			t.Fatalf("seed owner: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, property_id, name, phone, rent_amount, status) VALUES ($1, $2, 'K01 Tenant', $3, 100000, 'active')`, tenantID, propID, tenantPhone); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO kyc_consent (id, tenant_id, purpose, consent_text, consent_text_hash) VALUES ($1, $2, 'tenant_verification', 'consent', 'hash')`, consentID, tenantID); err != nil {
			t.Fatalf("seed consent: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO kyc_verification (id, tenant_id, consent_id, vendor_name, vendor_reference_id, method, status, masked_uid, identity_hash, hash_key_version, is_dedupable, ocr_data, document_bytes, document_content_type, document_url)
			VALUES ($1, $2, $3, 'cashfree', $4, 'ocr', 'pending_manual_review', '1234', $5, 1, TRUE, $6, $7, 'image/jpeg', '/api/owner/kyc/doc')
		`, verifID, tenantID, consentID, "cf_ocr_"+uuid.NewString()[:8], "hash_"+verifID.String()[:12], ocrJSON, []byte("secret-doc-bytes")); err != nil {
			t.Fatalf("seed verification: %v", err)
		}

		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanCancel()
			_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_audit_log WHERE tenant_id = $1`, tenantID)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_verification WHERE id = $1`, verifID)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM kyc_consent WHERE id = $1`, consentID)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, ownerID)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
		})

		return propID, ownerID, tenantID, verifID
	}

	t.Run("adult majority_date in ocr_data populates tenants.majority_date and purges evidence", func(t *testing.T) {
		propID, ownerID, tenantID, verifID := seedTenantAndReview(t, `{"document_type":"aadhaar","dob_exact":true,"majority_date":"2013-05-15"}`)
		approved, err := repo.ApproveManualReviewTx(ctx, verifID, propID, ownerID, "owner")
		if err != nil {
			t.Fatalf("ApproveManualReviewTx: %v", err)
		}
		if approved.Status != domain.KYCStatusVerified {
			t.Fatalf("expected verified, got %s", approved.Status)
		}

		var md *time.Time
		if err := pool.QueryRow(ctx, `SELECT majority_date FROM tenants WHERE id = $1`, tenantID).Scan(&md); err != nil {
			t.Fatalf("query tenant majority_date: %v", err)
		}
		if md == nil || md.Format("2006-01-02") != "2013-05-15" {
			t.Fatalf("expected tenant majority_date=2013-05-15, got %v", md)
		}
		if ageState := (domain.Tenant{MajorityDate: md}).AgeStatus(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)); ageState != domain.AgeStateAdult {
			t.Fatalf("expected AgeStateAdult, got %s", ageState)
		}

		// Verify OCR evidence and document bytes were purged in the same transaction.
		var ocrData, docURL, docCT *string
		var docBytes []byte
		if err := pool.QueryRow(ctx, `SELECT ocr_data, document_url, document_content_type, document_bytes FROM kyc_verification WHERE id = $1`, verifID).Scan(&ocrData, &docURL, &docCT, &docBytes); err != nil {
			t.Fatalf("query purged verification: %v", err)
		}
		if ocrData != nil || docURL != nil || docCT != nil || len(docBytes) != 0 {
			t.Fatalf("expected evidence purged, got ocr=%v url=%v ct=%v bytes=%d", ocrData, docURL, docCT, len(docBytes))
		}
	})

	t.Run("missing majority_date leaves tenants.majority_date NULL (fail closed)", func(t *testing.T) {
		propID, ownerID, tenantID, verifID := seedTenantAndReview(t, `{"document_type":"aadhaar","dob_exact":false}`)
		if _, err := repo.ApproveManualReviewTx(ctx, verifID, propID, ownerID, "owner"); err != nil {
			t.Fatalf("ApproveManualReviewTx: %v", err)
		}
		var md *time.Time
		if err := pool.QueryRow(ctx, `SELECT majority_date FROM tenants WHERE id = $1`, tenantID).Scan(&md); err != nil {
			t.Fatalf("query tenant majority_date: %v", err)
		}
		if md != nil {
			t.Fatalf("expected NULL majority_date, got %v", md)
		}
		if ageState := (domain.Tenant{MajorityDate: md}).AgeStatus(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)); ageState != domain.AgeStateUnknown {
			t.Fatalf("expected AgeStateUnknown (fail closed), got %s", ageState)
		}
	})

	t.Run("malformed non-empty majority_date fails approval transaction", func(t *testing.T) {
		propID, ownerID, _, verifID := seedTenantAndReview(t, `{"document_type":"aadhaar","dob_exact":true,"majority_date":"not-a-date"}`)
		if _, err := repo.ApproveManualReviewTx(ctx, verifID, propID, ownerID, "owner"); err == nil {
			t.Fatal("expected ApproveManualReviewTx to fail on malformed majority_date")
		}
	})
}
