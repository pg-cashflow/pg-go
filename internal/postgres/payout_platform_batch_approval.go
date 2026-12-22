package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

const (
	payoutBatchApprovalSnapshotSchemaVersion = 1
	maxBatchApprovalCheckerNotesLen          = 2000
)

type batchApprovalSnapshotPayload struct {
	SchemaVersion    int    `json:"schema_version"`
	BatchID          string `json:"batch_id"`
	PropertyID       string `json:"property_id"`
	ItemCount        int    `json:"item_count"`
	TotalAmountPaise int64  `json:"total_amount_paise"`
	ItemsChecksum    string `json:"items_checksum"`
}

func buildBatchApprovalSnapshotTx(ctx context.Context, tx pgx.Tx, batchID uuid.UUID) (domain.PayoutBatch, []byte, string, error) {
	b, _, raw, hash, err := buildBatchApprovalSnapshotWithItemsTx(ctx, tx, batchID)
	return b, raw, hash, err
}

// loadAndValidatePendingBatchItemsTx locks all payout_items belonging to batch.ID
// (bounded by domain.MaxPayoutBatchItems+1) and enforces complete item-set integrity:
// every item must be pending, the batch must be non-empty, count must not exceed
// domain.MaxPayoutBatchItems, and item count + sum must match the locked batch header.
//
// Callers must hold the row lock (FOR UPDATE) on payout_batches before invoking this
// helper to preserve the global lock hierarchy.
func loadAndValidatePendingBatchItemsTx(
	ctx context.Context,
	tx pgx.Tx,
	batch domain.PayoutBatch,
) ([]domain.PayoutItem, int64, []uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, batch_id, payee_id, departure_id, reference_number, amount_paise, purpose, period_label, status
		FROM payout_items
		WHERE batch_id = $1
		ORDER BY id ASC
		LIMIT $2
		FOR UPDATE
	`, batch.ID, domain.MaxPayoutBatchItems+1)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("load payout items for approval snapshot: %w", err)
	}
	defer rows.Close()

	var items []domain.PayoutItem
	var totalPaise int64
	payeeIDMap := make(map[uuid.UUID]struct{})
	for rows.Next() {
		var it domain.PayoutItem
		if err := rows.Scan(&it.ID, &it.BatchID, &it.PayeeID, &it.DepartureID, &it.ReferenceNumber, &it.AmountPaise, &it.Purpose, &it.PeriodLabel, &it.Status); err != nil {
			return nil, 0, nil, fmt.Errorf("scan payout item for approval snapshot: %w", err)
		}
		if it.Status != domain.PayoutPending {
			return nil, 0, nil, fmt.Errorf("payout item %s in batch %s is not pending (status: %s); approval blocked", it.ID, batch.ID, it.Status)
		}
		totalPaise += it.AmountPaise
		items = append(items, it)
		payeeIDMap[it.PayeeID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, nil, err
	}
	if len(items) == 0 {
		return nil, 0, nil, fmt.Errorf("payout batch %s has no pending items", batch.ID)
	}
	if len(items) > domain.MaxPayoutBatchItems {
		return nil, 0, nil, fmt.Errorf("%w: batch has more than %d items", domain.ErrBatchItemLimitExceeded, domain.MaxPayoutBatchItems)
	}
	if len(items) != batch.ItemCount || totalPaise != batch.TotalAmountPaise {
		return nil, 0, nil, fmt.Errorf("payout batch integrity mismatch: header (%d items, %d paise) vs items (%d items, %d paise)", batch.ItemCount, batch.TotalAmountPaise, len(items), totalPaise)
	}

	payeeIDs := make([]uuid.UUID, 0, len(payeeIDMap))
	for pid := range payeeIDMap {
		payeeIDs = append(payeeIDs, pid)
	}
	return items, totalPaise, payeeIDs, nil
}

func buildBatchApprovalSnapshotWithItemsTx(ctx context.Context, tx pgx.Tx, batchID uuid.UUID) (domain.PayoutBatch, []domain.ApprovedItemSnapshot, []byte, string, error) {
	var b domain.PayoutBatch
	err := tx.QueryRow(ctx, `
		SELECT id, property_id, batch_number, format_type, status, total_amount_paise, item_count,
		       created_by, approved_by, approved_at, file_checksum, notes, created_at, updated_at
		FROM payout_batches
		WHERE id = $1
		FOR UPDATE
	`, batchID).Scan(
		&b.ID, &b.PropertyID, &b.BatchNumber, &b.FormatType, &b.Status, &b.TotalAmountPaise, &b.ItemCount,
		&b.CreatedBy, &b.ApprovedBy, &b.ApprovedAt, &b.FileChecksum, &b.Notes, &b.CreatedAt, &b.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return b, nil, nil, "", domain.ErrNotFound
		}
		return b, nil, nil, "", fmt.Errorf("load payout batch for approval snapshot: %w", err)
	}

	items, totalPaise, payeeIDs, err := loadAndValidatePendingBatchItemsTx(ctx, tx, b)
	if err != nil {
		return b, nil, nil, "", err
	}

	// Read payee instruments (pgapp_platform_ops has SELECT on payout_payees per migration 145)
	// and bind bank identity + provider verification status into both the proposal hash and
	// the immutable signed approval snapshot.
	payeeRows, err := tx.Query(ctx, `
		SELECT `+payeeCols+`
		FROM payout_payees
		WHERE id = ANY($1) AND property_id = $2
		ORDER BY id ASC
	`, payeeIDs, b.PropertyID)
	if err != nil {
		return b, nil, nil, "", fmt.Errorf("load payout payees for approval snapshot: %w", err)
	}
	defer payeeRows.Close()

	payeeMap := make(map[uuid.UUID]*domain.PayoutPayee, len(payeeIDs))
	for payeeRows.Next() {
		p, err := scanPayee(payeeRows)
		if err != nil {
			return b, nil, nil, "", fmt.Errorf("scan payee for approval snapshot: %w", err)
		}
		if !p.IsVerified || p.VerificationStatus != domain.PayeeVerificationProviderVerified {
			return b, nil, nil, "", fmt.Errorf("payee %s (%s) is not provider verified (status: %s); approval blocked", p.ID, p.Name, p.VerificationStatus)
		}
		if strings.TrimSpace(p.AccountNumberHash) == "" {
			return b, nil, nil, "", fmt.Errorf("payee %s (%s) has no account number hash fingerprint", p.ID, p.Name)
		}
		payeeMap[p.ID] = p
	}
	if err := payeeRows.Err(); err != nil {
		return b, nil, nil, "", err
	}

	approvedItems := make([]domain.ApprovedItemSnapshot, 0, len(items))
	itemsDigest := sha256.New()
	for _, it := range items {
		p, ok := payeeMap[it.PayeeID]
		if !ok {
			return b, nil, nil, "", fmt.Errorf("missing payee record for item %s", it.ID)
		}
		ifscStr := ""
		if p.IFSC != nil {
			ifscStr = strings.ToUpper(strings.TrimSpace(*p.IFSC))
		}
		vpaStr := ""
		if p.UPIVPA != nil {
			vpaStr = strings.ToLower(strings.TrimSpace(*p.UPIVPA))
		}
		depStr := ""
		if it.DepartureID != nil {
			depStr = it.DepartureID.String()
		}
		fmt.Fprintf(itemsDigest, "%s|%s|%s|%d|%s|%s|%s|%s|%s|%s|%s\n",
			it.ID.String(), it.PayeeID.String(), depStr, it.AmountPaise, it.Purpose, it.PeriodLabel,
			it.ReferenceNumber, p.AccountNumberHash, ifscStr, vpaStr, p.VerificationStatus,
		)
		approvedItems = append(approvedItems, domain.ApprovedItemSnapshot{
			ItemID:            it.ID,
			PayeeID:           it.PayeeID,
			ReferenceNumber:   it.ReferenceNumber,
			AmountPaise:       it.AmountPaise,
			Purpose:           it.Purpose,
			PeriodLabel:       it.PeriodLabel,
			AccountNumberHash: p.AccountNumberHash,
			IFSC:              ifscStr,
			UPIVPA:            vpaStr,
		})
	}
	payload := batchApprovalSnapshotPayload{
		SchemaVersion:    payoutBatchApprovalSnapshotSchemaVersion,
		BatchID:          b.ID.String(),
		PropertyID:       b.PropertyID.String(),
		ItemCount:        len(items),
		TotalAmountPaise: totalPaise,
		ItemsChecksum:    hex.EncodeToString(itemsDigest.Sum(nil)),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return b, nil, nil, "", fmt.Errorf("marshal batch approval snapshot: %w", err)
	}
	sum := sha256.Sum256(raw)
	return b, approvedItems, raw, hex.EncodeToString(sum[:]), nil
}

func createPayoutBatchApprovalCaseTx(ctx context.Context, tx pgx.Tx, params domain.CreatePayoutBatchApprovalCaseParams) (*domain.PlatformPayoutBatchApprovalCase, error) {
	b, snapBytes, snapHash, err := buildBatchApprovalSnapshotTx(ctx, tx, params.PayoutBatchID)
	if err != nil {
		return nil, err
	}
	if b.Status != domain.BatchDraft && b.Status != domain.BatchPendingApproval {
		return nil, fmt.Errorf("cannot propose approval for batch in status '%s'", b.Status)
	}

	var out domain.PlatformPayoutBatchApprovalCase
	err = tx.QueryRow(ctx, `
		INSERT INTO platform_payout_batch_approval_cases (
			payout_batch_id, property_id, maker_id, status,
			batch_snapshot, snapshot_hash, schema_version,
			notes, evidence_ref, evidence_hash
		)
		VALUES ($1, $2, $3, 'pending', $4, $5, $6, $7, $8, $9)
		RETURNING id, payout_batch_id, property_id, maker_id, checker_id, status,
		          batch_snapshot, snapshot_hash, schema_version, notes, evidence_ref,
		          evidence_hash, rejection_reason, created_at, reviewed_at, updated_at
	`, b.ID, b.PropertyID, params.MakerID, snapBytes, snapHash,
		payoutBatchApprovalSnapshotSchemaVersion,
		strings.TrimSpace(params.Notes), strings.TrimSpace(params.EvidenceRef), strings.TrimSpace(params.EvidenceHash),
	).Scan(
		&out.ID, &out.PayoutBatchID, &out.PropertyID, &out.MakerID, &out.CheckerID, &out.Status,
		&out.BatchSnapshot, &out.SnapshotHash, &out.SchemaVersion, &out.Notes, &out.EvidenceRef,
		&out.EvidenceHash, &out.RejectionReason, &out.CreatedAt, &out.ReviewedAt, &out.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert payout batch approval case: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE payout_batches
		SET status = 'pending_approval', updated_at = NOW()
		WHERE id = $1 AND status IN ('draft', 'pending_approval')
	`, b.ID)
	if err != nil {
		return nil, fmt.Errorf("mark payout batch pending_approval: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return nil, fmt.Errorf("mark payout batch pending_approval: expected 1 row affected, got %d", tag.RowsAffected())
	}
	return &out, nil
}

