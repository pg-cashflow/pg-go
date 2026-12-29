package finance

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

func TestReconcileBatchStatusFenced_ProviderOmissionDoesNotFailEmptyID(t *testing.T) {
	// With a non-nil repo and lease whose context is cancelled, if the provider omits
	// CFBatchTransferID ("" or whitespace), reconcileBatchStatusFenced must skip
	// RecordBatchCFTransferIDFenced and proceed directly to MarkBatchDispatchReconciliationSuccessFenced
	// (which fails with ErrStaleDispatchLease, never ErrInvalidCFBatchTransferID).
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	batchID := uuid.New()
	lease := &postgres.PayoutDispatchLease{
		BatchID:    batchID,
		Generation: 1,
		Lease: &postgres.ResourceLease{
			ResourceType: "payout_batch",
			ResourceID:   batchID.String(),
			LeaseOwner:   "payout-dispatcher",
			LeaseToken:   uuid.New(),
			Generation:   1,
		},
		Ctx: cancelledCtx,
	}

	d := &PayoutDispatcher{
		repo: postgres.NewPayoutRepo(nil),
	}
	batch := &domain.PayoutBatch{ID: batchID, Status: domain.BatchProcessing}

	for _, omitted := range []string{"", "   "} {
		err := d.reconcileBatchStatusFenced(context.Background(), lease, batch, nil, &cashfree.BatchTransferStatusResponse{
			BatchTransferID:   "pgo_test",
			CFBatchTransferID: omitted,
			Status:            "RECEIVED",
		})
		if errors.Is(err, domain.ErrInvalidCFBatchTransferID) {
			t.Fatalf("omitted CFBatchTransferID %q must not trigger ErrInvalidCFBatchTransferID: %v", omitted, err)
		}
		if !errors.Is(err, domain.ErrStaleDispatchLease) {
			t.Fatalf("omitted CFBatchTransferID %q: expected ErrStaleDispatchLease from MarkBatchDispatchReconciliationSuccessFenced, got %v", omitted, err)
		}
	}
}
