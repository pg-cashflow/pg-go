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
	"github.com/pg-cashflow/pg-go/internal/events"
	"github.com/pg-cashflow/pg-go/internal/gamification"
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

func TestB4_U03_04_Live_RecoveryBatchFairness(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 60*time.Second)
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	propID := uuid.New()
	base := time.Now().UnixNano() % 100000000
	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'U03-04 Prop', '10 Fair Rd', $2, 'u34@upi', 'Owner', 'u34@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "U34"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO property_gamification_settings (property_id, point_value_paise, earn_cap_per_tenant, expiry_days)
		VALUES ($1, 100, 100, 180) ON CONFLICT DO NOTHING
	`, propID); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO point_rules (property_id, code, name, description, points, monthly_cap, is_rsvp, active)
		VALUES ($1, 'HAZARD_REPORT', 'Hazard Report', 'Hazard report reward', 25, 100, FALSE, TRUE)
		ON CONFLICT (property_id, code) DO NOTHING
	`, propID); err != nil {
		t.Fatalf("seed rule: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM points_ledger WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenant_streaks WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM hazards WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM tenants WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM point_rules WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM property_gamification_settings WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	// Seed 120 older unknown-age tenants + held hazards (must NOT starve newer actionable hazards).
	oldTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 120; i++ {
		tid := uuid.New()
		hid := uuid.New()
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, status, majority_date)
			VALUES ($1, $2, 'Unk Tenant', $3, 500000, 'active', NULL)
		`, tid, propID, fmt.Sprintf("+917%09d", (base+int64(i))%1000000000)); err != nil {
			t.Fatalf("seed unknown tenant %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO hazards (id, property_id, reported_by_tenant_id, category, description, status, reward_status, created_at)
			VALUES ($1, $2, $3, 'plumbing', 'Old held', 'resolved', 'held_age_verification', $4)
		`, hid, propID, tid, oldTime.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("seed unknown hazard %d: %v", i, err)
		}
	}

	// Seed 120 newer actionable tenants + held hazards (40 adult, 40 minor, 40 opted-out).
	newTime := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)
	adultDate := newTime.AddDate(-2, 0, 0)
	minorDate := newTime.AddDate(2, 0, 0)
	for i := 0; i < 120; i++ {
		tid := uuid.New()
		hid := uuid.New()
		var maj *time.Time
		disabled := false
		switch i % 3 {
		case 0:
			maj = &adultDate
		case 1:
			maj = &minorDate
		case 2:
			disabled = true
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenants (id, property_id, name, phone, rent_amount, status, majority_date, is_gamification_disabled)
			VALUES ($1, $2, 'Act Tenant', $3, 500000, 'active', $4, $5)
		`, tid, propID, fmt.Sprintf("+916%09d", (base+int64(i))%1000000000), maj, disabled); err != nil {
			t.Fatalf("seed actionable tenant %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO tenant_streaks (tenant_id, property_id, cached_balance) VALUES ($1, $2, 0)
		`, tid, propID); err != nil {
			t.Fatalf("seed streak %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO hazards (id, property_id, reported_by_tenant_id, category, description, status, reward_status, created_at)
			VALUES ($1, $2, $3, 'plumbing', 'New actionable', 'resolved', 'held_age_verification', $4)
		`, hid, propID, tid, newTime.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("seed actionable hazard %d: %v", i, err)
		}
	}

	repo := NewGamificationRepo(pool)
	svc := gamification.NewService(repo, NewTenantRepo(pool), NewDueRepo(pool), events.NoopPublisher{}, gamification.NewBlobStore())

	// Bounded sweeps of 100 must process all 120 actionable hazards across 2 batches (100 + 20)
	// and never be starved by the 120 older unknown-age hazards.
	n1, err := svc.RecoverHeldHazardRewardsBatch(ctx, 100)
	if err != nil {
		t.Fatalf("sweep 1 error: %v", err)
	}
	n2, err := svc.RecoverHeldHazardRewardsBatch(ctx, 100)
	if err != nil {
		t.Fatalf("sweep 2 error: %v", err)
	}
	n3, err := svc.RecoverHeldHazardRewardsBatch(ctx, 100)
	if err != nil {
		t.Fatalf("sweep 3 error: %v", err)
	}
	if n1+n2 != 120 || n3 != 0 {
		t.Fatalf("expected 120 transitions across 2 sweeps and 0 on 3rd, got n1=%d n2=%d n3=%d", n1, n2, n3)
	}

	var awardedCnt, minorCnt, optOutCnt, stillHeldCnt int
	if err := pool.QueryRow(ctx, `
		SELECT
		  COUNT(*) FILTER (WHERE reward_status = 'awarded'),
		  COUNT(*) FILTER (WHERE reward_status = 'skipped_minor'),
		  COUNT(*) FILTER (WHERE reward_status = 'skipped_opt_out'),
		  COUNT(*) FILTER (WHERE reward_status = 'held_age_verification')
		FROM hazards WHERE property_id = $1`, propID,
	).Scan(&awardedCnt, &minorCnt, &optOutCnt, &stillHeldCnt); err != nil {
		t.Fatalf("count outcomes: %v", err)
	}
	if awardedCnt != 40 || minorCnt != 40 || optOutCnt != 40 || stillHeldCnt != 120 {
		t.Fatalf("unexpected outcomes: awarded=%d minor=%d opt_out=%d held=%d", awardedCnt, minorCnt, optOutCnt, stillHeldCnt)
	}
}

func TestB4_U03_05_Live_ConcurrentHazardAndAwardPoints_NoDeadlock(t *testing.T) {
	pool, _ := setupLiveTestPool(t, 30*time.Second)
	if pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	propID := uuid.New()
	tenantID := uuid.New()
	hazardID := uuid.New()
	base := time.Now().UnixNano() % 100000000
	adultDate := time.Now().UTC().AddDate(-2, 0, 0)

	if _, err := pool.Exec(ctx, `
		INSERT INTO properties (id, name, address, owner_phone, upi_vpa, owner_name, owner_email, invite_code)
		VALUES ($1, 'U03-05 Prop', '10 Lock Rd', $2, 'u35@upi', 'Owner', 'u35@test.com', $3)
	`, propID, fmt.Sprintf("+919%09d", base), "U35"+uuid.NewString()[:5]); err != nil {
		t.Fatalf("seed property: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO property_gamification_settings (property_id, point_value_paise, earn_cap_per_tenant, expiry_days)
		VALUES ($1, 100, 100, 180) ON CONFLICT DO NOTHING
	`, propID); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO point_rules (property_id, code, name, description, points, monthly_cap, is_rsvp, active)
		VALUES
		  ($1, 'HAZARD_REPORT', 'Hazard Report', 'Hazard', 25, 100, FALSE, TRUE),
		  ($1, 'ROOM_CLEAN', 'Room Clean', 'Room', 15, 100, FALSE, TRUE)
		ON CONFLICT (property_id, code) DO NOTHING
	`, propID); err != nil {
		t.Fatalf("seed rules: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, property_id, name, phone, rent_amount, status, majority_date)
		VALUES ($1, $2, 'Lock Tenant', $3, 500000, 'active', $4)
	`, tenantID, propID, fmt.Sprintf("+918%09d", base+1), adultDate); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tenant_streaks (tenant_id, property_id, cached_balance) VALUES ($1, $2, 0)
	`, tenantID, propID); err != nil {
		t.Fatalf("seed streak: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hazards (id, property_id, reported_by_tenant_id, category, description, status, reward_status)
		VALUES ($1, $2, $3, 'electrical', 'Lock test', 'resolved', 'pending')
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
		_, _ = pool.Exec(cleanCtx, `DELETE FROM point_rules WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM property_gamification_settings WHERE property_id = $1`, propID)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM properties WHERE id = $1`, propID)
	})

	repo := NewGamificationRepo(pool)
	svc := gamification.NewService(repo, NewTenantRepo(pool), NewDueRepo(pool), events.NoopPublisher{}, gamification.NewBlobStore())

	refType := "inspection"
	refID := uuid.NewString()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errs[0] = svc.RetryHeldHazardReward(ctx, propID, hazardID)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = svc.AwardPoints(ctx, tenantID, "ROOM_CLEAN", &refType, &refID, nil)
	}()
	close(start)
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent goroutine %d failed (possible deadlock): %v", i, e)
		}
	}

	var balance int
	if err := pool.QueryRow(ctx, `SELECT cached_balance FROM tenant_streaks WHERE tenant_id = $1`, tenantID).Scan(&balance); err != nil {
		t.Fatalf("query cached_balance: %v", err)
	}
	if balance != 40 {
		t.Fatalf("expected cached_balance=40 (25+15), got %d", balance)
	}
}
