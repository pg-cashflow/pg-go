package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestPayoutRepo_UnsignedApprovalFailsClosed(t *testing.T) {
	var r PayoutRepo
	if _, err := r.ApprovePayoutBatchApprovalCase(context.Background(), uuid.New(), uuid.New(), "notes"); !errors.Is(err, domain.ErrInvalidSigningKey) {
		t.Fatalf("expected ErrInvalidSigningKey from unsigned ApprovePayoutBatchApprovalCase, got %v", err)
	}
	if _, err := r.ApprovePayoutBatchApprovalCaseSigned(context.Background(), uuid.New(), uuid.New(), "notes", []byte("short"), "v1"); !errors.Is(err, domain.ErrInvalidSigningKey) {
		t.Fatalf("expected ErrInvalidSigningKey for short signing key, got %v", err)
	}
}

type fakeApprovalRow struct {
	scanFn func(dest ...any) error
}

func (r fakeApprovalRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

type fakeApprovalRows struct {
	pgx.Rows
	items  []func(dest ...any) error
	idx    int
	closed bool
	err    error
}

func (r *fakeApprovalRows) Close() { r.closed = true }
func (r *fakeApprovalRows) Err() error {
	return r.err
}
func (r *fakeApprovalRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *fakeApprovalRows) Next() bool {
	if r.closed || r.idx >= len(r.items) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeApprovalRows) Scan(dest ...any) error {
	return r.items[r.idx-1](dest...)
}

type fakeBatchApprovalTx struct {
	pgx.Tx
	batch              domain.PayoutBatch
	approvalCase       *domain.PlatformPayoutBatchApprovalCase
	items              []domain.PayoutItem
	payees             []domain.PayoutPayee
	payeeRowsErr       error
	eventInsertErr     error
	caseUpdateAffected *int64
	batchUpdateAffect  *int64

	execCalls       []string
	snapshotInserts int
	eventInserts    int
	lastEventType   string
	lastEventJSON   []byte
	setConfigCalls  int
}

func (tx *fakeBatchApprovalTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.execCalls = append(tx.execCalls, sql)
	switch {
	case strings.Contains(sql, "set_config"):
		tx.setConfigCalls++
		return pgconn.NewCommandTag("SELECT 1"), nil
	case strings.Contains(sql, "INSERT INTO payout_approval_snapshots"):
		tx.snapshotInserts++
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case strings.Contains(sql, "INSERT INTO events"):
		if tx.eventInsertErr != nil {
			return pgconn.CommandTag{}, tx.eventInsertErr
		}
		tx.eventInserts++
		if len(args) >= 4 {
			if et, ok := args[1].(domain.EventType); ok {
				tx.lastEventType = string(et)
			}
			if raw, ok := args[3].([]byte); ok {
				tx.lastEventJSON = append([]byte(nil), raw...)
			}
		}
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case strings.Contains(sql, "UPDATE platform_payout_batch_approval_cases"):
		if tx.caseUpdateAffected != nil {
			return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", *tx.caseUpdateAffected)), nil
		}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	case strings.Contains(sql, "UPDATE payout_batches"):
		if tx.batchUpdateAffect != nil {
			return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", *tx.batchUpdateAffect)), nil
		}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec SQL: %s", sql)
	}
}

func (tx *fakeBatchApprovalTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "FROM platform_payout_batch_approval_cases") {
		if tx.approvalCase == nil {
			return fakeApprovalRow{scanFn: func(...any) error { return pgx.ErrNoRows }}
		}
		c := *tx.approvalCase
		return fakeApprovalRow{scanFn: func(dest ...any) error {
			*dest[0].(*uuid.UUID) = c.ID
			*dest[1].(*uuid.UUID) = c.PayoutBatchID
			*dest[2].(*uuid.UUID) = c.PropertyID
			*dest[3].(*uuid.UUID) = c.MakerID
			*dest[4].(*domain.PayoutBatchApprovalCaseStatus) = c.Status
			*dest[5].(*string) = c.SnapshotHash
			return nil
		}}
	}
	if strings.Contains(sql, "INSERT INTO platform_payout_batch_approval_cases") {
		now := time.Now().UTC()
		snapBytes := args[3].([]byte)
		snapHash := args[4].(string)
		created := domain.PlatformPayoutBatchApprovalCase{
			ID:            uuid.New(),
			PayoutBatchID: args[0].(uuid.UUID),
			PropertyID:    args[1].(uuid.UUID),
			MakerID:       args[2].(uuid.UUID),
			Status:        domain.BatchApprovalPending,
			BatchSnapshot: snapBytes,
			SnapshotHash:  snapHash,
			SchemaVersion: args[5].(int),
			Notes:         args[6].(string),
			EvidenceRef:   args[7].(string),
			EvidenceHash:  args[8].(string),
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		tx.approvalCase = &created
		return fakeApprovalRow{scanFn: func(dest ...any) error {
			*dest[0].(*uuid.UUID) = created.ID
			*dest[1].(*uuid.UUID) = created.PayoutBatchID
			*dest[2].(*uuid.UUID) = created.PropertyID
			*dest[3].(*uuid.UUID) = created.MakerID
			*dest[4].(**uuid.UUID) = created.CheckerID
			*dest[5].(*domain.PayoutBatchApprovalCaseStatus) = created.Status
			*dest[6].(*[]byte) = created.BatchSnapshot
			*dest[7].(*string) = created.SnapshotHash
			*dest[8].(*int) = created.SchemaVersion
			*dest[9].(*string) = created.Notes
			*dest[10].(*string) = created.EvidenceRef
			*dest[11].(*string) = created.EvidenceHash
			*dest[12].(**string) = created.RejectionReason
			*dest[13].(*time.Time) = created.CreatedAt
			*dest[14].(**time.Time) = created.ReviewedAt
			*dest[15].(*time.Time) = created.UpdatedAt
			return nil
		}}
	}
	if strings.Contains(sql, "FROM payout_batches") || strings.Contains(sql, "UPDATE payout_batches") {
		b := tx.batch
		return fakeApprovalRow{scanFn: func(dest ...any) error {
			if strings.Contains(sql, "status = 'draft'") && b.Status != domain.BatchDraft {
				return pgx.ErrNoRows
			}
			if strings.Contains(sql, "property_id = $2") && len(args) > 1 {
				if pid, ok := args[1].(uuid.UUID); ok && pid != uuid.Nil && b.PropertyID != pid {
					return pgx.ErrNoRows
				}
			}
			*dest[0].(*uuid.UUID) = b.ID
			*dest[1].(*uuid.UUID) = b.PropertyID
			*dest[2].(*string) = b.BatchNumber
			*dest[3].(*string) = b.FormatType
			*dest[4].(*domain.PayoutBatchStatus) = b.Status
			*dest[5].(*int64) = b.TotalAmountPaise
			*dest[6].(*int) = b.ItemCount
			*dest[7].(*uuid.UUID) = b.CreatedBy
			*dest[8].(**uuid.UUID) = b.ApprovedBy
			*dest[9].(**time.Time) = b.ApprovedAt
			*dest[10].(**string) = b.FileChecksum
			*dest[11].(**string) = b.Notes
			if len(dest) == 14 {
				*dest[12].(*time.Time) = b.CreatedAt
				*dest[13].(*time.Time) = b.UpdatedAt
				return nil
			}
			// ApproveBatchSigned scans dispatch_fence_generation before created_at, updated_at.
			if len(dest) == 15 {
				*dest[12].(*int64) = b.DispatchFenceGeneration
				*dest[13].(*time.Time) = b.CreatedAt
				*dest[14].(*time.Time) = b.UpdatedAt
				return nil
			}
			// UPDATE payout_batches ... RETURNING batchCols (21 columns)
			*dest[12].(**string) = b.CFBatchTransferID
			*dest[13].(*int64) = b.DispatchFenceGeneration
			*dest[14].(**time.Time) = b.DispatchAttemptOpenedAt
			*dest[15].(*int) = b.DispatchAttemptCount
			*dest[16].(*int16) = b.DispatchReconciliationAttempts
			*dest[17].(**time.Time) = b.DispatchLastReconciledAt
			*dest[18].(**time.Time) = b.DispatchReviewRequiredAt
			*dest[19].(*time.Time) = b.CreatedAt
			*dest[20].(*time.Time) = b.UpdatedAt
			return nil
		}}
	}
	return fakeApprovalRow{scanFn: func(...any) error {
		return fmt.Errorf("unexpected QueryRow SQL: %s", sql)
	}}
}

func (tx *fakeBatchApprovalTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "FROM payout_items"):
		batchID := args[0].(uuid.UUID)
		filterPending := strings.Contains(sql, "status = 'pending'")
		selectStatus := strings.Contains(sql, "period_label, status")
		var limit int
		if strings.Contains(sql, "LIMIT $2") && len(args) > 1 {
			limit = args[1].(int)
		}
		var rows []func(dest ...any) error
		for _, it := range tx.items {
			if it.BatchID == nil || *it.BatchID != batchID {
				continue
			}
			if filterPending && it.Status != domain.PayoutPending {
				continue
			}
			item := it
			rows = append(rows, func(dest ...any) error {
				*dest[0].(*uuid.UUID) = item.ID
				*dest[1].(**uuid.UUID) = item.BatchID
				*dest[2].(*uuid.UUID) = item.PayeeID
				*dest[3].(**uuid.UUID) = item.DepartureID
				*dest[4].(*string) = item.ReferenceNumber
				*dest[5].(*int64) = item.AmountPaise
				*dest[6].(*string) = item.Purpose
				*dest[7].(*string) = item.PeriodLabel
				if selectStatus {
					*dest[8].(*domain.PayoutItemStatus) = item.Status
				} else if len(dest) == 16 {
					*dest[8].(*domain.PayoutItemStatus) = item.Status
					*dest[9].(**string) = item.UTR
					*dest[10].(**time.Time) = item.SettledAt
					*dest[11].(**string) = item.FailureReason
					*dest[12].(**string) = item.CFTransferID
					*dest[13].(**uuid.UUID) = item.RetryOf
					*dest[14].(*time.Time) = item.CreatedAt
					*dest[15].(*time.Time) = item.UpdatedAt
				}
				return nil
			})
			if limit > 0 && len(rows) >= limit {
				break
			}
		}
		return &fakeApprovalRows{items: rows, err: tx.payeeRowsErr}, nil

	case strings.Contains(sql, "FROM payout_payees"):
		payeeIDs := args[0].([]uuid.UUID)
		propID := args[1].(uuid.UUID)
		wanted := make(map[uuid.UUID]struct{}, len(payeeIDs))
		for _, id := range payeeIDs {
			wanted[id] = struct{}{}
		}
		var rows []func(dest ...any) error
		for _, p := range tx.payees {
			if p.PropertyID != propID {
				continue
			}
			if _, ok := wanted[p.ID]; !ok {
				continue
			}
			payee := p
			rows = append(rows, func(dest ...any) error {
				*dest[0].(*uuid.UUID) = payee.ID
				*dest[1].(*uuid.UUID) = payee.PropertyID
				*dest[2].(**uuid.UUID) = payee.TenantID
				*dest[3].(*domain.PayeeType) = payee.PayeeType
				*dest[4].(*string) = payee.Name
				*dest[5].(**string) = payee.Phone
				*dest[6].(*[]byte) = payee.AccountNumberEncrypted
				*dest[7].(**string) = payee.AccountNumberLast4
				*dest[8].(*string) = payee.AccountNumberHash
				*dest[9].(**string) = payee.IFSC
				*dest[10].(**string) = payee.BankName
				*dest[11].(**string) = payee.UPIVPA
				*dest[12].(*int) = payee.KeyVersion
				*dest[13].(*bool) = payee.IsVerified
				*dest[14].(*domain.PayeeVerificationStatus) = payee.VerificationStatus
				*dest[15].(*string) = payee.VerificationMethod
				*dest[16].(**string) = payee.VerificationRef
				*dest[17].(**string) = payee.NameAtBank
				*dest[18].(**float64) = payee.NameMatchScore
				*dest[19].(**string) = payee.NameMatchResult
				*dest[20].(**uuid.UUID) = payee.VerifiedBy
				*dest[21].(**time.Time) = payee.VerifiedAt
				*dest[22].(*time.Time) = payee.CreatedAt
				*dest[23].(*time.Time) = payee.UpdatedAt
				return nil
			})
		}
		return &fakeApprovalRows{items: rows, err: tx.payeeRowsErr}, nil

	default:
		return nil, fmt.Errorf("unexpected Query SQL: %s", sql)
	}
}

