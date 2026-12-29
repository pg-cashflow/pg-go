package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pg-cashflow/pg-go/internal/crypto"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type KYCRepo struct {
	pool                     *pgxpool.Pool
	db                       DBTX
	txRole                   string
	cryptoKey                []byte
	keyRing                  *crypto.KeyRing
	identitySecrets          map[int16]string
	verificationValidityDays int
}

// WithTxRole configures the explicit PostgreSQL role used for transactions opened by this repo.
func (r *KYCRepo) WithTxRole(role string) *KYCRepo {
	r.txRole = role
	return r
}

// SetVerificationValidityDays configures how many days a verification remains valid.
// A value of 0 or negative means verifications never expire.
func (r *KYCRepo) SetVerificationValidityDays(days int) {
	r.verificationValidityDays = days
}

// SetIdentitySecrets configures versioned HMAC-SHA256 secrets for cross-version duplicate screening.
func (r *KYCRepo) SetIdentitySecrets(secrets map[int16]string) {
	r.identitySecrets = secrets
}

func NewKYCRepo(pool *pgxpool.Pool, args ...any) *KYCRepo {
	var key []byte
	var db DBTX = pool
	for _, arg := range args {
		switch v := arg.(type) {
		case DBTX:
			if v != nil {
				db = v
			}
		case []byte:
			key = v
		}
	}
	r := &KYCRepo{pool: pool, db: db, cryptoKey: key}
	if len(key) == 32 {
		if kr, err := crypto.NewKeyRing(crypto.CurrentKeyVersion, key); err == nil {
			r.keyRing = kr
		}
	}
	return r
}

func (r *KYCRepo) WithScopedDB(db DBTX) *KYCRepo {
	return &KYCRepo{
		pool:                     r.pool,
		db:                       db,
		cryptoKey:                r.cryptoKey,
		keyRing:                  r.keyRing,
		identitySecrets:          r.identitySecrets,
		verificationValidityDays: r.verificationValidityDays,
	}
}

func (r *KYCRepo) SetCryptoKey(key []byte) {
	r.cryptoKey = key
	if len(key) == 32 {
		if kr, err := crypto.NewKeyRing(crypto.CurrentKeyVersion, key); err == nil {
			r.keyRing = kr
		}
	} else {
		r.keyRing = nil
	}
}

// SetKeyRing sets the versioned key ring for encrypting and decrypting KYC documents.
func (r *KYCRepo) SetKeyRing(kr *crypto.KeyRing) {
	r.keyRing = kr
	if kr != nil && len(kr.PrimaryKey()) == 32 {
		r.cryptoKey = kr.PrimaryKey()
	}
}

func (r *KYCRepo) encryptBytes(plaintext []byte) ([]byte, error) {
	if len(plaintext) == 0 {
		return plaintext, nil
	}
	if r.keyRing != nil {
		return crypto.EncryptWithKeyRing(r.keyRing, plaintext)
	}
	// No key configured: permitted only for disabled-KYC or unit-test construction paths;
	// application bootstrap refuses to start with KYC enabled without KYC_DOC_CRYPTO_KEY.
	if len(r.cryptoKey) == 0 {
		return plaintext, nil
	}
	// Key present but wrong length: fail loud. A misconfigured key must never silently
	// degrade to plaintext storage of Aadhaar documents.
	if len(r.cryptoKey) != 32 {
		return nil, fmt.Errorf("kyc: encrypt: key is present but %d bytes (must be 32): configuration error", len(r.cryptoKey))
	}
	return crypto.Encrypt(r.cryptoKey, plaintext)
}

func (r *KYCRepo) decryptBytes(ciphertext []byte) ([]byte, error) {
	if len(ciphertext) == 0 {
		return ciphertext, nil
	}
	// No key configured: data was stored without encryption, return as-is.
	if len(r.cryptoKey) == 0 && r.keyRing == nil {
		return ciphertext, nil
	}
	// Key present but wrong length: fail loud — same invariant as encryptBytes.
	if r.keyRing == nil && len(r.cryptoKey) != 32 {
		return nil, fmt.Errorf("kyc: decrypt: key is present but %d bytes (must be 32): configuration error", len(r.cryptoKey))
	}
	if r.keyRing != nil {
		dec, _, err := crypto.DecryptWithKeyRing(r.keyRing, ciphertext)
		if err != nil {
			return nil, fmt.Errorf("kyc: decrypt: AEAD authentication failed (wrong key, corrupt data, or tampered bytes): %w", err)
		}
		return dec, nil
	}
	dec, _, err := crypto.Decrypt(r.cryptoKey, ciphertext)
	if err != nil {
		// Do NOT fall through to returning raw ciphertext on AEAD failure.
		// An AEAD tag mismatch means: wrong key version, corrupted row, or tampered bytes.
		// Serving raw ciphertext as if it were plaintext silently exposes garbage bytes
		// to callers (GetKYCDocument, GetAttestedPhoto) and makes the error branch dead code.
		return nil, fmt.Errorf("kyc: decrypt: AEAD authentication failed (wrong key, corrupt data, or tampered bytes): %w", err)
	}
	return dec, nil
}

const (
	kycVerificationCols = `id, tenant_id, consent_id, vendor_name, vendor_reference_id,
		masked_uid, identity_hash, hash_key_version, is_dedupable, duplicate_detected, method,
		status, failure_reason, qr_status, name_mismatch, attested_photo_bytes, photo_stored,
		reviewed_by, reviewed_at, rejection_reason, ocr_data::text, document_url,
		verified_at, expires_at, created_at, updated_at, COALESCE(document_type, 'aadhaar'),
		cf_reference_id, verified_legal_name`

	kycConsentCols = `id, tenant_id, purpose, consent_version, consent_text,
		consent_text_hash, consent_given_at, ip_address::text, user_agent, revoked_at`

	kycAuditCols = `id, tenant_id, actor, action, detail_hash, prev_hash, created_at`
)

func (r *KYCRepo) scanKYCVerification(row pgx.Row) (*domain.KYCVerification, error) {
	var v domain.KYCVerification
	var docType string
	err := row.Scan(
		&v.ID, &v.TenantID, &v.ConsentID, &v.VendorName, &v.VendorReferenceID,
		&v.MaskedUID, &v.IdentityHash, &v.HashKeyVersion, &v.IsDedupable, &v.DuplicateDetected, &v.Method,
		&v.Status, &v.FailureReason, &v.QRStatus, &v.NameMismatch, &v.AttestedPhotoBytes, &v.PhotoStored,
		&v.ReviewedBy, &v.ReviewedAt, &v.RejectionReason, &v.OCRData, &v.DocumentURL,
		&v.VerifiedAt, &v.ExpiresAt, &v.CreatedAt, &v.UpdatedAt, &docType,
		&v.CFReferenceID, &v.VerifiedLegalName,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrVerificationNotFound
		}
		return nil, err
	}
	v.DocumentType = domain.NormalizeDocumentType(docType)
	if v.OCRData != nil && *v.OCRData != "" {
		var encWrapper struct {
			Encrypted  bool   `json:"encrypted"`
			Ciphertext string `json:"ciphertext"`
		}
		if err := json.Unmarshal([]byte(*v.OCRData), &encWrapper); err == nil && encWrapper.Encrypted {
			if encWrapper.Ciphertext == "" {
				return nil, fmt.Errorf("%w: empty ciphertext in encrypted envelope", domain.ErrOCRDecryptionFailed)
			}
			cipherBytes, err := base64.StdEncoding.DecodeString(encWrapper.Ciphertext)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid base64 in encrypted envelope: %v", domain.ErrOCRDecryptionFailed, err)
			}
			dec, err := r.decryptBytes(cipherBytes)
			if err != nil {
				return nil, fmt.Errorf("%w: cryptographic decryption failed", domain.ErrOCRDecryptionFailed)
			}
			decStr := string(dec)
			v.OCRData = &decStr
		}
	}
	return &v, nil
}

func scanKYCConsent(row pgx.Row) (*domain.KYCConsent, error) {
	var c domain.KYCConsent
	err := row.Scan(
		&c.ID, &c.TenantID, &c.Purpose, &c.ConsentVersion, &c.ConsentText,
		&c.ConsentTextHash, &c.ConsentGivenAt, &c.IPAddress, &c.UserAgent, &c.RevokedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrVerificationNotFound
		}
		return nil, err
	}
	return &c, nil
}

// RecordConsent persists tenant KYC consent and logs an audit record.
func (r *KYCRepo) RecordConsent(ctx context.Context, c *domain.KYCConsent, actor string) error {
	now := time.Now().UTC()
	if c.ConsentGivenAt.IsZero() {
		c.ConsentGivenAt = now
	}

	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO kyc_consent (
				tenant_id, purpose, consent_version, consent_text, consent_text_hash,
				consent_given_at, ip_address, user_agent
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			RETURNING id
		`, c.TenantID, c.Purpose, c.ConsentVersion, c.ConsentText, c.ConsentTextHash,
			c.ConsentGivenAt, c.IPAddress, c.UserAgent).Scan(&c.ID)
		if err != nil {
			return fmt.Errorf("kyc: insert consent: %w", err)
		}

		detail := fmt.Sprintf("purpose=%s version=%s", c.Purpose, c.ConsentVersion)
		if err := r.appendAuditLogTx(ctx, tx, c.TenantID, actor, "consent_given", detail, now); err != nil {
			return fmt.Errorf("kyc: append consent audit log: %w", err)
		}

		return nil
	})
}

// GetActiveConsentByTenant fetches the most recent unrevoked consent for a tenant.
func (r *KYCRepo) GetActiveConsentByTenant(ctx context.Context, tenantID uuid.UUID) (*domain.KYCConsent, error) {
	return scanKYCConsent(r.db.QueryRow(ctx, `
		SELECT `+kycConsentCols+`
		FROM kyc_consent
		WHERE tenant_id = $1 AND revoked_at IS NULL
		ORDER BY consent_given_at DESC
		LIMIT 1
	`, tenantID))
}

// ============================================================================
// LOCK HIERARCHY INVARIANT:
// To prevent deadlocks (SQLSTATE 40P01) across concurrent transactions touching
// both `tenants` and `kyc_verification`, ALL transactions must acquire row locks
// in strict top-down order:
//   1. tenants (SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE)
//   2. kyc_verification (SELECT ... FROM kyc_verification WHERE ... FOR UPDATE)
// NEVER acquire a row lock on `kyc_verification` and subsequently lock or update
// `tenants`!
// ============================================================================

// RevokeConsent implements DPDP Rule 8 data erasure:
// Marks consent revoked, nulls out masked_uid and identity_hash on verification records,
// clears tenant profile Aadhaar reference, and records an unbroken audit trail.
func (r *KYCRepo) RevokeConsent(ctx context.Context, tenantID uuid.UUID, actor string) error {
	now := time.Now().UTC()

	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		// Enforce lock hierarchy: Step 1 = acquire exclusive row lock on tenant
		var exists int
		err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("kyc: tenant %s not found", tenantID)
			}
			return fmt.Errorf("kyc: lock tenant: %w", err)
		}

		// 1. Mark consent revoked
		_, err = tx.Exec(ctx, `
			UPDATE kyc_consent
			SET revoked_at = $2
			WHERE tenant_id = $1 AND revoked_at IS NULL
		`, tenantID, now)
		if err != nil {
			return fmt.Errorf("kyc: revoke consent records: %w", err)
		}

		// 2. Erase PII from verification table while retaining skeleton for compliance
		_, err = tx.Exec(ctx, `
			UPDATE kyc_verification
			SET status = 'revoked',
				masked_uid = NULL,
				identity_hash = NULL,
				attested_photo_bytes = NULL,
				photo_stored = FALSE,
				document_bytes = NULL,
				document_content_type = NULL,
				document_url = NULL,
				ocr_data = NULL,
				updated_at = $2
			WHERE tenant_id = $1
		`, tenantID, now)
		if err != nil {
			return fmt.Errorf("kyc: revoke verification records: %w", err)
		}

		// 2b. Remove temporary candidate identity hashes on DPDP consent revocation
		_, err = tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE tenant_id = $1`, tenantID)
		if err != nil {
			return fmt.Errorf("kyc: delete candidate hashes on consent revocation: %w", err)
		}

		// 3. Clear tenant profile Aadhaar last 4 and any minor/guardian PII
		_, err = tx.Exec(ctx, `
			UPDATE tenants
			SET aadhaar_last4 = NULL,
			    guardian_name = NULL,
			    guardian_phone = NULL,
			    guardian_relation = NULL,
			    guardian_kyc_reference_id = NULL,
			    guardian_consent_verified_at = NULL,
			    updated_at = $2
			WHERE id = $1
		`, tenantID, now)
		if err != nil {
			return fmt.Errorf("kyc: clear tenant pii fields: %w", err)
		}

		// 3b. Reconcile any outstanding webhook inbox items for this tenant's verifications
		// so queued callbacks cannot re-process after DPDP consent revocation.
		_, err = tx.Exec(ctx, `
			UPDATE kyc_webhook_inbox
			SET processing_status = 'processed',
				processed_at = $2,
				error_message = 'consent_revoked',
				claim_token = NULL,
				lease_expires_at = NULL
			WHERE processing_status IN ('received', 'pending', 'processing', 'failed')
			  AND (
				verification_id IN (SELECT vendor_reference_id FROM kyc_verification WHERE tenant_id = $1 AND vendor_reference_id <> '')
				OR reference_id IN (SELECT cf_reference_id FROM kyc_verification WHERE tenant_id = $1 AND cf_reference_id IS NOT NULL)
			  )
		`, tenantID, now)
		if err != nil {
			return fmt.Errorf("kyc: reconcile inbox on consent revocation: %w", err)
		}

		// 4. Audit trail entry
		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "consent_revoked", "consent revoked and PII scrubbed", now); err != nil {
			return fmt.Errorf("kyc: append revoke audit log: %w", err)
		}

		return nil
	})
}

