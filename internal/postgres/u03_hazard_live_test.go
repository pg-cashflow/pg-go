package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestU03_Live_IdempotentLedgerAndCrashRecovery(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	mgrID := uuid.New()
	hazardID := uuid.New()
	base := time.Now().UnixNano() % 100000000

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'U03 Prop', '10 U03 Rd', $2, 'u03@upi', 'U03 Owner', 'u03@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "U03"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, phone, role, property_id)
		VALUES ($1, $2, 'manager', $3)
	`, mgrID, fmt.Sprintf("+919%09d", base+1), propID); err != nil {
		t.Fatalf("seed manager: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status)
		VALUES ($1, $2, 'U03 Tenant', $3, 100000, 'active')
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+2)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenant_streaks (tenant_id, property_id, cached_balance)
		VALUES ($1, $2, 0) ON CONFLICT (tenant_id) DO NOTHING
	`, tenantID, propID); err != nil {
		t.Fatalf("seed streak: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hazards (id, property_id, reported_by_tenant_id, category, description, status, reward_status, points_awarded)
		VALUES ($1, $2, $3, 'electrical', 'Exposed wire', 'resolved', 'pending', false)
	`, hazardID, propID, tenantID); err != nil {
		t.Fatalf("seed hazard: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM points_ledger WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenant_streaks WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM hazards WHERE id = $1`, hazardID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE id = $1`, tenantID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, mgrID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	repo := NewGamificationRepo(pool)
	refType := "hazard"
	refID := hazardID.String()

	// 1. Simulate Transaction 1 committing ledger entry while hazard marker stays pending (crash before marker update).
	tx1, err := repo.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx 1: %v", err)
	}
	entry1 := &domain.PointsLedgerEntry{
		TenantID:   tenantID,
		PropertyID: propID,
		RuleCode:   "HAZARD_REPORT",
		Delta:      25,
		RefType:    &refType,
		RefID:      &refID,
		CreatedBy:  &mgrID,
	}
	inserted, err := repo.InsertLedgerEntryTx(ctx, tx1, entry1)
	if err != nil || !inserted {
		_ = tx1.Rollback(ctx)
		t.Fatalf("expected initial insert=true, err=nil; got inserted=%v err=%v", inserted, err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("commit tx1: %v", err)
	}

	// 2. Retry concurrently across two workers: both hit existing ledger row (inserted=false),
	//    must NOT return unique violation, and reconcile hazard marker to awarded.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	insertedFlags := make([]bool, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tx, err := repo.BeginTx(ctx)
			if err != nil {
				errs[idx] = err
				return
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := repo.GetHazardByIDForUpdateTx(ctx, tx, propID, hazardID); err != nil {
				errs[idx] = err
				return
			}
			e := &domain.PointsLedgerEntry{
				TenantID:   tenantID,
				PropertyID: propID,
				RuleCode:   "HAZARD_REPORT",
				Delta:      25,
				RefType:    &refType,
				RefID:      &refID,
				CreatedBy:  &mgrID,
			}
			ins, err := repo.InsertLedgerEntryTx(ctx, tx, e)
			if err != nil {
				errs[idx] = err
				return
			}
			insertedFlags[idx] = ins
			if err := repo.MarkHazardRewardOutcomeTx(ctx, tx, propID, hazardID, domain.HazardRewardAwarded); err != nil {
				errs[idx] = err
				return
			}
			errs[idx] = tx.Commit(ctx)
		}(i)
	}
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent retry %d failed: %v", i, e)
		}
		if insertedFlags[i] {
			t.Fatalf("concurrent retry %d should see inserted=false", i)
		}
	}

	// 3. Same idempotency key with mismatched delta must fail with ErrLedgerIdempotencyMismatch.
	txBad, err := repo.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx bad: %v", err)
	}
	defer func() { _ = txBad.Rollback(ctx) }()
	badEntry := &domain.PointsLedgerEntry{
		TenantID:   tenantID,
		PropertyID: propID,
		RuleCode:   "HAZARD_REPORT",
		Delta:      99,
		RefType:    &refType,
		RefID:      &refID,
	}
	if _, err := repo.InsertLedgerEntryTx(ctx, txBad, badEntry); !errors.Is(err, domain.ErrLedgerIdempotencyMismatch) {
		t.Fatalf("expected ErrLedgerIdempotencyMismatch, got %v", err)
	}

	var ledgerCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM points_ledger WHERE tenant_id=$1 AND ref_id=$2`, tenantID, refID).Scan(&ledgerCount); err != nil {
		t.Fatalf("count ledger: %v", err)
	}
	if ledgerCount != 1 {
		t.Fatalf("expected exactly 1 ledger row, got %d", ledgerCount)
	}

	gotHazard, err := repo.GetHazardByID(ctx, hazardID)
	if err != nil {
		t.Fatalf("GetHazardByID: %v", err)
	}
	if !gotHazard.PointsAwarded || gotHazard.RewardStatus != domain.HazardRewardAwarded {
		t.Fatalf("expected awarded hazard, got %+v", gotHazard)
	}
}