func TestBuildBatchApprovalSnapshotWithItemsTx_PendingStateAndIsolation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	propID := uuid.New()
	otherPropID := uuid.New()
	batchID := uuid.New()
	payeeID := uuid.New()
	ifsc := "HDFC0001234"

	verifiedPayee := domain.PayoutPayee{
		ID:                 payeeID,
		PropertyID:         propID,
		PayeeType:          domain.PayeeTypeVendor,
		Name:               "Verified Vendor",
		AccountNumberHash:  "acc-hash-001",
		IFSC:               &ifsc,
		IsVerified:         true,
		VerificationStatus: domain.PayeeVerificationProviderVerified,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	baseBatch := domain.PayoutBatch{
		ID:               batchID,
		PropertyID:       propID,
		BatchNumber:      "PB-TEST-001",
		FormatType:       "instruction_sheet",
		Status:           domain.BatchPendingApproval,
		TotalAmountPaise: 10000,
		ItemCount:        1,
		CreatedBy:        uuid.New(),
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	t.Run("happy path with single pending item", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: baseBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-1",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutPending,
				},
			},
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		b, snapItems, raw, hash, err := buildBatchApprovalSnapshotWithItemsTx(ctx, tx, batchID)
		if err != nil {
			t.Fatalf("expected happy path success, got error: %v", err)
		}
		if b.ID != batchID || len(snapItems) != 1 || len(raw) == 0 || hash == "" {
			t.Fatalf("unexpected snapshot output: batch=%s items=%d raw=%d hash=%q", b.ID, len(snapItems), len(raw), hash)
		}
	})

	t.Run("rejects batch containing extra non-pending item even when header matches pending subset", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: baseBatch, // ItemCount=1, TotalAmountPaise=10000
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-PENDING",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutPending,
				},
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-RELEASED",
					AmountPaise:     5000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutSucceeded,
				},
			},
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		_, _, _, _, err := buildBatchApprovalSnapshotWithItemsTx(ctx, tx, batchID)
		if err == nil {
			t.Fatal("expected error when batch contains a non-pending item alongside a pending item matching the header, got nil")
		}
		if !strings.Contains(err.Error(), "not pending") {
			t.Fatalf("expected explicit non-pending error, got: %v", err)
		}
	})

	t.Run("rejects single already-succeeded item", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: baseBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-DONE",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutSucceeded,
				},
			},
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		_, _, _, _, err := buildBatchApprovalSnapshotWithItemsTx(ctx, tx, batchID)
		if err == nil {
			t.Fatal("expected error for already-succeeded item, got nil")
		}
		if !strings.Contains(err.Error(), "not pending") {
			t.Fatalf("expected explicit non-pending error, got: %v", err)
		}
	})

	t.Run("rejects cross-property payee", func(t *testing.T) {
		otherPropPayee := verifiedPayee
		otherPropPayee.PropertyID = otherPropID
		tx := &fakeBatchApprovalTx{
			batch: baseBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-XPROP",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutPending,
				},
			},
			payees: []domain.PayoutPayee{otherPropPayee},
		}

		_, _, _, _, err := buildBatchApprovalSnapshotWithItemsTx(ctx, tx, batchID)
		if err == nil || !strings.Contains(err.Error(), "missing payee record") {
			t.Fatalf("expected cross-property payee rejection, got: %v", err)
		}
	})

	t.Run("rejects batch exceeding MaxPayoutBatchItems", func(t *testing.T) {
		tooMany := make([]domain.PayoutItem, domain.MaxPayoutBatchItems+1)
		for i := range tooMany {
			tooMany[i] = domain.PayoutItem{
				ID:              uuid.New(),
				BatchID:         &batchID,
				PayeeID:         payeeID,
				ReferenceNumber: fmt.Sprintf("REF-%d", i),
				AmountPaise:     100,
				Purpose:         "vendor",
				PeriodLabel:     "2026-12",
				Status:          domain.PayoutPending,
			}
		}
		b := baseBatch
		b.ItemCount = len(tooMany)
		b.TotalAmountPaise = int64(len(tooMany)) * 100
		tx := &fakeBatchApprovalTx{
			batch:  b,
			items:  tooMany,
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		_, _, _, _, err := buildBatchApprovalSnapshotWithItemsTx(ctx, tx, batchID)
		if !errors.Is(err, domain.ErrBatchItemLimitExceeded) {
			t.Fatalf("expected ErrBatchItemLimitExceeded, got: %v", err)
		}
	})
}