// InitiateVerificationTx locks the tenant row, verifies that no active verification is in progress,
// and inserts a new pending verification record while maintaining unbroken audit hash chains.
// If an active verification (pending, request_unknown, pending_manual_review) already exists,
// it returns domain.ErrVerificationInProgress. It NEVER supersedes an in-flight verification.
func (r *KYCRepo) InitiateVerificationTx(
	ctx context.Context,
	tenantID, consentID uuid.UUID,
	method domain.KYCMethod,
	vendorName, vendorRefID, actor string,
) (*domain.KYCVerification, error) {
	now := time.Now().UTC()
	var newVerification *domain.KYCVerification

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		// 1. Acquire row lock on tenant to serialize attempts and prevent race conditions
		var exists int
		err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("kyc: tenant %s not found", tenantID)
			}
			return fmt.Errorf("kyc: lock tenant: %w", err)
		}

		// 1b. Validate and lock active consent inside the transaction: must belong to tenant and not be revoked
		var consentExists int
		err = tx.QueryRow(ctx, `
			SELECT 1 FROM kyc_consent 
			WHERE id = $1 AND tenant_id = $2 AND revoked_at IS NULL
			FOR UPDATE
		`, consentID, tenantID).Scan(&consentExists)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrConsentRevoked
			}
			return fmt.Errorf("kyc: lock active consent: %w", err)
		}

		// 2. Check for active (pending, request_unknown, pending_manual_review, or verified) verification
		existing, err := r.scanKYCVerification(tx.QueryRow(ctx, `
			SELECT `+kycVerificationCols+`
			FROM kyc_verification
			WHERE tenant_id = $1 AND status IN ('pending', 'request_unknown', 'verified', 'pending_manual_review')
			FOR UPDATE
		`, tenantID))
		if err != nil && !errors.Is(err, domain.ErrVerificationNotFound) {
			return fmt.Errorf("kyc: query existing verification: %w", err)
		}

		if existing != nil {
			switch existing.Status {
			case domain.KYCStatusVerified:
				// Check if verified record has expired
				if existing.ExpiresAt != nil && !now.Before(*existing.ExpiresAt) {
					// Record has expired; transition to 'expired', clear active tenant profile last4, and audit
					_, err = tx.Exec(ctx, `
						UPDATE kyc_verification
						SET status = 'expired',
							document_bytes = NULL,
							attested_photo_bytes = NULL,
							photo_stored = FALSE,
							updated_at = $2
						WHERE id = $1
					`, existing.ID, now)
					if err != nil {
						return fmt.Errorf("kyc: mark expired verification: %w", err)
					}

					_, err = tx.Exec(ctx, `
						UPDATE tenants
						SET aadhaar_last4 = NULL, updated_at = $2
						WHERE id = $1
					`, tenantID, now)
					if err != nil {
						return fmt.Errorf("kyc: clear lapsed tenant aadhaar_last4: %w", err)
					}

					if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "verification_expired", "lapsed verification marked expired and profile cleared", now); err != nil {
						return fmt.Errorf("kyc: append expired audit log: %w", err)
					}
				} else {
					return domain.ErrAlreadyVerified
				}
			case domain.KYCStatusPending, domain.KYCStatusPendingManualReview, domain.KYCStatusRequestUnknown:
				return domain.ErrVerificationInProgress
			}
		}

		// 3. Insert new pending verification record
		newVerification, err = r.scanKYCVerification(tx.QueryRow(ctx, `
			INSERT INTO kyc_verification (
				tenant_id, consent_id, vendor_name, vendor_reference_id,
				method, status, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 'pending', $6, $6)
			RETURNING `+kycVerificationCols+`
		`, tenantID, consentID, vendorName, vendorRefID, method, now))
		if err != nil {
			return fmt.Errorf("kyc: insert pending verification: %w", err)
		}

		// 4. Append verification_initiated audit record
		detail := fmt.Sprintf("method=%s vendor_ref=%s", method, vendorRefID)
		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "verification_initiated", detail, now); err != nil {
			return fmt.Errorf("kyc: append initiated audit log: %w", err)
		}

		return nil
	})

	if err != nil {
		return nil, err
	}
	return newVerification, nil
}

// assertLeaseFencedTx validates that the tenant lease row exists, is locked FOR UPDATE,
// is owned by leaseToken, and has not passed its canonical expires_at timestamp.
func (r *KYCRepo) assertLeaseFencedTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, now time.Time, leaseToken ...uuid.UUID) error {
	if len(leaseToken) == 0 || leaseToken[0] == uuid.Nil {
		return nil
	}
	var activeToken uuid.UUID
	var expiresAt time.Time
	err := tx.QueryRow(ctx, `
		SELECT lease_token, expires_at
		FROM kyc_in_flight_lock
		WHERE tenant_id = $1
		FOR UPDATE
	`, tenantID).Scan(&activeToken, &expiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("kyc: lease expired or lost for tenant %s (fencing abort)", tenantID)
		}
		return fmt.Errorf("kyc: verify lease lock: %w", err)
	}
	if activeToken != leaseToken[0] {
		return fmt.Errorf("kyc: stale lease token for tenant %s (expected %s, found %s): fencing abort", tenantID, leaseToken[0], activeToken)
	}
	if now.After(expiresAt) {
		return fmt.Errorf("kyc: lease expired at %s for tenant %s: fencing abort", expiresAt.Format(time.RFC3339), tenantID)
	}
	return nil
}

// CompleteVerificationTx marks a pending verification as verified, populates PII hashes,
// updates tenant profile with masked UID, and logs completion in the audit ledger.
func (r *KYCRepo) CompleteVerificationTx(
	ctx context.Context,
	verificationID uuid.UUID,
	maskedUID, identityHash string,
	isDedupable bool,
	hashKeyVersion int16,
	qrStatus *string,
	nameMismatch bool,
	attestedPhotoBytes []byte,
	verifiedAt, expiresAt time.Time,
	majorityDate *time.Time,
	actor string,
	leaseToken ...uuid.UUID,
) (*domain.KYCVerification, error) {
	now := time.Now().UTC()
	var updated *domain.KYCVerification

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		// 1. Lookup tenant_id first to acquire locks in consistent hierarchical order
		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		// 2. Acquire row lock on tenant FIRST (enforces global lock hierarchy: tenants -> kyc_in_flight_lock -> kyc_verification)
		var exists int
		err = tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists)
		if err != nil {
			return fmt.Errorf("kyc: lock tenant: %w", err)
		}

		// 3. Validate lease fencing under row lock if a leaseToken is supplied
		if err := r.assertLeaseFencedTx(ctx, tx, tenantID, now, leaseToken...); err != nil {
			return err
		}

		// 4. Now acquire row lock on kyc_verification
		existing, err := r.scanKYCVerification(tx.QueryRow(ctx, `
			SELECT `+kycVerificationCols+`
			FROM kyc_verification
			WHERE id = $1
			FOR UPDATE
		`, verificationID))
		if err != nil {
			return fmt.Errorf("kyc: query verification to complete: %w", err)
		}

		if existing.Status != domain.KYCStatusPending && existing.Status != domain.KYCStatusRequestUnknown {
			return fmt.Errorf("%w: verification %s has status %s", domain.ErrVerificationNotPending, verificationID, existing.Status)
		}

		// Check for identity hash collision (flag-don't-block dedup check)
		var collidingTenantIDs []uuid.UUID
		if isDedupable && identityHash != "" {
			rows, err := tx.Query(ctx, `
				SELECT tenant_id FROM kyc_verification
				WHERE identity_hash = $1
				  AND hash_key_version = $2
				  AND status = 'verified'
				  AND is_dedupable = TRUE
				  AND tenant_id != $3
			`, identityHash, hashKeyVersion, existing.TenantID)
			if err != nil {
				return fmt.Errorf("kyc: check duplicate collision: %w", err)
			}
			defer rows.Close()

			for rows.Next() {
				var tid uuid.UUID
				if err := rows.Scan(&tid); err != nil {
					return fmt.Errorf("kyc: scan colliding tenant: %w", err)
				}
				collidingTenantIDs = append(collidingTenantIDs, tid)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("kyc: iterate colliding tenants: %w", err)
			}
		}
		duplicateDetected := len(collidingTenantIDs) > 0

		photoStored := len(attestedPhotoBytes) > 0
		encPhotoBytes, err := r.encryptBytes(attestedPhotoBytes)
		if err != nil {
			return fmt.Errorf("kyc: encrypt attested photo: %w", err)
		}
		var expiresAtParam any
		if !expiresAt.IsZero() {
			expiresAtParam = expiresAt
		}
		updated, err = r.scanKYCVerification(tx.QueryRow(ctx, `
			UPDATE kyc_verification
			SET status = 'verified',
				masked_uid = $2,
				identity_hash = $3,
				is_dedupable = $4,
				duplicate_detected = $5,
				hash_key_version = $6,
				qr_status = $7,
				name_mismatch = $8,
				verified_legal_name = COALESCE(verified_legal_name, CASE WHEN NOT $8 THEN NULLIF(BTRIM((SELECT name FROM public.tenants WHERE id = tenant_id)), '') ELSE NULL END),
				attested_photo_bytes = $9,
				photo_stored = $10,
				verified_at = $11,
				expires_at = $12,
				updated_at = $13
			WHERE id = $1 AND status IN ('pending', 'request_unknown')
			RETURNING `+kycVerificationCols+`
		`, verificationID, maskedUID, identityHash, isDedupable, duplicateDetected, hashKeyVersion, qrStatus, nameMismatch, encPhotoBytes, photoStored, verifiedAt, expiresAtParam, now))
		if err != nil {
			return fmt.Errorf("kyc: update verification to verified: %w", err)
		}

		// Update tenant profile with masked UID and majority_date if verified
		_, err = tx.Exec(ctx, `
			UPDATE tenants
			SET aadhaar_last4 = $2,
			    majority_date = COALESCE($3, majority_date),
			    updated_at = $4
			WHERE id = $1
		`, existing.TenantID, maskedUID, majorityDate, now)
		if err != nil {
			return fmt.Errorf("kyc: update tenant aadhaar_last4: %w", err)
		}

		// Symmetric collision flagging: flag both incoming and existing colliding records
		if duplicateDetected {
			// 1. Audit log for the incoming tenant
			if err := r.appendAuditLogTx(ctx, tx, existing.TenantID, actor, "duplicate_detected", fmt.Sprintf("collided_identity_hash=%s", identityHash), now); err != nil {
				return fmt.Errorf("kyc: append duplicate_detected audit log: %w", err)
			}

			// 2. Symmetric update and audit log on all colliding existing tenants
			for _, tid := range collidingTenantIDs {
				_, err = tx.Exec(ctx, `
					UPDATE kyc_verification
					SET duplicate_detected = TRUE, updated_at = $2
					WHERE tenant_id = $1 AND status = 'verified'
				`, tid, now)
				if err != nil {
					return fmt.Errorf("kyc: backfill duplicate_detected on colliding tenant %s: %w", tid, err)
				}

				if err := r.appendAuditLogTx(ctx, tx, tid, actor, "duplicate_detected", fmt.Sprintf("collided_with_incoming_tenant=%s identity_hash=%s", existing.TenantID, identityHash), now); err != nil {
					return fmt.Errorf("kyc: append duplicate_detected audit log for colliding tenant %s: %w", tid, err)
				}
			}
		}

		// Audit log name_mismatch if detected (zero demographic PII, DPDP Rule 8 compliance)
		if nameMismatch {
			if err := r.appendAuditLogTx(ctx, tx, existing.TenantID, actor, "name_mismatch", "mismatch_detected=true", now); err != nil {
				return fmt.Errorf("kyc: append name_mismatch audit log: %w", err)
			}
		}

		// Append completion audit log
		detail := fmt.Sprintf("masked_uid=%s dedupable=%t duplicate_detected=%t key_ver=%d", maskedUID, isDedupable, duplicateDetected, hashKeyVersion)
		if err := r.appendAuditLogTx(ctx, tx, existing.TenantID, actor, "verification_completed", detail, now); err != nil {
			return fmt.Errorf("kyc: append completed audit log: %w", err)
		}

		return nil
	})

	if err != nil {
		return nil, err
	}
	return updated, nil
}

