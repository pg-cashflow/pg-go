package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestPayoutRepo_BatchReadPath_ScansCFBatchTransferID(t *testing.T) {
	ctx := context.Background()
	batchID := uuid.New()
	propID := uuid.New()
	createdBy := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)
	wantCFID := "cf_batch_123"

	scanPopulatedBatch := func(sql string, dest ...any) error {
		if !strings.Contains(sql, "cf_batch_transfer_id") {
			t.Fatalf("expected SELECT query to include cf_batch_transfer_id, got:\n%s", sql)
		}
		if len(dest) != 21 {
			t.Fatalf("expected 21 scanned columns for batchCols, got %d", len(dest))
		}
		*dest[0].(*uuid.UUID) = batchID
		*dest[1].(*uuid.UUID) = propID
		*dest[2].(*string) = "PB-2026-001"
		*dest[3].(*string) = "cashfree_v2"
		*dest[4].(*domain.PayoutBatchStatus) = domain.BatchProcessing
		*dest[5].(*int64) = 150000
		*dest[6].(*int) = 2
		*dest[7].(*uuid.UUID) = createdBy
		*dest[12].(**string) = &wantCFID
		*dest[13].(*int64) = 3
		*dest[19].(*time.Time) = now
		*dest[20].(*time.Time) = now
		return nil
	}

	mockDB := &mockPayoutDB{
		queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
			return &mockPayoutRow{
				scanFn: func(dest ...any) error {
					return scanPopulatedBatch(sql, dest...)
				},
			}
		},
		queryFn: func(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
			sent := false
			return &mockPayoutRows{
				nextFn: func() bool {
					if sent {
						return false
					}
					sent = true
					return true
				},
				scanFn: func(dest ...any) error {
					return scanPopulatedBatch(sql, dest...)
				},
			}, nil
		},
	}

	repo := &PayoutRepo{db: mockDB}

	got, err := repo.GetBatchByID(ctx, batchID)
	if err != nil {
		t.Fatalf("GetBatchByID: %v", err)
	}
	if got.CFBatchTransferID == nil || *got.CFBatchTransferID != wantCFID {
		t.Fatalf("GetBatchByID: expected CFBatchTransferID=%q, got %v", wantCFID, got.CFBatchTransferID)
	}

	list, err := repo.ListBatchesByProperty(ctx, propID)
	if err != nil {
		t.Fatalf("ListBatchesByProperty: %v", err)
	}
	if len(list) != 1 || list[0].CFBatchTransferID == nil || *list[0].CFBatchTransferID != wantCFID {
		t.Fatalf("ListBatchesByProperty: expected 1 batch with CFBatchTransferID=%q, got %+v", wantCFID, list)
	}
}

func TestRecordBatchCFTransferIDFenced_RejectsEmptyAndWhitespace(t *testing.T) {
	repo := NewPayoutRepo(nil)
	batchID := uuid.New()
	lease := &PayoutDispatchLease{
		BatchID:    batchID,
		Generation: 1,
		Lease: &ResourceLease{
			ResourceType: "payout_batch",
			ResourceID:   batchID.String(),
			LeaseOwner:   "payout-dispatcher",
			LeaseToken:   uuid.New(),
			Generation:   1,
		},
		Ctx: context.Background(),
	}

	for _, bad := range []string{"", " ", "\t\n  "} {
		err := repo.RecordBatchCFTransferIDFenced(context.Background(), lease, bad)
		if !errors.Is(err, domain.ErrInvalidCFBatchTransferID) {
			t.Fatalf("input %q: expected ErrInvalidCFBatchTransferID, got %v", bad, err)
		}
	}
}
