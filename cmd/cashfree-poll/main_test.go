package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/cashfree"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/jobs"
)

// Fail-closed, -help, and invalid-flag checks are canonical in
// internal/jobs TestGate12_BinariesMissingEnvFailFast and TestGate12_HelpFlagAndInvalidFlag.
func TestCLIContractDelegatedToGate12(t *testing.T) {
	if testing.Short() {
		t.Skip("Gate12 covers this binary")
	}
}

type fakeRefundStaleRepo struct {
	refunds []domain.GatewayRefund
	err     error
}

func (f *fakeRefundStaleRepo) ListStaleNonTerminalRefunds(_ context.Context, _ time.Time) ([]domain.GatewayRefund, error) {
	return f.refunds, f.err
}

func (f *fakeRefundStaleRepo) CreateOrUpdateRefund(_ context.Context, _ *domain.GatewayRefund) error {
	return nil
}

type fakeRefundFetcher struct{}

func (f *fakeRefundFetcher) FetchRefundStatus(_ context.Context, _, _ string) (*cashfree.RefundDetails, error) {
	return nil, errors.New("unexpected FetchRefundStatus call")
}

type fakeRefundLocker struct {
	err error
}

func (f *fakeRefundLocker) TryLockRefundOperation(_ context.Context, _ uuid.UUID) (bool, func(), error) {
	if f.err != nil {
		return false, nil, f.err
	}
	return true, func() {}, nil
}

type fakeSettlementSyncer struct {
	called bool
}

func (f *fakeSettlementSyncer) SyncPendingOrderSettlements(_ context.Context, _ domain.IngestionSource, _ int) (int, error) {
	f.called = true
	return 0, nil
}

// WWO-01: standalone cashfree-poll must wire RefundLocker and RefundCommands.
func TestBuildCashfreePollJob_WiresRefundDependencies(t *testing.T) {
	job := buildCashfreePollJob(nil, cashfree.Config{AppID: "app", SecretKey: "secret", Env: "sandbox"})
	if job.RefundLocker == nil {
		t.Fatal("expected RefundLocker to be wired (WWO-01)")
	}
	if job.RefundCommands == nil {
		t.Fatal("expected RefundCommands to be wired (WWO-01)")
	}
	if job.Refunds == nil {
		t.Fatal("expected Refunds to be wired")
	}
	if job.RefundClient == nil {
		t.Fatal("expected RefundClient to be wired")
	}
	if job.SettlementSyncer == nil {
		t.Fatal("expected SettlementSyncer to be wired")
	}
}

// WWO-01: Run with non-nil Refunds/RefundClient and RefundLocker proceeds to settlement sync;
// omitting RefundLocker fails closed before settlement sync.
func TestCashfreePollJob_RefundLockerInvariant(t *testing.T) {
	t.Run("wired locker allows refund poll and settlement sync", func(t *testing.T) {
		syncer := &fakeSettlementSyncer{}
		job := &jobs.CashfreePollJob{
			Refunds:          &fakeRefundStaleRepo{},
			RefundClient:     &fakeRefundFetcher{},
			RefundLocker:     &fakeRefundLocker{},
			SettlementSyncer: syncer,
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("expected nil error, got: %v", err)
		}
		if !syncer.called {
			t.Fatal("expected SettlementSyncer to run after refund poll")
		}
	})

	t.Run("missing locker fails closed before settlement sync", func(t *testing.T) {
		syncer := &fakeSettlementSyncer{}
		job := &jobs.CashfreePollJob{
			Refunds:          &fakeRefundStaleRepo{},
			RefundClient:     &fakeRefundFetcher{},
			RefundLocker:     nil,
			SettlementSyncer: syncer,
		}
		err := job.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "refund locker is required") {
			t.Fatalf("expected refund locker required error, got: %v", err)
		}
		if syncer.called {
			t.Fatal("expected SettlementSyncer NOT to run when RefundLocker is missing")
		}
	})
}