func TestApproveBatchSigned_CompleteItemSetIntegrity(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	propID := uuid.New()
	batchID := uuid.New()
	payeeID := uuid.New()
	approverID := uuid.New()
	ifsc := "HDFC0001234"
	signingKey := []byte("0123456789abcdef0123456789abcdef")

	verifiedPayee := domain.PayoutPayee{
		ID:                 payeeID,
		PropertyID:         propID,
		PayeeType:          domain.PayeeTypeVendor,
		Name:               "Verified Vendor",
		AccountNumberHash:  "acc-hash-001",
		IFSC:               &ifsc,
		IsVerified:         true,
		VerificationStatus: domain.PayeeVerificationProviderVerified,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	draftBatch := domain.PayoutBatch{
		ID:               batchID,
		PropertyID:       propID,
		BatchNumber:      "PB-SIGN-001",
		FormatType:       "instruction_sheet",
		Status:           domain.BatchDraft,
		TotalAmountPaise: 10000,
		ItemCount:        1,
		CreatedBy:        uuid.New(),
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	t.Run("rejects mixed pending and succeeded batch even when header matches pending subset", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-PENDING",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutPending,
				},
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-RELEASED",
					AmountPaise:     5000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutSucceeded,
				},
			},
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		repo := &PayoutRepo{db: tx}
		_, _, err := repo.ApproveBatchSigned(ctx, propID, batchID, approverID, signingKey, "v1")
		if err == nil {
			t.Fatal("ApproveBatchSigned allowed mixed pending+succeeded batch when header matched pending subset")
		}
		if !strings.Contains(err.Error(), "not pending") {
			t.Fatalf("expected explicit non-pending error, got: %v", err)
		}
	})

	t.Run("rejects single already-succeeded item explicitly", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-DONE",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutSucceeded,
				},
			},
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		repo := &PayoutRepo{db: tx}
		_, _, err := repo.ApproveBatchSigned(ctx, propID, batchID, approverID, signingKey, "v1")
		if err == nil {
			t.Fatal("ApproveBatchSigned allowed already-succeeded item")
		}
		if !strings.Contains(err.Error(), "not pending") {
			t.Fatalf("expected explicit non-pending error, got: %v", err)
		}
	})

	t.Run("rejects cross-property payee", func(t *testing.T) {
		otherPayee := verifiedPayee
		otherPayee.PropertyID = uuid.New()
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-XPROP",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutPending,
				},
			},
			payees: []domain.PayoutPayee{otherPayee},
		}

		repo := &PayoutRepo{db: tx}
		_, _, err := repo.ApproveBatchSigned(ctx, propID, batchID, approverID, signingKey, "v1")
		if err == nil || !strings.Contains(err.Error(), "missing payee record") {
			t.Fatalf("expected cross-property payee rejection, got: %v", err)
		}
	})

	t.Run("rejects batch exceeding MaxPayoutBatchItems", func(t *testing.T) {
		tooMany := make([]domain.PayoutItem, domain.MaxPayoutBatchItems+1)
		for i := range tooMany {
			tooMany[i] = domain.PayoutItem{
				ID:              uuid.New(),
				BatchID:         &batchID,
				PayeeID:         payeeID,
				ReferenceNumber: fmt.Sprintf("REF-%d", i),
				AmountPaise:     100,
				Purpose:         "vendor",
				PeriodLabel:     "2026-12",
				Status:          domain.PayoutPending,
			}
		}
		b := draftBatch
		b.ItemCount = len(tooMany)
		b.TotalAmountPaise = int64(len(tooMany)) * 100
		tx := &fakeBatchApprovalTx{
			batch:  b,
			items:  tooMany,
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		repo := &PayoutRepo{db: tx}
		_, _, err := repo.ApproveBatchSigned(ctx, propID, batchID, approverID, signingKey, "v1")
		if !errors.Is(err, domain.ErrBatchItemLimitExceeded) {
			t.Fatalf("expected ErrBatchItemLimitExceeded, got: %v", err)
		}
	})

	t.Run("happy path signs snapshot covering complete pending item set", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-OK",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutPending,
				},
			},
			payees: []domain.PayoutPayee{verifiedPayee},
		}

		repo := &PayoutRepo{db: tx}
		_, snap, err := repo.ApproveBatchSigned(ctx, propID, batchID, approverID, signingKey, "v1")
		if err != nil {
			t.Fatalf("expected happy path success, got: %v", err)
		}
		if snap == nil || snap.ItemCount != 1 || snap.TotalAmount != 10000 {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}
		if tx.setConfigCalls == 0 {
			t.Fatal("expected set_config RLS boundary call in ApproveBatchSigned")
		}
		if tx.snapshotInserts != 1 {
			t.Fatalf("expected 1 snapshot insert, got %d", tx.snapshotInserts)
		}
	})

	t.Run("fails closed on payeeRows iteration error with no snapshot insert", func(t *testing.T) {
		iterErr := errors.New("simulated payee cursor error")
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			items: []domain.PayoutItem{
				{
					ID:              uuid.New(),
					BatchID:         &batchID,
					PayeeID:         payeeID,
					ReferenceNumber: "REF-ITER-ERR",
					AmountPaise:     10000,
					Purpose:         "vendor",
					PeriodLabel:     "2026-12",
					Status:          domain.PayoutPending,
				},
			},
			payees:       []domain.PayoutPayee{verifiedPayee},
			payeeRowsErr: iterErr,
		}

		repo := &PayoutRepo{db: tx}
		_, _, err := repo.ApproveBatchSigned(ctx, propID, batchID, approverID, signingKey, "v1")
		if err == nil || !errors.Is(err, iterErr) {
			t.Fatalf("expected wrapped payee iteration error, got: %v", err)
		}
		if tx.snapshotInserts != 0 {
			t.Fatalf("expected 0 snapshot inserts on payee iteration error, got %d", tx.snapshotInserts)
		}
	})
}