// FailVerificationTx records a verification failure and logs it in the audit ledger.
func (r *KYCRepo) FailVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error {
	now := time.Now().UTC()

	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("kyc: verification %s not found", verificationID)
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		// Lock hierarchy (C3-BE-08): tenants -> kyc_in_flight_lock -> kyc_verification
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
			return fmt.Errorf("kyc: lock tenant before fail: %w", err)
		}

		if err := r.assertLeaseFencedTx(ctx, tx, tenantID, now, leaseToken...); err != nil {
			return err
		}

		tag, err := tx.Exec(ctx, `
			UPDATE kyc_verification
			SET status = 'failed', failure_reason = $2, updated_at = $3
			WHERE id = $1 AND status IN ('pending', 'request_unknown')
		`, verificationID, reason, now)
		if err != nil {
			return fmt.Errorf("kyc: update verification failure: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("kyc: pending verification %s not found", verificationID)
		}

		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "verification_failed", reason, now); err != nil {
			return fmt.Errorf("kyc: append failed audit log: %w", err)
		}

		return nil
	})
}

// MarkRequestUnknownTx transitions a pending verification to request_unknown when transport outcome is ambiguous.
func (r *KYCRepo) MarkRequestUnknownTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error {
	now := time.Now().UTC()

	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("kyc: pending verification %s not found", verificationID)
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		// Lock hierarchy (C3-BE-08): tenants -> kyc_in_flight_lock -> kyc_verification
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
			return fmt.Errorf("kyc: lock tenant before mark request_unknown: %w", err)
		}

		if err := r.assertLeaseFencedTx(ctx, tx, tenantID, now, leaseToken...); err != nil {
			return err
		}

		tag, err := tx.Exec(ctx, `
			UPDATE kyc_verification
			SET status = 'request_unknown', failure_reason = $2, updated_at = $3
			WHERE id = $1 AND status IN ('pending', 'request_unknown')
		`, verificationID, reason, now)
		if err != nil {
			return fmt.Errorf("kyc: update verification request_unknown: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("kyc: pending verification %s not found", verificationID)
		}

		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "verification_request_unknown", reason, now); err != nil {
			return fmt.Errorf("kyc: append request_unknown audit log: %w", err)
		}

		return nil
	})
}

// ExpireVerificationTx transitions an active verification to expired status with audit logging.
func (r *KYCRepo) ExpireVerificationTx(ctx context.Context, verificationID uuid.UUID, reason, actor string, leaseToken ...uuid.UUID) error {
	now := time.Now().UTC()
	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("kyc: verification %s not found", verificationID)
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		// Lock hierarchy (C3-BE-08): tenants -> kyc_in_flight_lock -> kyc_verification
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
			return fmt.Errorf("kyc: lock tenant before expire: %w", err)
		}

		if err := r.assertLeaseFencedTx(ctx, tx, tenantID, now, leaseToken...); err != nil {
			return err
		}

		tag, err := tx.Exec(ctx, `
			UPDATE kyc_verification
			SET status = 'expired', failure_reason = $2, updated_at = $3
			WHERE id = $1 AND status IN ('pending', 'request_unknown')
		`, verificationID, reason, now)
		if err != nil {
			return fmt.Errorf("kyc: expire verification: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("kyc: verification %s not found or not in pending/request_unknown", verificationID)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE verification_id = $1`, verificationID); err != nil {
			return fmt.Errorf("kyc: delete candidate hashes on expire: %w", err)
		}
		return r.appendAuditLogTx(ctx, tx, tenantID, actor, "verification_expired", reason, now)
	})
}

// ListRequestUnknownVerifications returns eligible verifications in request_unknown status,
// respecting next_attempt_at so backed-off / rate-limited rows are not polled early (C3-RETRY-02).
func (r *KYCRepo) ListRequestUnknownVerifications(ctx context.Context, limit int) ([]*domain.KYCVerification, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.db.Query(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE status = 'request_unknown'
		  AND (next_attempt_at IS NULL OR next_attempt_at <= NOW())
		ORDER BY COALESCE(next_attempt_at, created_at) ASC, created_at ASC, id ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("kyc: list request_unknown: %w", err)
	}
	defer rows.Close()

	var results []*domain.KYCVerification
	for rows.Next() {
		v, err := r.scanKYCVerification(rows)
		if err != nil {
			return nil, err
		}
		results = append(results, v)
	}
	return results, rows.Err()
}

// ListStalePendingVerifications returns eligible DigiLocker verifications stuck in pending status
// older than olderThan AND strictly within the 10-minute Cashfree DigiLocker link validity window,
// respecting next_attempt_at and ordered fairly (C3-REC-01 / C3-REC-02 / KYC-03-R1).
func (r *KYCRepo) ListStalePendingVerifications(ctx context.Context, olderThan time.Time, limit int) ([]*domain.KYCVerification, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.db.Query(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE status = 'pending'
		  AND method = 'digilocker'
		  AND created_at <= $1
		  AND created_at > NOW() - INTERVAL '10 minutes'
		  AND (next_attempt_at IS NULL OR next_attempt_at <= NOW())
		ORDER BY COALESCE(next_attempt_at, created_at) ASC, created_at ASC, id ASC
		LIMIT $2
	`, olderThan.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("kyc: list stale pending: %w", err)
	}
	defer rows.Close()

	var results []*domain.KYCVerification
	for rows.Next() {
		v, err := r.scanKYCVerification(rows)
		if err != nil {
			return nil, err
		}
		results = append(results, v)
	}
	return results, rows.Err()
}

// RecordReconcileAttemptTx persists durable retry/reconciliation scheduling metadata
// for an active verification (C3-RETRY-02 / C3-REC-02). When a lease token is provided,
// it runs inside a transaction with tenant-first locking and lease fencing (C3-BE-08 / C3-BE P3-2).
func (r *KYCRepo) RecordReconcileAttemptTx(ctx context.Context, verificationID uuid.UUID, nextAttemptAt time.Time, providerStatus, failureCode string, retryAfter *time.Time, leaseToken ...uuid.UUID) error {
	now := time.Now().UTC()
	var fc *string
	if failureCode != "" {
		fc = &failureCode
	}
	var ps *string
	if providerStatus != "" {
		ps = &providerStatus
	}
	const updateSQL = `
		UPDATE kyc_verification
		SET attempt_count = attempt_count + 1,
		    next_attempt_at = $2,
		    last_provider_status = $3,
		    last_failure_code = $4,
		    last_retry_after = $5,
		    updated_at = $6
		WHERE id = $1
		  AND status IN ('pending', 'request_unknown')
	`
	if len(leaseToken) > 0 && leaseToken[0] != uuid.Nil {
		return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
			var tenantID uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("kyc: verification %s not found", verificationID)
				}
				return fmt.Errorf("kyc: lookup verification tenant for reconcile attempt: %w", err)
			}
			// Lock hierarchy (C3-BE-08): tenants -> kyc_in_flight_lock -> kyc_verification
			if _, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
				return fmt.Errorf("kyc: lock tenant before reconcile attempt: %w", err)
			}
			if err := r.assertLeaseFencedTx(ctx, tx, tenantID, now, leaseToken...); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, updateSQL, verificationID, nextAttemptAt.UTC(), ps, fc, retryAfter, now); err != nil {
				return fmt.Errorf("kyc: record reconcile attempt: %w", err)
			}
			return nil
		})
	}
	_, err := r.db.Exec(ctx, updateSQL, verificationID, nextAttemptAt.UTC(), ps, fc, retryAfter, now)
	if err != nil {
		return fmt.Errorf("kyc: record reconcile attempt: %w", err)
	}
	return nil
}

// GetActiveVerificationByTenant retrieves any currently pending, under-review, or verified verification for a tenant.
func (r *KYCRepo) GetActiveVerificationByTenant(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, error) {
	return r.scanKYCVerification(r.db.QueryRow(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE tenant_id = $1 AND status IN ('pending', 'request_unknown', 'verified', 'pending_manual_review')
	`, tenantID))
}

// GetVerificationByVendorRefID retrieves a verification record by its unique vendor reference ID.
func (r *KYCRepo) GetVerificationByVendorRefID(ctx context.Context, vendorRefID string) (*domain.KYCVerification, error) {
	return r.scanKYCVerification(r.db.QueryRow(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE vendor_reference_id = $1
	`, vendorRefID))
}

// UpdateVendorRefIDTx updates the unique vendor_reference_id on an existing verification record.
func (r *KYCRepo) UpdateVendorRefIDTx(ctx context.Context, verificationID uuid.UUID, vendorRefID string) error {
	now := time.Now().UTC()
	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE kyc_verification
			SET vendor_reference_id = $2,
				updated_at = $3
			WHERE id = $1
		`, verificationID, vendorRefID, now)
		if err != nil {
			return fmt.Errorf("kyc: update vendor_reference_id: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrVerificationNotFound
		}
		return nil
	})
}

// GetVerificationByCFReferenceID retrieves a verification record by Cashfree's gateway reference ID.
func (r *KYCRepo) GetVerificationByCFReferenceID(ctx context.Context, cfRefID string) (*domain.KYCVerification, error) {
	cfRefID = strings.TrimSpace(cfRefID)
	if cfRefID == "" {
		return nil, domain.ErrVerificationNotFound
	}
	return r.scanKYCVerification(r.db.QueryRow(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE cf_reference_id = $1
	`, cfRefID))
}

// UpdateCFReferenceIDTx updates the unique cf_reference_id on an existing verification record.
func (r *KYCRepo) UpdateCFReferenceIDTx(ctx context.Context, verificationID uuid.UUID, cfRefID string) error {
	now := time.Now().UTC()
	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE kyc_verification
			SET cf_reference_id = $2,
				updated_at = $3
			WHERE id = $1
		`, verificationID, strings.TrimSpace(cfRefID), now)
		if err != nil {
			return fmt.Errorf("kyc: update cf_reference_id: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrVerificationNotFound
		}
		return nil
	})
}

