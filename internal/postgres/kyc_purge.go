package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// PurgeTenantKYCOnVacateTx atomically retires active KYC verifications, purges DB-resident
// identity PII/document bytes, deletes candidate identity hashes, neutralizes queued webhook
// inbox entries (including newly ingested 'received' rows), and marks the tenant vacated while
// clearing profile identity/guardian PII and legacy ID-photo bytes (C3-RET-01 / C3-RET-03).
func PurgeTenantKYCOnVacateTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
	// 1. Retire active KYC verifications and purge DB-resident identity PII/documents.
	if _, err := tx.Exec(ctx, `
		UPDATE kyc_verification
		SET status = CASE
				WHEN status IN ('verified', 'pending', 'request_unknown', 'pending_manual_review') THEN 'expired'
				ELSE status
			END,
			masked_uid = NULL,
			identity_hash = NULL,
			attested_photo_bytes = NULL,
			photo_stored = FALSE,
			document_bytes = NULL,
			document_content_type = NULL,
			document_url = NULL,
			ocr_data = NULL,
			updated_at = NOW()
		WHERE tenant_id = $1`,
		tenantID,
	); err != nil {
		return fmt.Errorf("purge kyc on vacate: %w", err)
	}

	// 2. Delete temporary candidate identity hashes for the vacated tenant.
	if _, err := tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE tenant_id = $1`, tenantID); err != nil {
		return fmt.Errorf("delete kyc candidate hashes on vacate: %w", err)
	}

	// 3. Reconcile any queued webhook inbox items so delayed callbacks cannot repopulate PII.
	if _, err := tx.Exec(ctx, `
		UPDATE kyc_webhook_inbox
		SET processing_status = 'processed',
			processed_at = NOW(),
			error_message = 'tenant_vacated',
			claim_token = NULL,
			lease_expires_at = NULL
		WHERE processing_status IN ('received', 'pending', 'processing', 'failed')
		  AND (
			verification_id IN (SELECT vendor_reference_id FROM kyc_verification WHERE tenant_id = $1 AND vendor_reference_id <> '')
			OR reference_id IN (SELECT cf_reference_id FROM kyc_verification WHERE tenant_id = $1 AND cf_reference_id IS NOT NULL)
		  )`,
		tenantID,
	); err != nil {
		return fmt.Errorf("reconcile kyc inbox on vacate: %w", err)
	}

	// 4. Mark tenant vacated and clear profile identity/guardian PII plus legacy ID-photo bytes.
	if _, err := tx.Exec(ctx, `
		UPDATE tenants
		SET status = $2,
			aadhaar_last4 = NULL,
			id_photo_bytes = NULL,
			has_id_photo = FALSE,
			guardian_name = NULL,
			guardian_phone = NULL,
			guardian_relation = NULL,
			guardian_kyc_reference_id = NULL,
			guardian_consent_verified_at = NULL,
			updated_at = NOW()
		WHERE id = $1`, tenantID, domain.TenantStatusVacated); err != nil {
		return fmt.Errorf("update tenant status: %w", err)
	}

	return nil
}