func TestPlatformBatchApprovalCaseTx_SecurityAndAudit(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	propID := uuid.New()
	batchID := uuid.New()
	payeeID := uuid.New()
	makerID := uuid.New()
	checkerID := uuid.New()
	ifsc := "HDFC0001234"
	signingKey := []byte("0123456789abcdef0123456789abcdef")

	verifiedPayee := domain.PayoutPayee{
		ID:                 payeeID,
		PropertyID:         propID,
		PayeeType:          domain.PayeeTypeVendor,
		Name:               "Verified Vendor",
		AccountNumberHash:  "acc-hash-001",
		IFSC:               &ifsc,
		IsVerified:         true,
		VerificationStatus: domain.PayeeVerificationProviderVerified,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	pendingItem := domain.PayoutItem{
		ID:              uuid.New(),
		BatchID:         &batchID,
		PayeeID:         payeeID,
		ReferenceNumber: "REF-PO-1",
		AmountPaise:     10000,
		Purpose:         "vendor",
		PeriodLabel:     "2026-12",
		Status:          domain.PayoutPending,
	}

	draftBatch := domain.PayoutBatch{
		ID:               batchID,
		PropertyID:       propID,
		BatchNumber:      "PB-PO-001",
		FormatType:       "instruction_sheet",
		Status:           domain.BatchDraft,
		TotalAmountPaise: 10000,
		ItemCount:        1,
		CreatedBy:        makerID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	t.Run("create and approve signed happy path persists checker notes in event", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch:  draftBatch,
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		created, err := createPayoutBatchApprovalCaseTx(ctx, tx, domain.CreatePayoutBatchApprovalCaseParams{
			PayoutBatchID: batchID,
			MakerID:       makerID,
			Notes:         "Maker submitted batch",
			EvidenceRef:   "ticket://123",
			EvidenceHash:  "sha256:abc",
		})
		if err != nil {
			t.Fatalf("createPayoutBatchApprovalCaseTx failed: %v", err)
		}
		tx.batch.Status = domain.BatchPendingApproval

		batch, err := approvePayoutBatchApprovalCaseSignedTx(ctx, tx, created.ID, checkerID, "  Verified invoice  ", signingKey, "v1")
		if err != nil {
			t.Fatalf("approvePayoutBatchApprovalCaseSignedTx failed: %v", err)
		}
		if batch == nil || tx.snapshotInserts != 1 || tx.eventInserts != 1 {
			t.Fatalf("expected 1 snapshot and 1 event insert, got snap=%d evt=%d", tx.snapshotInserts, tx.eventInserts)
		}
		if tx.lastEventType != string(domain.EvtPlatformPayoutBatchApproved) {
			t.Fatalf("unexpected event type: %s", tx.lastEventType)
		}
		var payload map[string]any
		if err := json.Unmarshal(tx.lastEventJSON, &payload); err != nil {
			t.Fatalf("unmarshal event payload: %v", err)
		}
		if payload["checker_notes"] != "Verified invoice" {
			t.Fatalf("expected trimmed checker_notes in event, got %v", payload["checker_notes"])
		}
		if payload["checker_id"] != checkerID.String() || payload["maker_id"] != makerID.String() {
			t.Fatalf("missing maker/checker IDs in event payload: %+v", payload)
		}
	})

	t.Run("approval without notes emits valid event", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch:  draftBatch,
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		created, err := createPayoutBatchApprovalCaseTx(ctx, tx, domain.CreatePayoutBatchApprovalCaseParams{
			PayoutBatchID: batchID,
			MakerID:       makerID,
			Notes:         "Maker notes",
			EvidenceRef:   "ticket://124",
			EvidenceHash:  "sha256:def",
		})
		if err != nil {
			t.Fatalf("create case failed: %v", err)
		}
		tx.batch.Status = domain.BatchPendingApproval
		if _, err := approvePayoutBatchApprovalCaseSignedTx(ctx, tx, created.ID, checkerID, "", signingKey, "v1"); err != nil {
			t.Fatalf("expected approval without notes to succeed, got: %v", err)
		}
		if tx.eventInserts != 1 {
			t.Fatalf("expected 1 event insert, got %d", tx.eventInserts)
		}
	})

	t.Run("maker cannot approve own case and no snapshot or event is written", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			approvalCase: &domain.PlatformPayoutBatchApprovalCase{
				ID:            uuid.New(),
				PayoutBatchID: batchID,
				PropertyID:    propID,
				MakerID:       makerID,
				Status:        domain.BatchApprovalPending,
				SnapshotHash:  "hash",
			},
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		_, err := approvePayoutBatchApprovalCaseSignedTx(ctx, tx, tx.approvalCase.ID, makerID, "self-approve", signingKey, "v1")
		if err == nil || !strings.Contains(err.Error(), "maker cannot approve own") {
			t.Fatalf("expected maker==checker rejection, got: %v", err)
		}
		if tx.snapshotInserts != 0 || tx.eventInserts != 0 {
			t.Fatalf("expected no writes on self-approval, got snap=%d evt=%d", tx.snapshotInserts, tx.eventInserts)
		}
	})

	t.Run("snapshot hash mismatch is rejected", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			approvalCase: &domain.PlatformPayoutBatchApprovalCase{
				ID:            uuid.New(),
				PayoutBatchID: batchID,
				PropertyID:    propID,
				MakerID:       makerID,
				Status:        domain.BatchApprovalPending,
				SnapshotHash:  "tampered-hash",
			},
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		_, err := approvePayoutBatchApprovalCaseSignedTx(ctx, tx, tx.approvalCase.ID, checkerID, "ok", signingKey, "v1")
		if err == nil || !strings.Contains(err.Error(), "snapshot tampered") {
			t.Fatalf("expected snapshot tampered error, got: %v", err)
		}
		if tx.snapshotInserts != 0 || tx.eventInserts != 0 {
			t.Fatalf("expected no writes on hash mismatch, got snap=%d evt=%d", tx.snapshotInserts, tx.eventInserts)
		}
	})

	t.Run("event insertion failure returns error to roll back transaction", func(t *testing.T) {
		evtErr := errors.New("events insert denied")
		tx := &fakeBatchApprovalTx{
			batch:  draftBatch,
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		created, err := createPayoutBatchApprovalCaseTx(ctx, tx, domain.CreatePayoutBatchApprovalCaseParams{
			PayoutBatchID: batchID,
			MakerID:       makerID,
			Notes:         "Maker notes",
			EvidenceRef:   "ticket://125",
			EvidenceHash:  "sha256:ghi",
		})
		if err != nil {
			t.Fatalf("create case failed: %v", err)
		}
		tx.batch.Status = domain.BatchPendingApproval
		tx.eventInsertErr = evtErr

		_, err = approvePayoutBatchApprovalCaseSignedTx(ctx, tx, created.ID, checkerID, "notes", signingKey, "v1")
		if err == nil || !errors.Is(err, evtErr) {
			t.Fatalf("expected wrapped event insert error, got: %v", err)
		}
	})

	t.Run("duplicate approval case status is rejected with no event", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch: draftBatch,
			approvalCase: &domain.PlatformPayoutBatchApprovalCase{
				ID:            uuid.New(),
				PayoutBatchID: batchID,
				PropertyID:    propID,
				MakerID:       makerID,
				Status:        domain.BatchApprovalApproved,
				SnapshotHash:  "hash",
			},
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		_, err := approvePayoutBatchApprovalCaseSignedTx(ctx, tx, tx.approvalCase.ID, checkerID, "dup", signingKey, "v1")
		if err == nil || !strings.Contains(err.Error(), "cannot approve batch approval case") {
			t.Fatalf("expected duplicate approval rejection, got: %v", err)
		}
		if tx.snapshotInserts != 0 || tx.eventInserts != 0 {
			t.Fatalf("expected no writes on duplicate approval, got snap=%d evt=%d", tx.snapshotInserts, tx.eventInserts)
		}
	})

	t.Run("case update RowsAffected mismatch fails closed", func(t *testing.T) {
		zero := int64(0)
		tx := &fakeBatchApprovalTx{
			batch:  draftBatch,
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		created, err := createPayoutBatchApprovalCaseTx(ctx, tx, domain.CreatePayoutBatchApprovalCaseParams{
			PayoutBatchID: batchID,
			MakerID:       makerID,
			Notes:         "Maker notes",
			EvidenceRef:   "ticket://126",
			EvidenceHash:  "sha256:jkl",
		})
		if err != nil {
			t.Fatalf("create case failed: %v", err)
		}
		tx.batch.Status = domain.BatchPendingApproval
		tx.caseUpdateAffected = &zero

		_, err = approvePayoutBatchApprovalCaseSignedTx(ctx, tx, created.ID, checkerID, "notes", signingKey, "v1")
		if err == nil || !strings.Contains(err.Error(), "expected 1 row affected") {
			t.Fatalf("expected RowsAffected error, got: %v", err)
		}
		if tx.eventInserts != 0 {
			t.Fatalf("expected 0 event inserts after RowsAffected mismatch, got %d", tx.eventInserts)
		}
	})

	t.Run("oversized checker notes are rejected before DB work", func(t *testing.T) {
		tx := &fakeBatchApprovalTx{
			batch:  draftBatch,
			items:  []domain.PayoutItem{pendingItem},
			payees: []domain.PayoutPayee{verifiedPayee},
		}
		tooLong := strings.Repeat("a", maxBatchApprovalCheckerNotesLen+1)
		_, err := approvePayoutBatchApprovalCaseSignedTx(ctx, tx, uuid.New(), checkerID, tooLong, signingKey, "v1")
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum length") {
			t.Fatalf("expected checker_notes length error, got: %v", err)
		}
	})
}