// CheckDuplicateIdentity checks if an active, verified identity hash matches another tenant.
func (r *KYCRepo) CheckDuplicateIdentity(ctx context.Context, identityHash string, hashKeyVersion int16, excludeTenantID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM kyc_verification
			WHERE identity_hash = $1
			  AND hash_key_version = $2
			  AND status = 'verified'
			  AND is_dedupable = TRUE
			  AND tenant_id != $3
		)
	`, identityHash, hashKeyVersion, excludeTenantID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("kyc: check duplicate identity: %w", err)
	}
	return exists, nil
}

// ListAuditLogsByTenant returns the cryptographic audit trail for a tenant in sequential order.
func (r *KYCRepo) ListAuditLogsByTenant(ctx context.Context, tenantID uuid.UUID) ([]domain.KYCAuditLog, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+kycAuditCols+`
		FROM kyc_audit_log
		WHERE tenant_id = $1
		ORDER BY id ASC
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("kyc: query audit logs: %w", err)
	}
	defer rows.Close()

	var logs []domain.KYCAuditLog
	for rows.Next() {
		var l domain.KYCAuditLog
		if err := rows.Scan(&l.ID, &l.TenantID, &l.Actor, &l.Action, &l.DetailHash, &l.PrevHash, &l.CreatedAt); err != nil {
			return nil, fmt.Errorf("kyc: scan audit log: %w", err)
		}
		logs = append(logs, l)
	}
	return logs, rows.Err()
}

// ExpireStalePendingVerifications expires pending verifications past their TTL cutoff
// inside per-tenant transactions and appends one audit entry per transitioned row.
func (r *KYCRepo) ExpireStalePendingVerifications(ctx context.Context, cutoff time.Time) (int64, error) {
	return r.expireStaleVerifications(
		ctx,
		cutoff,
		string(domain.KYCStatusPending),
		"created_at",
		"expired by TTL reaper",
		"pending_verification_expired",
	)
}

// ExpireStaleManualReviews expires pending_manual_review verifications past their TTL cutoff
// (measured from updated_at when the verification entered manual review) inside per-tenant
// transactions, scrubs source PII, and appends one audit entry per transitioned row.
func (r *KYCRepo) ExpireStaleManualReviews(ctx context.Context, cutoff time.Time) (int64, error) {
	return r.expireStaleVerifications(
		ctx,
		cutoff,
		string(domain.KYCStatusPendingManualReview),
		"updated_at",
		"expired by manual review TTL reaper",
		"manual_review_expired",
	)
}

func (r *KYCRepo) expireStaleVerifications(
	ctx context.Context,
	cutoff time.Time,
	fromStatus, timeCol, failureReason, auditAction string,
) (int64, error) {
	if timeCol != "created_at" && timeCol != "updated_at" {
		return 0, fmt.Errorf("kyc: invalid expiry time column %q", timeCol)
	}
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		SELECT id, tenant_id
		FROM kyc_verification
		WHERE status = $1 AND %s <= $2
		ORDER BY tenant_id, id
	`, timeCol), fromStatus, cutoff)
	if err != nil {
		return 0, fmt.Errorf("kyc: query stale %s verifications: %w", fromStatus, err)
	}
	defer rows.Close()

	type staleItem struct {
		id       uuid.UUID
		tenantID uuid.UUID
	}
	var items []staleItem
	for rows.Next() {
		var item staleItem
		if err := rows.Scan(&item.id, &item.tenantID); err != nil {
			return 0, fmt.Errorf("kyc: scan stale %s verification: %w", fromStatus, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("kyc: iterate stale %s verifications: %w", fromStatus, err)
	}

	now := time.Now().UTC()
	var count int64
	for _, item := range items {
		err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
			var exists int
			if err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, item.tenantID).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("lock tenant %s: %w", item.tenantID, err)
			}

			tag, err := tx.Exec(ctx, `
				UPDATE kyc_verification
				SET status = 'expired',
					document_bytes = NULL,
					document_content_type = NULL,
					document_url = NULL,
					ocr_data = NULL,
					attested_photo_bytes = NULL,
					photo_stored = FALSE,
					failure_reason = $3,
					updated_at = $4
				WHERE id = $1 AND status = $2
			`, item.id, fromStatus, failureReason, now)
			if err != nil {
				return fmt.Errorf("expire verification %s: %w", item.id, err)
			}
			if tag.RowsAffected() == 0 {
				return nil
			}

			if _, err := tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE verification_id = $1`, item.id); err != nil {
				return fmt.Errorf("delete candidate hashes on expire %s: %w", item.id, err)
			}

			detail := fmt.Sprintf("verification_id=%s", item.id)
			if err := r.appendAuditLogTx(ctx, tx, item.tenantID, "system_reaper", auditAction, detail, now); err != nil {
				return fmt.Errorf("append %s audit log: %w", auditAction, err)
			}

			count++
			return nil
		})
		if err != nil {
			return count, fmt.Errorf("kyc: expire stale %s verification for tenant %s: %w", fromStatus, item.tenantID, err)
		}
	}
	return count, nil
}