// CreatePayoutBatchApprovalCase creates an immutable maker approval proposal under pgapp_platform_ops.
func (r *PayoutRepo) CreatePayoutBatchApprovalCase(ctx context.Context, params domain.CreatePayoutBatchApprovalCaseParams) (*domain.PlatformPayoutBatchApprovalCase, error) {
	if strings.TrimSpace(params.Notes) == "" {
		return nil, fmt.Errorf("notes are required")
	}
	if strings.TrimSpace(params.EvidenceRef) == "" || strings.TrimSpace(params.EvidenceHash) == "" {
		return nil, fmt.Errorf("evidence_ref and evidence_hash are required")
	}

	var out *domain.PlatformPayoutBatchApprovalCase
	err := WithinPlatformOpsTx(ctx, r.platformOpsPoolOrPool(), func(tx pgx.Tx) error {
		created, err := createPayoutBatchApprovalCaseTx(ctx, tx, params)
		if err != nil {
			return err
		}
		out = created
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListPayoutBatchApprovalCases returns approval cases ordered newest first under pgapp_platform_ops.
func (r *PayoutRepo) ListPayoutBatchApprovalCases(ctx context.Context, status *domain.PayoutBatchApprovalCaseStatus, limit, offset int) ([]domain.PlatformPayoutBatchApprovalCase, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var cases []domain.PlatformPayoutBatchApprovalCase
	err := WithinPlatformOpsTx(ctx, r.platformOpsPoolOrPool(), func(tx pgx.Tx) error {
		query := `
			SELECT id, payout_batch_id, property_id, maker_id, checker_id, status,
			       batch_snapshot, snapshot_hash, schema_version, notes, evidence_ref,
			       evidence_hash, rejection_reason, created_at, reviewed_at, updated_at
			FROM platform_payout_batch_approval_cases
		`
		args := []any{}
		if status != nil {
			query += ` WHERE status = $1`
			args = append(args, string(*status))
			query += ` ORDER BY created_at DESC LIMIT $2 OFFSET $3`
			args = append(args, limit, offset)
		} else {
			query += ` ORDER BY created_at DESC LIMIT $1 OFFSET $2`
			args = append(args, limit, offset)
		}
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c domain.PlatformPayoutBatchApprovalCase
			if err := rows.Scan(
				&c.ID, &c.PayoutBatchID, &c.PropertyID, &c.MakerID, &c.CheckerID, &c.Status,
				&c.BatchSnapshot, &c.SnapshotHash, &c.SchemaVersion, &c.Notes, &c.EvidenceRef,
				&c.EvidenceHash, &c.RejectionReason, &c.CreatedAt, &c.ReviewedAt, &c.UpdatedAt,
			); err != nil {
				return err
			}
			cases = append(cases, c)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return cases, nil
}

// GetPayoutBatchApprovalCase retrieves a single approval case under pgapp_platform_ops.
func (r *PayoutRepo) GetPayoutBatchApprovalCase(ctx context.Context, caseID uuid.UUID) (*domain.PlatformPayoutBatchApprovalCase, error) {
	var c domain.PlatformPayoutBatchApprovalCase
	err := WithinPlatformOpsTx(ctx, r.platformOpsPoolOrPool(), func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT id, payout_batch_id, property_id, maker_id, checker_id, status,
			       batch_snapshot, snapshot_hash, schema_version, notes, evidence_ref,
			       evidence_hash, rejection_reason, created_at, reviewed_at, updated_at
			FROM platform_payout_batch_approval_cases
			WHERE id = $1
		`, caseID).Scan(
			&c.ID, &c.PayoutBatchID, &c.PropertyID, &c.MakerID, &c.CheckerID, &c.Status,
			&c.BatchSnapshot, &c.SnapshotHash, &c.SchemaVersion, &c.Notes, &c.EvidenceRef,
			&c.EvidenceHash, &c.RejectionReason, &c.CreatedAt, &c.ReviewedAt, &c.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// ApprovePayoutBatchApprovalCase enforces independent checker review, recomputes the canonical
// snapshot hash under row locks, and transitions the batch to approved.
func (r *PayoutRepo) ApprovePayoutBatchApprovalCase(ctx context.Context, caseID uuid.UUID, checkerID uuid.UUID, checkerNotes string) (*domain.PayoutBatch, error) {
	return nil, domain.ErrInvalidSigningKey
}

func approvePayoutBatchApprovalCaseSignedTx(
	ctx context.Context,
	tx pgx.Tx,
	caseID uuid.UUID,
	checkerID uuid.UUID,
	checkerNotes string,
	signingKey []byte,
	keyID string,
) (*domain.PayoutBatch, error) {
	trimmedNotes := strings.TrimSpace(checkerNotes)
	if len([]rune(trimmedNotes)) > maxBatchApprovalCheckerNotesLen {
		return nil, fmt.Errorf("checker_notes exceeds maximum length of %d characters", maxBatchApprovalCheckerNotesLen)
	}

	var c domain.PlatformPayoutBatchApprovalCase
	err := tx.QueryRow(ctx, `
		SELECT id, payout_batch_id, property_id, maker_id, status, snapshot_hash
		FROM platform_payout_batch_approval_cases
		WHERE id = $1
		FOR UPDATE
	`, caseID).Scan(&c.ID, &c.PayoutBatchID, &c.PropertyID, &c.MakerID, &c.Status, &c.SnapshotHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	if c.Status != domain.BatchApprovalPending {
		return nil, fmt.Errorf("cannot approve batch approval case in status '%s'", c.Status)
	}
	if c.MakerID == checkerID {
		return nil, fmt.Errorf("maker cannot approve own batch approval case")
	}

	b, approvedItems, _, currentHash, err := buildBatchApprovalSnapshotWithItemsTx(ctx, tx, c.PayoutBatchID)
	if err != nil {
		return nil, err
	}
	if b.Status != domain.BatchDraft && b.Status != domain.BatchPendingApproval {
		return nil, fmt.Errorf("cannot approve batch in status '%s'", b.Status)
	}
	if currentHash != c.SnapshotHash {
		return nil, fmt.Errorf("snapshot tampered or batch contents changed since proposal")
	}

	now := time.Now().UTC()
	snapshot := &domain.PayoutApprovalSnapshot{
		SchemaVersion: domain.CurrentSnapshotSchemaVersion,
		BatchID:       b.ID,
		PropertyID:    b.PropertyID,
		ApprovedBy:    checkerID,
		ApprovedAt:    now,
		TotalAmount:   b.TotalAmountPaise,
		ItemCount:     len(approvedItems),
		Items:         approvedItems,
	}
	signature, err := domain.SignApprovalSnapshot(signingKey, snapshot)
	if err != nil {
		return nil, fmt.Errorf("sign approval snapshot: %w", err)
	}
	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil {
		return nil, fmt.Errorf("marshal approval snapshot: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payout_approval_snapshots (
			batch_id, property_id, schema_version, approved_by, approved_at,
			total_amount_paise, item_count, snapshot_data, signature, key_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, b.ID, b.PropertyID, snapshot.SchemaVersion, checkerID, now,
		snapshot.TotalAmount, snapshot.ItemCount, snapshotJSON, signature, keyID,
	); err != nil {
		return nil, fmt.Errorf("insert approval snapshot: %w", err)
	}

	updateCaseTag, err := tx.Exec(ctx, `
		UPDATE platform_payout_batch_approval_cases
		SET status = 'approved', checker_id = $2, reviewed_at = $3, updated_at = $3
		WHERE id = $1 AND status = 'pending'
	`, c.ID, checkerID, now)
	if err != nil {
		return nil, err
	}
	if updateCaseTag.RowsAffected() != 1 {
		return nil, fmt.Errorf("approve batch approval case: expected 1 row affected, got %d", updateCaseTag.RowsAffected())
	}

	var batch domain.PayoutBatch
	if err := tx.QueryRow(ctx, `
		UPDATE payout_batches
		SET status = 'approved', approved_by = $2, approved_at = $3, updated_at = $3
		WHERE id = $1 AND status IN ('draft', 'pending_approval')
		RETURNING id, property_id, batch_number, format_type, status, total_amount_paise, item_count,
		          created_by, approved_by, approved_at, file_checksum, notes, created_at, updated_at
	`, b.ID, checkerID, now).Scan(
		&batch.ID, &batch.PropertyID, &batch.BatchNumber, &batch.FormatType, &batch.Status,
		&batch.TotalAmountPaise, &batch.ItemCount, &batch.CreatedBy, &batch.ApprovedBy,
		&batch.ApprovedAt, &batch.FileChecksum, &batch.Notes, &batch.CreatedAt, &batch.UpdatedAt,
	); err != nil {
		return nil, err
	}

	evtPayload, err := json.Marshal(map[string]any{
		"case_id":            c.ID.String(),
		"payout_batch_id":    b.ID.String(),
		"maker_id":           c.MakerID.String(),
		"checker_id":         checkerID.String(),
		"action":             "approve",
		"snapshot_hash":      currentHash,
		"key_id":             keyID,
		"item_count":         len(approvedItems),
		"total_amount_paise": b.TotalAmountPaise,
		"checker_notes":      trimmedNotes,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal batch approval event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO events (property_id, event_type, occurred_at, payload, created_at)
		VALUES ($1, $2, $3, $4, $5)
	`, b.PropertyID, domain.EvtPlatformPayoutBatchApproved, now, evtPayload, now); err != nil {
		return nil, fmt.Errorf("insert batch approval event: %w", err)
	}

	return &batch, nil
}

// ApprovePayoutBatchApprovalCaseSigned enforces independent checker review, recomputes the
// canonical snapshot binding payee bank identity and provider verification status under row locks,
// persists an HMAC-signed payout_approval_snapshots row, transitions the batch to approved,
// and records an atomic audit event containing checker notes inside WithinPlatformOpsTx.
func (r *PayoutRepo) ApprovePayoutBatchApprovalCaseSigned(
	ctx context.Context,
	caseID uuid.UUID,
	checkerID uuid.UUID,
	checkerNotes string,
	signingKey []byte,
	keyID string,
) (*domain.PayoutBatch, error) {
	if len(signingKey) < domain.MinApprovalSigningKeyLength {
		return nil, domain.ErrInvalidSigningKey
	}
	if strings.TrimSpace(keyID) == "" {
		keyID = "v1"
	}
	if len([]rune(strings.TrimSpace(checkerNotes))) > maxBatchApprovalCheckerNotesLen {
		return nil, fmt.Errorf("checker_notes exceeds maximum length of %d characters", maxBatchApprovalCheckerNotesLen)
	}

	var batch *domain.PayoutBatch
	err := WithinPlatformOpsTx(ctx, r.platformOpsPoolOrPool(), func(tx pgx.Tx) error {
		approved, err := approvePayoutBatchApprovalCaseSignedTx(ctx, tx, caseID, checkerID, checkerNotes, signingKey, keyID)
		if err != nil {
			return err
		}
		batch = approved
		return nil
	})
	if err != nil {
		return nil, err
	}
	return batch, nil
}

// RejectPayoutBatchApprovalCase records a permanent rejection by an independent checker
// and returns the batch to draft so a fresh resubmission creates a new approval case.
func (r *PayoutRepo) RejectPayoutBatchApprovalCase(ctx context.Context, caseID uuid.UUID, checkerID uuid.UUID, rejectionReason string) (*domain.PlatformPayoutBatchApprovalCase, error) {
	trimmed := strings.TrimSpace(rejectionReason)
	if trimmed == "" {
		return nil, fmt.Errorf("rejection_reason is required")
	}
	var out domain.PlatformPayoutBatchApprovalCase
	err := WithinPlatformOpsTx(ctx, r.platformOpsPoolOrPool(), func(tx pgx.Tx) error {
		var c domain.PlatformPayoutBatchApprovalCase
		err := tx.QueryRow(ctx, `
			SELECT id, payout_batch_id, maker_id, status
			FROM platform_payout_batch_approval_cases
			WHERE id = $1
			FOR UPDATE
		`, caseID).Scan(&c.ID, &c.PayoutBatchID, &c.MakerID, &c.Status)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNotFound
			}
			return err
		}
		if c.Status != domain.BatchApprovalPending {
			return fmt.Errorf("cannot reject batch approval case in status '%s'", c.Status)
		}
		if c.MakerID == checkerID {
			return fmt.Errorf("maker cannot reject own batch approval case")
		}

		if err := tx.QueryRow(ctx, `
			UPDATE platform_payout_batch_approval_cases
			SET status = 'rejected', checker_id = $2, rejection_reason = $3, reviewed_at = NOW(), updated_at = NOW()
			WHERE id = $1 AND status = 'pending'
			RETURNING id, payout_batch_id, property_id, maker_id, checker_id, status,
			          batch_snapshot, snapshot_hash, schema_version, notes, evidence_ref,
			          evidence_hash, rejection_reason, created_at, reviewed_at, updated_at
		`, c.ID, checkerID, trimmed).Scan(
			&out.ID, &out.PayoutBatchID, &out.PropertyID, &out.MakerID, &out.CheckerID, &out.Status,
			&out.BatchSnapshot, &out.SnapshotHash, &out.SchemaVersion, &out.Notes, &out.EvidenceRef,
			&out.EvidenceHash, &out.RejectionReason, &out.CreatedAt, &out.ReviewedAt, &out.UpdatedAt,
		); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE payout_batches
			SET status = 'draft', updated_at = NOW()
			WHERE id = $1 AND status = 'pending_approval'
		`, c.PayoutBatchID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// HasApprovedBatchApprovalCase verifies under pgapp_platform_ops that an approved
// maker-checker case exists for batchID before dispatch is allowed.
func (r *PayoutRepo) HasApprovedBatchApprovalCase(ctx context.Context, batchID uuid.UUID) (bool, error) {
	var ok bool
	err := WithinPlatformOpsTx(ctx, r.platformOpsPoolOrPool(), func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM platform_payout_batch_approval_cases
				WHERE payout_batch_id = $1
				  AND status = 'approved'
				  AND checker_id IS NOT NULL
				  AND checker_id <> maker_id
			)
		`, batchID).Scan(&ok)
	})
	return ok, err
}