// ListPendingDigiLockerForReconciliation returns in-flight DigiLocker verification sessions
// aged between minAgeCutoff (e.g. 5 minutes ago) and maxAgeCutoff (e.g. 60 minutes ago).
func (r *KYCRepo) ListPendingDigiLockerForReconciliation(ctx context.Context, minAgeCutoff, maxAgeCutoff time.Time) ([]domain.KYCVerification, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE status = 'pending'
		  AND method = 'digilocker'
		  AND created_at <= $1
		  AND created_at > $2
		ORDER BY created_at ASC
	`, minAgeCutoff, maxAgeCutoff)
	if err != nil {
		return nil, fmt.Errorf("kyc: list pending digilocker for reconciliation: %w", err)
	}
	defer rows.Close()

	var list []domain.KYCVerification
	for rows.Next() {
		v, err := r.scanKYCVerification(rows)
		if err != nil {
			return nil, fmt.Errorf("kyc: scan pending digilocker: %w", err)
		}
		list = append(list, *v)
	}
	return list, rows.Err()
}

// ExpireConsentWindowPendingDigiLocker transitions pending DigiLocker sessions older than the
// configured consent window (10 minutes by default; see jobs.DigiLockerConsentWindow) to failed
// with reason 'consent_window_expired'.
func (r *KYCRepo) ExpireConsentWindowPendingDigiLocker(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE kyc_verification
		SET status = 'failed',
			failure_reason = 'consent_window_expired',
			masked_uid = NULL,
			identity_hash = NULL,
			attested_photo_bytes = NULL,
			photo_stored = FALSE,
			document_bytes = NULL,
			document_content_type = NULL,
			document_url = NULL,
			ocr_data = NULL,
			updated_at = NOW()
		WHERE status = 'pending'
		  AND method = 'digilocker'
		  AND created_at <= $1
	`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("kyc: expire consent window pending digilocker: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ClaimDigiLockerDocFetchTx atomically transitions a pending DigiLocker verification
// from 'not_started' to 'in_flight'. It must run in its own committed statement BEFORE
// issuing any Cashfree document retrieval HTTP request.
//
// Returns (true, nil) exclusively to the single caller that won the claim.
// Invariant: No transition returns to 'not_started' after a claim succeeds.
func (r *KYCRepo) ClaimDigiLockerDocFetchTx(ctx context.Context, verificationID, claimID uuid.UUID) (bool, error) {
	var claimedID uuid.UUID
	err := r.pool.QueryRow(ctx, `
		UPDATE kyc_verification
		SET digilocker_doc_fetch_status = 'in_flight',
		    digilocker_doc_fetch_claim_id = $2,
		    digilocker_doc_fetch_claimed_at = NOW(),
		    updated_at = NOW()
		WHERE id = $1
		  AND method = 'digilocker'
		  AND status = 'pending'
		  AND digilocker_doc_fetch_status = 'not_started'
		  AND created_at > NOW() - INTERVAL '10 minutes'
		RETURNING id
	`, verificationID, claimID).Scan(&claimedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("kyc: claim digilocker doc fetch: %w", err)
	}
	return true, nil
}

// CompleteDigiLockerDocFetchTx records the outcome of the single claimed DigiLocker
// document retrieval attempt. Only the claim owner (matching claimID) may finalize it.
// For awaiting_provider (HTTP 202), failed, and outcome_unknown, the claim stays consumed
// so no subsequent retry can trigger a second billed document request.
func (r *KYCRepo) CompleteDigiLockerDocFetchTx(ctx context.Context, verificationID, claimID uuid.UUID, status domain.DigiLockerDocFetchStatus, failureCode string) error {
	var codeArg *string
	if strings.TrimSpace(failureCode) != "" {
		c := strings.TrimSpace(failureCode)
		codeArg = &c
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE kyc_verification
		SET digilocker_doc_fetch_status = $3,
		    digilocker_doc_fetch_completed_at = NOW(),
		    digilocker_doc_fetch_failure_code = $4,
		    updated_at = NOW()
		WHERE id = $1
		  AND digilocker_doc_fetch_claim_id = $2
		  AND digilocker_doc_fetch_status = 'in_flight'
	`, verificationID, claimID, string(status), codeArg)
	if err != nil {
		return fmt.Errorf("kyc: complete digilocker doc fetch: %w", err)
	}
	return nil
}

// MarkStaleDigiLockerDocFetchUnknown transitions in_flight document fetch claims older
// than cutoff to 'outcome_unknown' without ever resetting them back to 'not_started'.
func (r *KYCRepo) MarkStaleDigiLockerDocFetchUnknown(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE kyc_verification
		SET digilocker_doc_fetch_status = 'outcome_unknown',
		    digilocker_doc_fetch_completed_at = NOW(),
		    digilocker_doc_fetch_failure_code = 'stale_claim_timeout',
		    updated_at = NOW()
		WHERE method = 'digilocker'
		  AND digilocker_doc_fetch_status = 'in_flight'
		  AND digilocker_doc_fetch_claimed_at <= $1
	`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("kyc: mark stale digilocker doc fetch unknown: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ExpireLapsedVerifications transitions verified records that have passed their expires_at date
// to 'expired' and atomically nulls out tenants.aadhaar_last4 to prevent stale PII display.
// Strictly enforces the global lock hierarchy (tenants -> kyc_verification) per tenant.
func (r *KYCRepo) ExpireLapsedVerifications(ctx context.Context, now time.Time) (int64, error) {
	// 1. Snapshot query without holding row locks
	rows, err := r.pool.Query(ctx, `
		SELECT id, tenant_id
		FROM kyc_verification
		WHERE status = 'verified' AND expires_at IS NOT NULL AND expires_at <= $1
		ORDER BY tenant_id
	`, now)
	if err != nil {
		return 0, fmt.Errorf("query lapsed verifications: %w", err)
	}
	defer rows.Close()

	type lapsedItem struct {
		id       uuid.UUID
		tenantID uuid.UUID
	}
	var items []lapsedItem
	for rows.Next() {
		var item lapsedItem
		if err := rows.Scan(&item.id, &item.tenantID); err != nil {
			return 0, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var count int64
	for _, item := range items {
		err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
			// Step 1: Enforce lock hierarchy - lock tenant first
			var exists int
			err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, item.tenantID).Scan(&exists)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil // tenant deleted concurrently, skip
				}
				return fmt.Errorf("lock tenant %s: %w", item.tenantID, err)
			}

			// Step 2: Lock and update kyc_verification
			tag, err := tx.Exec(ctx, `
				UPDATE kyc_verification
				SET status = 'expired',
					document_bytes = NULL,
					document_content_type = NULL,
					document_url = NULL,
					ocr_data = NULL,
					attested_photo_bytes = NULL,
					photo_stored = FALSE,
					failure_reason = 'validity period lapsed',
					updated_at = $2
				WHERE id = $1 AND status = 'verified'
			`, item.id, now)
			if err != nil {
				return fmt.Errorf("expire verification %s: %w", item.id, err)
			}
			if tag.RowsAffected() == 0 {
				return nil // already updated or superseded concurrently
			}

			// Step 3: Clear tenant aadhaar_last4 (tenant lock held)
			_, err = tx.Exec(ctx, `
				UPDATE tenants
				SET aadhaar_last4 = NULL, updated_at = $2
				WHERE id = $1
			`, item.tenantID, now)
			if err != nil {
				return fmt.Errorf("clear tenant %s aadhaar_last4: %w", item.tenantID, err)
			}

			// Step 4: Append audit log
			if err := r.appendAuditLogTx(ctx, tx, item.tenantID, "system_reaper", "verification_expired", "lapsed validity period", now); err != nil {
				return fmt.Errorf("append expired audit log: %w", err)
			}

			count++
			return nil
		})
		if err != nil {
			return count, fmt.Errorf("kyc: expire lapsed verification for tenant %s: %w", item.tenantID, err)
		}
	}
	return count, nil
}

// appendAuditLogTx queries the most recent audit entry for the tenant strictly ordered by id DESC
// (guaranteeing monotonic ordering within the same transaction regardless of clock timestamp resolution),
// calculates the SHA-256 chained hash, and inserts the audit record.
// Any error returned MUST cause the caller to abort the transaction.
func (r *KYCRepo) appendAuditLogTx(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, actor, action, detail string, now time.Time) error {
	var prevHash *string
	// STRICT ORDER BY id DESC: Multiple audit records in the same transaction share the exact same timestamp.
	// BIGSERIAL id is the only monotonically increasing sequence guaranteed within a transaction.
	err := tx.QueryRow(ctx, `
		SELECT detail_hash
		FROM kyc_audit_log
		WHERE tenant_id = $1
		ORDER BY id DESC
		LIMIT 1
	`, tenantID).Scan(&prevHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("fetch prev audit hash: %w", err)
	}

	prevHashVal := ""
	if prevHash != nil {
		prevHashVal = *prevHash
	}

	entryHash := domain.ComputeAuditHash(prevHashVal, tenantID, actor, action, detail, now)

	var pHash *string
	if prevHashVal != "" {
		pHash = &prevHashVal
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO kyc_audit_log (tenant_id, actor, action, detail_hash, prev_hash, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, tenantID, actor, action, entryHash, pHash, now)
	if err != nil {
		return fmt.Errorf("insert audit log: %w", err)
	}

	return nil
}

// GetLatestVerificationByTenant returns the most recent kyc_verification for a
// tenant regardless of status — used by the owner view which needs to surface
// even failed/revoked/expired records.
func (r *KYCRepo) GetLatestVerificationByTenant(ctx context.Context, tenantID uuid.UUID) (*domain.KYCVerification, error) {
	return r.scanKYCVerification(r.db.QueryRow(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE tenant_id = $1
		ORDER BY created_at DESC
		LIMIT 1
	`, tenantID))
}

// ClearDuplicateFlag clears the duplicate_detected flag on a tenant's currently
// verified verification record and appends an audited reason to the hash chain.
// This is the only legitimate way for an owner to dismiss a false positive.
func (r *KYCRepo) ClearDuplicateFlag(ctx context.Context, verificationID uuid.UUID, actor, reason string) error {
	now := time.Now().UTC()

	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		// Lock hierarchy (C3-BE-08): tenants -> kyc_verification
		var tenantID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: no flagged verification found for id %s", domain.ErrVerificationNotFound, verificationID)
			}
			return fmt.Errorf("kyc: lookup verification tenant for clear duplicate flag: %w", err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
			return fmt.Errorf("kyc: lock tenant before clear duplicate flag: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE kyc_verification
			SET duplicate_detected = FALSE, updated_at = $2
			WHERE id = $1 AND duplicate_detected = TRUE
		`, verificationID, now)
		if err != nil {
			return fmt.Errorf("kyc: clear duplicate flag: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: no flagged verification found for id %s", domain.ErrVerificationNotFound, verificationID)
		}

		detail := fmt.Sprintf("duplicate_cleared reason=%s", reason)
		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "duplicate_cleared", detail, now); err != nil {
			return fmt.Errorf("kyc: append duplicate_cleared audit log: %w", err)
		}

		return nil
	})
}

// TryAcquireInFlightLock attempts to acquire a short-lived atomic lease for in-flight KYC verification.
// Returns true if acquired, false if a non-expired lease already exists.
func (r *KYCRepo) TryAcquireInFlightLock(ctx context.Context, tenantID uuid.UUID, ttl time.Duration) (bool, error) {
	return r.TryAcquireInFlightLockWithToken(ctx, tenantID, uuid.New(), ttl)
}

// TryAcquireInFlightLockWithToken acquires a leased lock with a specific fencing token.
func (r *KYCRepo) TryAcquireInFlightLockWithToken(ctx context.Context, tenantID, leaseToken uuid.UUID, ttl time.Duration) (bool, error) {
	now := time.Now().UTC()
	expiresAt := now.Add(ttl)
	tag, err := r.db.Exec(ctx, `
		INSERT INTO kyc_in_flight_lock (tenant_id, lease_token, locked_at, expires_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id)
		DO UPDATE SET lease_token = EXCLUDED.lease_token, locked_at = EXCLUDED.locked_at, expires_at = EXCLUDED.expires_at
		WHERE kyc_in_flight_lock.expires_at <= $3
	`, tenantID, leaseToken, now, expiresAt)
	if err != nil {
		return false, fmt.Errorf("kyc: acquire in-flight lock: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ReleaseInFlightLock removes the in-flight lease for a tenant.
func (r *KYCRepo) ReleaseInFlightLock(ctx context.Context, tenantID uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		DELETE FROM kyc_in_flight_lock WHERE tenant_id = $1
	`, tenantID)
	if err != nil {
		return fmt.Errorf("kyc: release in-flight lock: %w", err)
	}
	return nil
}

// ReleaseInFlightLockWithToken removes the in-flight lease only if owned by leaseToken.
func (r *KYCRepo) ReleaseInFlightLockWithToken(ctx context.Context, tenantID, leaseToken uuid.UUID) error {
	_, err := r.db.Exec(ctx, `
		DELETE FROM kyc_in_flight_lock WHERE tenant_id = $1 AND lease_token = $2
	`, tenantID, leaseToken)
	if err != nil {
		return fmt.Errorf("kyc: release in-flight lock with token: %w", err)
	}
	return nil
}

// GetTenantName retrieves the tenant's submitted name from the tenants table.
func (r *KYCRepo) GetTenantName(ctx context.Context, tenantID uuid.UUID) (string, error) {
	var name string
	err := r.db.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1`, tenantID).Scan(&name)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("kyc: tenant %s not found", tenantID)
		}
		return "", fmt.Errorf("kyc: get tenant name: %w", err)
	}
	return name, nil
}

// GetAttestedPhoto fetches the verified government/vendor-attested Aadhaar photo crop.
func (r *KYCRepo) GetAttestedPhoto(ctx context.Context, tenantID uuid.UUID) ([]byte, error) {
	var photoBytes []byte
	err := r.db.QueryRow(ctx, `
		SELECT attested_photo_bytes
		FROM kyc_verification
		WHERE tenant_id = $1 AND status = 'verified' AND photo_stored = TRUE
		ORDER BY verified_at DESC NULLS LAST, created_at DESC
		LIMIT 1
	`, tenantID).Scan(&photoBytes)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("kyc: get attested photo: %w", err)
	}
	if len(photoBytes) > 0 {
		decPhotoBytes, err := r.decryptBytes(photoBytes)
		if err != nil {
			return nil, fmt.Errorf("kyc: decrypt attested photo: %w", err)
		}
		return decPhotoBytes, nil
	}
	return photoBytes, nil
}

// SubmitManualReviewTx marks a pending verification as pending_manual_review with OCR data and document URL.
func (r *KYCRepo) SubmitManualReviewTx(
	ctx context.Context,
	verificationID uuid.UUID,
	maskedUID, identityHash string,
	ocrData, documentURL string,
	documentBytes []byte,
	documentContentType string,
	actor string,
	documentType string,
	leaseToken ...uuid.UUID,
) (*domain.KYCVerification, error) {
	return r.SubmitManualReviewWithCandidatesTx(
		ctx, verificationID, maskedUID, identityHash, 1, nil,
		ocrData, documentURL, documentBytes, documentContentType, actor, documentType, leaseToken...,
	)
}

// SubmitManualReviewWithCandidatesTx persists pending_manual_review metadata, active hash_key_version,
// and precomputed versioned identity hash candidates atomically in a single transaction.
func (r *KYCRepo) SubmitManualReviewWithCandidatesTx(
	ctx context.Context,
	verificationID uuid.UUID,
	maskedUID, identityHash string,
	hashKeyVersion int16,
	candidates []domain.IdentityHashCandidate,
	ocrData, documentURL string,
	documentBytes []byte,
	documentContentType string,
	actor string,
	documentType string,
	leaseToken ...uuid.UUID,
) (*domain.KYCVerification, error) {
	return r.submitManualReviewWithCandidatesInner(
		ctx, verificationID, nil,
		maskedUID, identityHash, hashKeyVersion, candidates,
		ocrData, documentURL, documentBytes, documentContentType,
		actor, documentType, leaseToken...,
	)
}

// SubmitManualReviewAndMarkFetchedTx atomically persists encrypted DigiLocker evidence,
// versioned identity hash candidates, manual-review status, audit log, AND marks
// digilocker_doc_fetch_status = 'fetched' in a single PostgreSQL transaction (KYC-02-R1).
// Fails and rolls back if the row is not currently 'in_flight' with the matching claimID.
func (r *KYCRepo) SubmitManualReviewAndMarkFetchedTx(
	ctx context.Context,
	verificationID uuid.UUID,
	claimID uuid.UUID,
	maskedUID, identityHash string,
	hashKeyVersion int16,
	candidates []domain.IdentityHashCandidate,
	ocrData string,
	documentBytes []byte,
	documentContentType string,
	actor string,
) (*domain.KYCVerification, error) {
	return r.submitManualReviewWithCandidatesInner(
		ctx, verificationID, &claimID,
		maskedUID, identityHash, hashKeyVersion, candidates,
		ocrData, "", documentBytes, documentContentType,
		actor, "aadhaar",
	)
}

func (r *KYCRepo) submitManualReviewWithCandidatesInner(
	ctx context.Context,
	verificationID uuid.UUID,
	claimID *uuid.UUID,
	maskedUID, identityHash string,
	hashKeyVersion int16,
	candidates []domain.IdentityHashCandidate,
	ocrData, documentURL string,
	documentBytes []byte,
	documentContentType string,
	actor string,
	documentType string,
	leaseToken ...uuid.UUID,
) (*domain.KYCVerification, error) {
	now := time.Now().UTC()
	var updated *domain.KYCVerification
	if hashKeyVersion <= 0 {
		hashKeyVersion = 1
	}

	docTypeVal := string(domain.NormalizeDocumentType(documentType))
	if docTypeVal == "" {
		docTypeVal = "aadhaar"
	}

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		var exists int
		err = tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists)
		if err != nil {
			return fmt.Errorf("kyc: lock tenant: %w", err)
		}

		if err := r.assertLeaseFencedTx(ctx, tx, tenantID, now, leaseToken...); err != nil {
			return err
		}

		encDocBytes, err := r.encryptBytes(documentBytes)
		if err != nil {
			return fmt.Errorf("kyc: encrypt document bytes: %w", err)
		}

		ocrToStore := ocrData
		if ocrData != "" && (len(r.cryptoKey) == 32 || r.keyRing != nil) {
			encOCR, err := r.encryptBytes([]byte(ocrData))
			if err != nil {
				return fmt.Errorf("kyc: encrypt ocr data: %w", err)
			}
			encJSON, err := json.Marshal(map[string]any{
				"encrypted":  true,
				"ciphertext": base64.StdEncoding.EncodeToString(encOCR),
			})
			if err != nil {
				return fmt.Errorf("kyc: marshal encrypted ocr data: %w", err)
			}
			ocrToStore = string(encJSON)
		}

		isDedupable := true
		if maskedUID == "XXXX" || identityHash == "" {
			isDedupable = false
		}

		nameMismatch := false
		if ocrData != "" {
			var parsedOCR struct {
				NameMismatch bool `json:"name_mismatch"`
			}
			if jErr := json.Unmarshal([]byte(ocrData), &parsedOCR); jErr == nil {
				nameMismatch = parsedOCR.NameMismatch
			}
		}

		// kyc_verification.masked_uid is CHAR(4). Normalize longer provider values
		// (e.g. Cashfree DigiLocker "xxxxxxxx5647") to the trailing 4 characters so
		// PostgreSQL never rejects the transaction with SQLSTATE 22001.
		dbMaskedUID := strings.TrimSpace(maskedUID)
		if len(dbMaskedUID) > 4 {
			dbMaskedUID = dbMaskedUID[len(dbMaskedUID)-4:]
		}

		if claimID != nil {
			updated, err = r.scanKYCVerification(tx.QueryRow(ctx, `
				UPDATE kyc_verification
				SET status = 'pending_manual_review',
					masked_uid = $2,
					identity_hash = $3,
					hash_key_version = $12,
					ocr_data = $4::jsonb,
					document_url = $5,
					document_bytes = $6,
					document_content_type = $7,
					is_dedupable = $8,
					document_type = $9,
					name_mismatch = $11,
					updated_at = $10,
					digilocker_doc_fetch_status = 'fetched',
					digilocker_doc_fetch_completed_at = $10,
					digilocker_doc_fetch_failure_code = NULL
				WHERE id = $1
				  AND status IN ('pending', 'request_unknown')
				  AND method = 'digilocker'
				  AND digilocker_doc_fetch_status = 'in_flight'
				  AND digilocker_doc_fetch_claim_id = $13
				RETURNING `+kycVerificationCols+`
			`, verificationID, dbMaskedUID, identityHash, ocrToStore, documentURL, encDocBytes, documentContentType, isDedupable, docTypeVal, now, nameMismatch, hashKeyVersion, *claimID))
		} else {
			updated, err = r.scanKYCVerification(tx.QueryRow(ctx, `
				UPDATE kyc_verification
				SET status = 'pending_manual_review',
					masked_uid = $2,
					identity_hash = $3,
					hash_key_version = $12,
					ocr_data = $4::jsonb,
					document_url = $5,
					document_bytes = $6,
					document_content_type = $7,
					is_dedupable = $8,
					document_type = $9,
					name_mismatch = $11,
					updated_at = $10
				WHERE id = $1 AND status IN ('pending', 'request_unknown')
				RETURNING `+kycVerificationCols+`
			`, verificationID, dbMaskedUID, identityHash, ocrToStore, documentURL, encDocBytes, documentContentType, isDedupable, docTypeVal, now, nameMismatch, hashKeyVersion))
		}
		if err != nil {
			if claimID != nil && (errors.Is(err, pgx.ErrNoRows) || errors.Is(err, domain.ErrVerificationNotFound)) {
				return errors.New("kyc: digilocker doc fetch claim mismatch or no longer in_flight")
			}
			return fmt.Errorf("kyc: update verification to pending_manual_review: %w", err)
		}

		if _, err := tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE verification_id = $1`, verificationID); err != nil {
			return fmt.Errorf("kyc: clear prior candidate hashes: %w", err)
		}
		if isDedupable {
			toInsert := candidates
			if len(toInsert) == 0 && identityHash != "" {
				toInsert = []domain.IdentityHashCandidate{{HashKeyVersion: hashKeyVersion, IdentityHash: identityHash}}
			}
			for _, c := range toInsert {
				if c.HashKeyVersion <= 0 || c.IdentityHash == "" {
					continue
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO kyc_identity_hash_candidates (verification_id, tenant_id, hash_key_version, identity_hash, created_at)
					VALUES ($1, $2, $3, $4, $5)
					ON CONFLICT (verification_id, hash_key_version) DO UPDATE
					SET identity_hash = EXCLUDED.identity_hash,
					    created_at = EXCLUDED.created_at
				`, verificationID, tenantID, c.HashKeyVersion, c.IdentityHash, now); err != nil {
					return fmt.Errorf("kyc: insert candidate hash v%d: %w", c.HashKeyVersion, err)
				}
			}
		}

		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "manual_review_submitted", fmt.Sprintf("document uploaded for manual review doc_type=%s", docTypeVal), now); err != nil {
			return fmt.Errorf("kyc: append manual review audit log: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// UpdateVerificationPendingManualReviewTx marks an active verification (specifically request_unknown or pending)
// as pending_manual_review with provided metadata and audit logging.
func (r *KYCRepo) UpdateVerificationPendingManualReviewTx(
	ctx context.Context,
	verificationID uuid.UUID,
	maskedUID, identityHash, ocrToStore, documentURL string,
	encDocBytes []byte,
	documentContentType string,
	isDedupable bool,
	docType domain.DocumentType,
	actor string,
	leaseToken ...uuid.UUID,
) error {
	now := time.Now().UTC()
	docTypeVal := string(domain.NormalizeDocumentType(string(docType)))
	if docTypeVal == "" {
		docTypeVal = "aadhaar"
	}

	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		var exists int
		err = tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists)
		if err != nil {
			return fmt.Errorf("kyc: lock tenant: %w", err)
		}

		if err := r.assertLeaseFencedTx(ctx, tx, tenantID, now, leaseToken...); err != nil {
			return err
		}

		var finalEncDocBytes []byte
		if len(encDocBytes) > 0 {
			finalEncDocBytes, err = r.encryptBytes(encDocBytes)
			if err != nil {
				return fmt.Errorf("kyc: encrypt document bytes: %w", err)
			}
		}

		storedOCR := ocrToStore
		if ocrToStore != "" && (len(r.cryptoKey) == 32 || r.keyRing != nil) && !strings.Contains(ocrToStore, `"ciphertext"`) {
			encOCR, err := r.encryptBytes([]byte(ocrToStore))
			if err != nil {
				return fmt.Errorf("kyc: encrypt ocr data: %w", err)
			}
			encJSON, err := json.Marshal(map[string]any{
				"encrypted":  true,
				"ciphertext": base64.StdEncoding.EncodeToString(encOCR),
			})
			if err != nil {
				return fmt.Errorf("kyc: marshal encrypted ocr data: %w", err)
			}
			storedOCR = string(encJSON)
		}

		tag, err := tx.Exec(ctx, `
			UPDATE kyc_verification
			SET status = 'pending_manual_review',
				masked_uid = $2,
				identity_hash = $3,
				ocr_data = $4::jsonb,
				document_url = $5,
				document_bytes = COALESCE($6, document_bytes),
				document_content_type = CASE WHEN $6 IS NOT NULL THEN $7 ELSE document_content_type END,
				is_dedupable = $8,
				document_type = $9,
				updated_at = $10
			WHERE id = $1 AND status IN ('pending', 'request_unknown')
		`, verificationID, maskedUID, identityHash, storedOCR, documentURL, finalEncDocBytes, documentContentType, isDedupable, docTypeVal, now)
		if err != nil {
			return fmt.Errorf("kyc: update verification to pending_manual_review: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("kyc: verification %s not found or not in pending/request_unknown", verificationID)
		}

		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "verification_pending_manual_review", fmt.Sprintf("escalated to manual review doc_type=%s", docTypeVal), now); err != nil {
			return fmt.Errorf("kyc: append manual review audit log: %w", err)
		}
		return nil
	})
}

// RecordEvidenceAccess writes a durable hash-chained audit entry to kyc_audit_log
// whenever a reviewer accesses KYC identity documents or attested photos.
func (r *KYCRepo) RecordEvidenceAccess(ctx context.Context, tenantID, verificationID uuid.UUID, actor, accessType string) error {
	now := time.Now().UTC()
	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		resolvedTenantID := tenantID
		if resolvedTenantID == uuid.Nil && verificationID != uuid.Nil {
			if err := tx.QueryRow(ctx, `SELECT tenant_id FROM kyc_verification WHERE id = $1`, verificationID).Scan(&resolvedTenantID); err != nil {
				return fmt.Errorf("kyc: resolve tenant for evidence audit: %w", err)
			}
		}
		if resolvedTenantID == uuid.Nil {
			return errors.New("kyc: tenant_id or verification_id required for evidence access audit")
		}
		var exists int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, resolvedTenantID).Scan(&exists); err != nil {
			return fmt.Errorf("kyc: lock tenant for evidence audit: %w", err)
		}
		details := fmt.Sprintf("access_type=%s verification_id=%s", accessType, verificationID)
		return r.appendAuditLogTx(ctx, tx, resolvedTenantID, actor, "evidence_accessed", details, now)
	})
}

// GetKYCDocument fetches the uploaded document binary or fallback attested photo for a verification.
func (r *KYCRepo) GetKYCDocument(ctx context.Context, id uuid.UUID) ([]byte, string, error) {
	var docBytes []byte
	var contentType *string
	var attestedBytes []byte
	var tenantID uuid.UUID

	err := r.db.QueryRow(ctx, `
		SELECT document_bytes, document_content_type, attested_photo_bytes, tenant_id
		FROM kyc_verification
		WHERE id = $1
	`, id).Scan(&docBytes, &contentType, &attestedBytes, &tenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", domain.ErrVerificationNotFound
		}
		return nil, "", fmt.Errorf("kyc: get document: %w", err)
	}

	if len(docBytes) > 0 {
		decDocBytes, err := r.decryptBytes(docBytes)
		if err != nil {
			return nil, "", fmt.Errorf("kyc: decrypt document: %w", err)
		}
		ct := "application/octet-stream"
		if contentType != nil && *contentType != "" {
			ct = *contentType
		} else {
			ct = http.DetectContentType(decDocBytes)
		}
		return decDocBytes, ct, nil
	}

	if len(attestedBytes) > 0 {
		decAttestedBytes, err := r.decryptBytes(attestedBytes)
		if err != nil {
			return nil, "", fmt.Errorf("kyc: decrypt attested photo: %w", err)
		}
		ct := http.DetectContentType(decAttestedBytes)
		return decAttestedBytes, ct, nil
	}

	// Do not fall back to operational profile photos; KYC review requires submitted document or attested photo.
	return nil, "", nil
}

// VerifyPropertyOwnership verifies that a verification record belongs to a tenant of propertyID.
func (r *KYCRepo) VerifyPropertyOwnership(ctx context.Context, verificationID, propertyID uuid.UUID) (bool, error) {
	var exists int
	err := r.db.QueryRow(ctx, `
		SELECT 1
		FROM kyc_verification v
		JOIN tenants t ON t.id = v.tenant_id
		WHERE v.id = $1 AND t.property_id = $2
	`, verificationID, propertyID).Scan(&exists)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("kyc: check property ownership: %w", err)
	}
	return true, nil
}

// ApproveManualReviewTx promotes a pending_manual_review verification to verified.
func (r *KYCRepo) ApproveManualReviewTx(
	ctx context.Context,
	verificationID, propertyID, reviewerID uuid.UUID,
	actor string,
) (*domain.KYCVerification, error) {
	now := time.Now().UTC()
	var expiresAtParam any
	if r.verificationValidityDays > 0 {
		expiresAtParam = now.AddDate(0, 0, r.verificationValidityDays)
	}
	var updated *domain.KYCVerification

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		actorRole := "owner"
		if strings.HasPrefix(actor, "manager:") || actor == "manager" {
			actorRole = "manager"
		}
		if err := AssertCapabilityTx(ctx, tx, propertyID, reviewerID, actorRole, "kyc.documents.review"); err != nil {
			return err
		}

		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT kv.tenant_id
			FROM kyc_verification kv
			JOIN tenants t ON t.id = kv.tenant_id
			WHERE kv.id = $1 AND t.property_id = $2
		`, verificationID, propertyID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		// C3-08: Acquire transaction-scoped advisory locks on sorted normalized identity
		// keys BEFORE acquiring tenant/verification row locks so concurrent
		// cross-tenant approvals serialize duplicate screening without deadlocking.
		lockKeySet := make(map[string]struct{})
		preCandRows, err := tx.Query(ctx, `
			SELECT identity_hash, hash_key_version
			FROM kyc_identity_hash_candidates
			WHERE verification_id = $1
		`, verificationID)
		if err != nil {
			return fmt.Errorf("kyc: preload candidate hashes for advisory lock: %w", err)
		}
		for preCandRows.Next() {
			var h string
			var v int16
			if scanErr := preCandRows.Scan(&h, &v); scanErr != nil {
				preCandRows.Close()
				return fmt.Errorf("kyc: scan candidate hash for advisory lock: %w", scanErr)
			}
			if h != "" {
				lockKeySet[fmt.Sprintf("kyc:identity:%d:%s", v, h)] = struct{}{}
			}
		}
		if err := preCandRows.Err(); err != nil {
			preCandRows.Close()
			return fmt.Errorf("kyc: iterate candidate hashes for advisory lock: %w", err)
		}
		preCandRows.Close()

		if len(lockKeySet) == 0 {
			var preHash *string
			var preVer int16
			var preOCR *string
			if err := tx.QueryRow(ctx, `
				SELECT identity_hash, hash_key_version, ocr_data
				FROM kyc_verification
				WHERE id = $1
			`, verificationID).Scan(&preHash, &preVer, &preOCR); err != nil {
				return fmt.Errorf("kyc: preload identity hash for advisory lock: %w", err)
			}
			if preOCR != nil && *preOCR != "" && len(r.identitySecrets) > 0 {
				var ocrPayload struct {
					Name      string `json:"name"`
					DOB       string `json:"dob"`
					Gender    string `json:"gender"`
					MaskedUID string `json:"masked_uid"`
				}
				if err := json.Unmarshal([]byte(*preOCR), &ocrPayload); err == nil && ocrPayload.Name != "" {
					canonicalDOB, _, _ := domain.NormalizeDOB(ocrPayload.DOB)
					for ver, sec := range r.identitySecrets {
						ch := domain.ComputeIdentityHash(sec, ocrPayload.Name, canonicalDOB, ocrPayload.Gender, ocrPayload.MaskedUID)
						if ch != "" {
							lockKeySet[fmt.Sprintf("kyc:identity:%d:%s", ver, ch)] = struct{}{}
						}
					}
				}
			}
			if len(lockKeySet) == 0 && preHash != nil && *preHash != "" {
				lockKeySet[fmt.Sprintf("kyc:identity:%d:%s", preVer, *preHash)] = struct{}{}
			}
		}

		if len(lockKeySet) > 0 {
			lockKeys := make([]string, 0, len(lockKeySet))
			for k := range lockKeySet {
				lockKeys = append(lockKeys, k)
			}
			sort.Strings(lockKeys)
			for _, k := range lockKeys {
				if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, k); err != nil {
					return fmt.Errorf("kyc: acquire identity advisory lock: %w", err)
				}
			}
		}

		var exists int
		err = tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 AND property_id = $2 FOR UPDATE`, tenantID, propertyID).Scan(&exists)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lock tenant: %w", err)
		}

		existing, err := r.scanKYCVerification(tx.QueryRow(ctx, `
			SELECT `+kycVerificationCols+`
			FROM kyc_verification
			WHERE id = $1
			FOR UPDATE
		`, verificationID))
		if err != nil {
			return fmt.Errorf("kyc: query verification to approve: %w", err)
		}

		if existing.Status != domain.KYCStatusPendingManualReview {
			return fmt.Errorf("%w: verification %s is in status %s, expected pending_manual_review", domain.ErrVerificationNotPending, verificationID, existing.Status)
		}

		// Check for identity hash collision (flag-don't-block dedup check across all retained key versions).
		// Prefer precomputed kyc_identity_hash_candidates so raw identity PII is never needed at rest.
		var collidingTenantIDs []uuid.UUID
		var candidatePairs [][2]any // [][hash, version]
		candRows, err := tx.Query(ctx, `
			SELECT identity_hash, hash_key_version
			FROM kyc_identity_hash_candidates
			WHERE verification_id = $1
		`, verificationID)
		if err != nil {
			return fmt.Errorf("kyc: query candidate hashes: %w", err)
		}
		for candRows.Next() {
			var h string
			var v int16
			if scanErr := candRows.Scan(&h, &v); scanErr != nil {
				candRows.Close()
				return fmt.Errorf("kyc: scan candidate hash: %w", scanErr)
			}
			candidatePairs = append(candidatePairs, [2]any{h, v})
		}
		if err := candRows.Err(); err != nil {
			candRows.Close()
			return fmt.Errorf("kyc: iterate candidate hashes: %w", err)
		}
		candRows.Close()

		// Legacy compatibility fallback for pre-C3-01 pending_manual_review rows that still carry OCR PII.
		if len(candidatePairs) == 0 && existing.OCRData != nil && *existing.OCRData != "" && len(r.identitySecrets) > 0 {
			var ocrPayload struct {
				Name      string `json:"name"`
				DOB       string `json:"dob"`
				Gender    string `json:"gender"`
				MaskedUID string `json:"masked_uid"`
			}
			if err := json.Unmarshal([]byte(*existing.OCRData), &ocrPayload); err == nil && ocrPayload.Name != "" {
				canonicalDOB, _, _ := domain.NormalizeDOB(ocrPayload.DOB)
				for ver, sec := range r.identitySecrets {
					ch := domain.ComputeIdentityHash(sec, ocrPayload.Name, canonicalDOB, ocrPayload.Gender, ocrPayload.MaskedUID)
					candidatePairs = append(candidatePairs, [2]any{ch, ver})
				}
			}
		}
		if len(candidatePairs) == 0 && existing.IdentityHash != nil && *existing.IdentityHash != "" {
			candidatePairs = append(candidatePairs, [2]any{*existing.IdentityHash, existing.HashKeyVersion})
		}

		if existing.IsDedupable && len(candidatePairs) > 0 {
			var conds []string
			args := []any{existing.TenantID}
			argIdx := 2
			for _, pair := range candidatePairs {
				conds = append(conds, fmt.Sprintf("(identity_hash = $%d AND hash_key_version = $%d)", argIdx, argIdx+1))
				args = append(args, pair[0], pair[1])
				argIdx += 2
			}
			query := fmt.Sprintf(`
				SELECT tenant_id FROM kyc_verification
				WHERE (%s)
				  AND status = 'verified'
				  AND is_dedupable = TRUE
				  AND tenant_id != $1
			`, strings.Join(conds, " OR "))

			rows, err := tx.Query(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("kyc: check duplicate collision: %w", err)
			}
			defer rows.Close()

			for rows.Next() {
				var tid uuid.UUID
				if err := rows.Scan(&tid); err != nil {
					return fmt.Errorf("kyc: scan colliding tenant: %w", err)
				}
				collidingTenantIDs = append(collidingTenantIDs, tid)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("kyc: iterate colliding tenants: %w", err)
			}
		}
		duplicateDetected := len(collidingTenantIDs) > 0

		updated, err = r.scanKYCVerification(tx.QueryRow(ctx, `
			UPDATE kyc_verification
			SET status = 'verified',
				verified_legal_name = COALESCE(verified_legal_name, CASE WHEN NOT name_mismatch THEN NULLIF(BTRIM((SELECT name FROM public.tenants WHERE id = tenant_id)), '') ELSE NULL END),
				duplicate_detected = $5,
				reviewed_by = $2,
				reviewed_at = $3,
				verified_at = $3,
				expires_at = $4,
				document_url = NULL,
				ocr_data = NULL,
				attested_photo_bytes = NULL,
				document_bytes = NULL,
				document_content_type = NULL,
				updated_at = $3
			WHERE id = $1 AND status = 'pending_manual_review'
			RETURNING `+kycVerificationCols+`
		`, verificationID, reviewerID, now, expiresAtParam, duplicateDetected))
		if err != nil {
			return fmt.Errorf("kyc: approve manual verification: %w", err)
		}

		if _, err := tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE verification_id = $1`, verificationID); err != nil {
			return fmt.Errorf("kyc: delete candidate hashes on approval: %w", err)
		}

		// Symmetric collision flagging: flag both incoming and existing colliding records
		if duplicateDetected {
			// 1. Audit log for the approved tenant
			if err := r.appendAuditLogTx(ctx, tx, existing.TenantID, actor, "duplicate_detected", fmt.Sprintf("collided_identity_hash=%s", *existing.IdentityHash), now); err != nil {
				return fmt.Errorf("kyc: append duplicate_detected audit log: %w", err)
			}

			// 2. Symmetric update and audit log on all colliding existing tenants
			for _, tid := range collidingTenantIDs {
				_, err = tx.Exec(ctx, `
					UPDATE kyc_verification
					SET duplicate_detected = TRUE, updated_at = $2
					WHERE tenant_id = $1 AND status = 'verified'
				`, tid, now)
				if err != nil {
					return fmt.Errorf("kyc: backfill duplicate_detected on colliding tenant %s: %w", tid, err)
				}

				if err := r.appendAuditLogTx(ctx, tx, tid, actor, "duplicate_detected", fmt.Sprintf("collided_with_approved_tenant=%s identity_hash=%s", existing.TenantID, *existing.IdentityHash), now); err != nil {
					return fmt.Errorf("kyc: append duplicate_detected audit log for colliding tenant %s: %w", tid, err)
				}
			}
		}

		var majorityDate *time.Time
		if existing.OCRData != nil && *existing.OCRData != "" {
			var ocrPayload struct {
				MajorityDate string `json:"majority_date"`
			}
			if err := json.Unmarshal([]byte(*existing.OCRData), &ocrPayload); err != nil {
				return fmt.Errorf("kyc: decode ocr_data for approval: %w", err)
			}
			if ocrPayload.MajorityDate != "" {
				parsed, err := time.Parse("2006-01-02", ocrPayload.MajorityDate)
				if err != nil {
					return fmt.Errorf("kyc: invalid derived majority_date %q: %w", ocrPayload.MajorityDate, err)
				}
				md := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, time.UTC)
				if md.After(now.AddDate(18, 0, 0)) {
					return fmt.Errorf("kyc: derived majority_date %q implies future birth date", ocrPayload.MajorityDate)
				}
				majorityDate = &md
			}
		}

		if existing.MaskedUID != nil && *existing.MaskedUID != "" {
			_, err = tx.Exec(ctx, `
				UPDATE tenants
				SET aadhaar_last4 = $2,
				    majority_date = COALESCE($3, majority_date),
				    updated_at = $4
				WHERE id = $1
			`, existing.TenantID, *existing.MaskedUID, majorityDate, now)
			if err != nil {
				return fmt.Errorf("kyc: update tenant aadhaar_last4: %w", err)
			}
		} else if majorityDate != nil {
			_, err = tx.Exec(ctx, `
				UPDATE tenants
				SET majority_date = COALESCE($2, majority_date),
				    updated_at = $3
				WHERE id = $1
			`, existing.TenantID, majorityDate, now)
			if err != nil {
				return fmt.Errorf("kyc: update tenant majority_date: %w", err)
			}
		}

		detail := fmt.Sprintf("approved by user=%s", reviewerID)
		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "manual_review_approved", detail, now); err != nil {
			return fmt.Errorf("kyc: append approve audit log: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// RejectManualReviewTx rejects a pending_manual_review verification with a human reason.
func (r *KYCRepo) RejectManualReviewTx(
	ctx context.Context,
	verificationID, propertyID, reviewerID uuid.UUID,
	reason, actor string,
) (*domain.KYCVerification, error) {
	now := time.Now().UTC()
	var updated *domain.KYCVerification

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		actorRole := "owner"
		if strings.HasPrefix(actor, "manager:") || actor == "manager" {
			actorRole = "manager"
		}
		if err := AssertCapabilityTx(ctx, tx, propertyID, reviewerID, actorRole, "kyc.documents.review"); err != nil {
			return err
		}

		var tenantID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT kv.tenant_id
			FROM kyc_verification kv
			JOIN tenants t ON t.id = kv.tenant_id
			WHERE kv.id = $1 AND t.property_id = $2
		`, verificationID, propertyID).Scan(&tenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lookup verification tenant: %w", err)
		}

		var exists int
		err = tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 AND property_id = $2 FOR UPDATE`, tenantID, propertyID).Scan(&exists)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lock tenant: %w", err)
		}

		existing, err := r.scanKYCVerification(tx.QueryRow(ctx, `
			SELECT `+kycVerificationCols+`
			FROM kyc_verification
			WHERE id = $1
			FOR UPDATE
		`, verificationID))
		if err != nil {
			return fmt.Errorf("kyc: query verification to reject: %w", err)
		}

		if existing.Status != domain.KYCStatusPendingManualReview {
			return fmt.Errorf("%w: verification %s is in status %s, expected pending_manual_review", domain.ErrVerificationNotPending, verificationID, existing.Status)
		}

		updated, err = r.scanKYCVerification(tx.QueryRow(ctx, `
			UPDATE kyc_verification
			SET status = 'rejected',
				reviewed_by = $2,
				reviewed_at = $3,
				rejection_reason = $4,
				failure_reason = $4,
				document_url = NULL,
				ocr_data = NULL,
				attested_photo_bytes = NULL,
				document_bytes = NULL,
				document_content_type = NULL,
				updated_at = $3
			WHERE id = $1 AND status = 'pending_manual_review'
			RETURNING `+kycVerificationCols+`
		`, verificationID, reviewerID, now, reason))
		if err != nil {
			return fmt.Errorf("kyc: reject manual verification: %w", err)
		}

		if _, err := tx.Exec(ctx, `DELETE FROM kyc_identity_hash_candidates WHERE verification_id = $1`, verificationID); err != nil {
			return fmt.Errorf("kyc: delete candidate hashes on rejection: %w", err)
		}

		detail := fmt.Sprintf("rejected by user=%s reason=%s", reviewerID, reason)
		if err := r.appendAuditLogTx(ctx, tx, tenantID, actor, "manual_review_rejected", detail, now); err != nil {
			return fmt.Errorf("kyc: append reject audit log: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// ListPendingReviews returns all pending_manual_review records for tenants belonging to the given property.
func (r *KYCRepo) ListPendingReviews(ctx context.Context, propertyID uuid.UUID) ([]domain.KYCVerification, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification v
		WHERE v.status = 'pending_manual_review'
		  AND EXISTS (SELECT 1 FROM tenants t WHERE t.id = v.tenant_id AND t.property_id = $1)
		ORDER BY v.created_at ASC
	`, propertyID)
	if err != nil {
		return nil, fmt.Errorf("kyc: list pending reviews: %w", err)
	}
	defer rows.Close()

	var list []domain.KYCVerification
	for rows.Next() {
		v, err := r.scanKYCVerification(rows)
		if err != nil {
			return nil, fmt.Errorf("kyc: scan pending review: %w", err)
		}
		list = append(list, *v)
	}
	return list, rows.Err()
}

// GetVerificationByID fetches a single verification record by its primary key UUID.
func (r *KYCRepo) GetVerificationByID(ctx context.Context, id uuid.UUID) (*domain.KYCVerification, error) {
	return r.scanKYCVerification(r.db.QueryRow(ctx, `
		SELECT `+kycVerificationCols+`
		FROM kyc_verification
		WHERE id = $1
	`, id))
}

// RecordFailureAndCount inserts a failure-log row for this attempt and
// returns how many times this exact reason_code has fired for this tenant
// in the trailing window. Used to upgrade an ambiguous recoverable failure
// (e.g. INVALID_AADHAAR) to terminal after one repeat.
func (r *KYCRepo) RecordFailureAndCount(
	ctx context.Context,
	tenantID uuid.UUID,
	method domain.KYCMethod,
	reasonCode string,
	windowMinutes int,
) (int, error) {
	var count int
	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO kyc_failure_log (tenant_id, method, reason_code, created_at)
			VALUES ($1, $2, $3, now())
		`, tenantID, method, reasonCode); err != nil {
			return fmt.Errorf("kyc: insert failure log: %w", err)
		}

		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM kyc_failure_log
			WHERE tenant_id = $1 AND reason_code = $2
			  AND created_at > now() - make_interval(mins => $3)
		`, tenantID, reasonCode, windowMinutes).Scan(&count); err != nil {
			return fmt.Errorf("kyc: count failure log: %w", err)
		}
		return nil
	})
	return count, err
}

// CountAndRecordOTPAttemptTx checks whether a tenant has exceeded their allowed
// Aadhaar OTP request quota within the trailing window under a tenant row lock.
// If within quota, it inserts an attempt record into kyc_otp_attempt_log.
// Returns ErrDailyOTPLimitExceeded if the quota is reached.
func (r *KYCRepo) CountAndRecordOTPAttemptTx(
	ctx context.Context,
	tenantID uuid.UUID,
	maxAllowed int,
	window time.Duration,
) (int, error) {
	var count int
	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists); err != nil {
			return fmt.Errorf("kyc: lock tenant for otp attempt: %w", err)
		}

		windowSecs := int(window.Seconds())
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM kyc_otp_attempt_log
			WHERE tenant_id = $1
			  AND created_at > now() - make_interval(secs => $2)
		`, tenantID, windowSecs).Scan(&count); err != nil {
			return fmt.Errorf("kyc: count otp attempts: %w", err)
		}

		if count >= maxAllowed {
			return domain.ErrDailyOTPLimitExceeded
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO kyc_otp_attempt_log (tenant_id, created_at)
			VALUES ($1, now())
		`, tenantID); err != nil {
			return fmt.Errorf("kyc: insert otp attempt log: %w", err)
		}
		count++
		return nil
	})
	return count, err
}

// RefundOTPAttemptTx removes the most recent OTP attempt record for a tenant
// when an upstream provider fault (e.g. 5xx, insufficient balance) occurs.
func (r *KYCRepo) RefundOTPAttemptTx(ctx context.Context, tenantID uuid.UUID) error {
	return withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists); err != nil {
			return fmt.Errorf("kyc: lock tenant for otp refund: %w", err)
		}
		_, err := tx.Exec(ctx, `
			DELETE FROM kyc_otp_attempt_log
			WHERE id = (
				SELECT id FROM kyc_otp_attempt_log
				WHERE tenant_id = $1
				ORDER BY created_at DESC
				LIMIT 1
			)
		`, tenantID)
		if err != nil {
			return fmt.Errorf("kyc: refund otp attempt: %w", err)
		}
		return nil
	})
}

// RecordGuardianConsentTx atomically records guardian details on the tenant record
// and appends a cryptographically chained entry to kyc_audit_log.
func (r *KYCRepo) RecordGuardianConsentTx(
	ctx context.Context,
	tenantID uuid.UUID,
	guardianName, guardianPhone, relation, refID string,
	actor string,
) (*domain.Tenant, error) {
	now := time.Now().UTC()
	var updated *domain.Tenant

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		// 1. Lock tenant row
		var exists int
		err := tx.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&exists)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lock tenant for guardian consent: %w", err)
		}

		// 2. Update tenant guardian fields: KYC-07 requires mandatory manual review for
		// both guardian phone OTP (guard_otp_*) and manual evidence reference_id.
		// guardian_consent_verified_at stays NULL until explicit reviewer approval.
		row := tx.QueryRow(ctx, `
			UPDATE tenants
			SET guardian_name = $2,
			    guardian_phone = $3,
			    guardian_relation = $4,
			    guardian_kyc_reference_id = $5,
			    guardian_consent_verified_at = NULL,
			    updated_at = $6
			WHERE id = $1
			RETURNING `+tenantCols,
			tenantID, guardianName, guardianPhone, relation, refID, now,
		)
		t, err := scanTenant(row)
		if err != nil {
			return fmt.Errorf("kyc: update tenant guardian fields: %w", err)
		}
		updated = t

		// 3. Cryptographic audit log chaining (omit guardian name/phone PII from audit hash input)
		detail := fmt.Sprintf("relation=%s|ref_id=%s|status=pending_manual_review", relation, refID)
		return r.appendAuditLogTx(ctx, tx, tenantID, actor, "guardian_consent_recorded", detail, now)
	})

	return updated, err
}

// ApproveGuardianConsentTx marks a pending guardian consent submission as verified
// after explicit manual review by an owner/reviewer.
func (r *KYCRepo) ApproveGuardianConsentTx(
	ctx context.Context,
	tenantID, propertyID, reviewerID uuid.UUID,
	actor string,
) (*domain.Tenant, error) {
	now := time.Now().UTC()
	var updated *domain.Tenant

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var refID *string
		err := tx.QueryRow(ctx, `
			SELECT guardian_kyc_reference_id
			FROM tenants
			WHERE id = $1 AND property_id = $2
			FOR UPDATE`, tenantID, propertyID).Scan(&refID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lock tenant for guardian approval: %w", err)
		}
		if refID == nil || strings.TrimSpace(*refID) == "" {
			return fmt.Errorf("kyc: no pending guardian consent submission")
		}

		row := tx.QueryRow(ctx, `
			UPDATE tenants
			SET guardian_consent_verified_at = $2,
			    updated_at = $2
			WHERE id = $1
			RETURNING `+tenantCols, tenantID, now)
		t, err := scanTenant(row)
		if err != nil {
			return fmt.Errorf("kyc: approve guardian consent: %w", err)
		}
		updated = t

		detail := fmt.Sprintf("reviewer=%s|ref_id=%s", reviewerID, *refID)
		return r.appendAuditLogTx(ctx, tx, tenantID, actor, "guardian_consent_approved", detail, now)
	})

	return updated, err
}

// RejectGuardianConsentTx rejects a pending guardian consent submission, clearing
// verification eligibility and recording an immutable audit entry.
func (r *KYCRepo) RejectGuardianConsentTx(
	ctx context.Context,
	tenantID, propertyID, reviewerID uuid.UUID,
	reason, actor string,
) (*domain.Tenant, error) {
	now := time.Now().UTC()
	var updated *domain.Tenant

	err := withinConfiguredTx(ctx, r.pool, r.txRole, "kyc_repo", func(tx pgx.Tx) error {
		var refID *string
		err := tx.QueryRow(ctx, `
			SELECT guardian_kyc_reference_id
			FROM tenants
			WHERE id = $1 AND property_id = $2
			FOR UPDATE`, tenantID, propertyID).Scan(&refID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrVerificationNotFound
			}
			return fmt.Errorf("kyc: lock tenant for guardian rejection: %w", err)
		}

		row := tx.QueryRow(ctx, `
			UPDATE tenants
			SET guardian_consent_verified_at = NULL,
			    guardian_kyc_reference_id = NULL,
			    updated_at = $2
			WHERE id = $1
			RETURNING `+tenantCols, tenantID, now)
		t, err := scanTenant(row)
		if err != nil {
			return fmt.Errorf("kyc: reject guardian consent: %w", err)
		}
		updated = t

		prevRef := ""
		if refID != nil {
			prevRef = *refID
		}
		detail := fmt.Sprintf("reviewer=%s|prev_ref=%s|reason=%s", reviewerID, prevRef, strings.TrimSpace(reason))
		return r.appendAuditLogTx(ctx, tx, tenantID, actor, "guardian_consent_rejected", detail, now)
	})

	return updated, err
}
