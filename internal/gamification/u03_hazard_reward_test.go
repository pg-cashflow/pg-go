package gamification

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type u03RewardStore struct {
	*f1f2MemStore
	awardErr         error
	upsertStreakErr  error
	markOutcomeErr   error
	rulePoints       int
	ledgerEntries    map[string]domain.PointsLedgerEntry
	streaks          map[uuid.UUID]*domain.TenantStreak
	insertCalls      int
	markOutcomeCalls int
}

func newU03RewardStore() *u03RewardStore {
	return &u03RewardStore{
		f1f2MemStore:  newF1F2MemStore(),
		rulePoints:    25,
		ledgerEntries: map[string]domain.PointsLedgerEntry{},
		streaks:       map[uuid.UUID]*domain.TenantStreak{},
	}
}

func (s *u03RewardStore) GetSettings(_ context.Context, propID uuid.UUID) (*domain.PropertyGamificationSettings, error) {
	if s.awardErr != nil {
		return nil, s.awardErr
	}
	return &domain.PropertyGamificationSettings{
		PropertyID:              propID,
		PointValuePaise:         100,
		EarnCapPerTenant:        100,
		ExpiryDays:              180,
		RewardBudgetBasisPoints: 150,
		MonthlyBudgetPaise:      100000,
	}, nil
}

func (s *u03RewardStore) GetPointRuleByCode(_ context.Context, _ uuid.UUID, ruleCode string) (*domain.PointRule, error) {
	pts := s.rulePoints
	if pts == 0 {
		pts = 25
	}
	return &domain.PointRule{
		Code:   ruleCode,
		Points: pts,
		Active: true,
	}, nil
}

func (s *u03RewardStore) BeginTx(_ context.Context) (pgx.Tx, error) { return nil, nil }

func (s *u03RewardStore) LockPropertyPointsBudgetTx(_ context.Context, _ pgx.Tx, _ uuid.UUID, _ string) error {
	return nil
}

func (s *u03RewardStore) GetTenantMonthPoints(_ context.Context, _ uuid.UUID, _ string, _ bool) (int, error) {
	return 0, nil
}

func (s *u03RewardStore) GetPropertyMonthPoints(_ context.Context, _ uuid.UUID, _ string) (int, error) {
	return 0, nil
}

func (s *u03RewardStore) GetPropertyRentRoll(_ context.Context, _ uuid.UUID) (int64, error) {
	return 10000000, nil
}

func (s *u03RewardStore) GetStreakForUpdate(_ context.Context, _ pgx.Tx, tenantID uuid.UUID) (*domain.TenantStreak, error) {
	st, ok := s.streaks[tenantID]
	if !ok {
		return nil, errors.New("tenant streak not initialized")
	}
	return st, nil
}

func (s *u03RewardStore) UpsertStreakTx(_ context.Context, _ pgx.Tx, st *domain.TenantStreak) error {
	if s.upsertStreakErr != nil {
		return s.upsertStreakErr
	}
	s.streaks[st.TenantID] = st
	return nil
}

func (s *u03RewardStore) InsertLedgerEntryTx(_ context.Context, _ pgx.Tx, entry *domain.PointsLedgerEntry) (bool, error) {
	s.insertCalls++
	if s.awardErr != nil {
		return false, s.awardErr
	}
	if entry.RefType != nil && entry.RefID != nil {
		key := entry.TenantID.String() + ":" + entry.RuleCode + ":" + *entry.RefType + ":" + *entry.RefID
		if existing, ok := s.ledgerEntries[key]; ok {
			if existing.PropertyID != entry.PropertyID || existing.Delta != entry.Delta {
				return false, domain.ErrLedgerIdempotencyMismatch
			}
			entry.ID = existing.ID
			return false, nil
		}
		entry.ID = int64(len(s.ledgerEntries) + 1)
		s.ledgerEntries[key] = *entry
		return true, nil
	}
	entry.ID = int64(len(s.ledgerEntries) + 1)
	return true, nil
}

func (s *u03RewardStore) MarkHazardRewardOutcomeTx(_ context.Context, _ pgx.Tx, propertyID, id uuid.UUID, outcome domain.HazardRewardStatus) error {
	s.markOutcomeCalls++
	if s.markOutcomeErr != nil {
		return s.markOutcomeErr
	}
	hz, ok := s.hazards[id]
	if ok && hz.PropertyID == propertyID {
		hz.RewardStatus = outcome
		hz.PointsAwarded = outcome == domain.HazardRewardAwarded
		s.hazards[id] = hz
	}
	return nil
}

func TestU03_HazardReward_FailureDoesNotMarkAwarded_AndRetryAwardsOnce(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	hzID := uuid.New()
	mgrID := uuid.New()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	adultDate := now.AddDate(-2, 0, 0)

	store := newU03RewardStore()
	store.streaks[tenantID] = &domain.TenantStreak{TenantID: tenantID, PropertyID: propID, CachedBalance: 0}
	store.hazards[hzID] = domain.HazardReport{
		ID:                 hzID,
		PropertyID:         propID,
		ReportedByTenantID: tenantID,
		Category:           "electrical",
		Description:        "Loose MCB cover",
		Status:             "open",
		RewardStatus:       domain.HazardRewardPending,
		CreatedAt:          now,
	}
	store.awardErr = errors.New("db timeout during award")

	tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tenantID: {ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive, MajorityDate: &adultDate},
	}}
	pub := &u01EventRecorder{}
	svc := NewService(store, tenants, &noopDueWriter{}, pub, NewBlobStore())
	svc.now = func() time.Time { return now }

	// 1. First attempt: hazard transitions, award fails -> points_awarded stays false, reward_status stays pending.
	err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved")
	if err == nil {
		t.Fatal("U-03: expected ResolveHazard to return error when AwardPoints fails")
	}
	if store.hazards[hzID].PointsAwarded || store.hazards[hzID].RewardStatus != domain.HazardRewardPending {
		t.Fatalf("U-03: expected points_awarded=false and reward_status=pending after failure, got awarded=%v status=%s",
			store.hazards[hzID].PointsAwarded, store.hazards[hzID].RewardStatus)
	}
	if store.markOutcomeCalls != 0 {
		t.Fatalf("U-03: MarkHazardRewardOutcomeTx should not be called on AwardPoints failure, got %d", store.markOutcomeCalls)
	}

	// 2. Retry after transient error clears -> awards once and marks awarded.
	store.awardErr = nil
	if err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved"); err != nil {
		t.Fatalf("U-03: retry ResolveHazard failed: %v", err)
	}
	if !store.hazards[hzID].PointsAwarded || store.hazards[hzID].RewardStatus != domain.HazardRewardAwarded {
		t.Fatalf("U-03: expected awarded after retry, got awarded=%v status=%s",
			store.hazards[hzID].PointsAwarded, store.hazards[hzID].RewardStatus)
	}
	if len(store.ledgerEntries) != 1 || store.streaks[tenantID].CachedBalance != 25 {
		t.Fatalf("U-03: expected 1 ledger entry and cached_balance=25, got entries=%d balance=%d",
			len(store.ledgerEntries), store.streaks[tenantID].CachedBalance)
	}

	// 3. Subsequent resolve attempt after points_awarded=true -> rejected as ErrHazardAlreadyResolved without extra credit.
	err = svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved")
	if !errors.Is(err, domain.ErrHazardAlreadyResolved) {
		t.Fatalf("U-03: expected ErrHazardAlreadyResolved once awarded, got %v", err)
	}
	if store.streaks[tenantID].CachedBalance != 25 {
		t.Fatalf("U-03: cached_balance changed on duplicate resolve: %d", store.streaks[tenantID].CachedBalance)
	}
}

func TestU03_CrashRecovery_ExistingLedgerMissingMarker_ReconcilesWithoutDoubleCredit(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	hzID := uuid.New()
	mgrID := uuid.New()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	adultDate := now.AddDate(-2, 0, 0)

	store := newU03RewardStore()
	store.streaks[tenantID] = &domain.TenantStreak{TenantID: tenantID, PropertyID: propID, CachedBalance: 25}
	refType := "hazard"
	refID := hzID.String()
	// Simulate ledger already committed + balance already incremented, but marker remained pending.
	store.ledgerEntries[tenantID.String()+":HAZARD_REPORT:hazard:"+refID] = domain.PointsLedgerEntry{
		ID: 1, TenantID: tenantID, PropertyID: propID, RuleCode: "HAZARD_REPORT", Delta: 25, RefType: &refType, RefID: &refID,
	}
	store.hazards[hzID] = domain.HazardReport{
		ID:                 hzID,
		PropertyID:         propID,
		ReportedByTenantID: tenantID,
		Status:             "resolved",
		RewardStatus:       domain.HazardRewardPending,
		PointsAwarded:      false,
		CreatedAt:          now,
	}
	tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tenantID: {ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive, MajorityDate: &adultDate},
	}}
	svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
	svc.now = func() time.Time { return now }

	if err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved"); err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	if !store.hazards[hzID].PointsAwarded || store.hazards[hzID].RewardStatus != domain.HazardRewardAwarded {
		t.Fatalf("expected marker reconciled to awarded, got %+v", store.hazards[hzID])
	}
	if store.streaks[tenantID].CachedBalance != 25 {
		t.Fatalf("expected cached_balance to remain 25 (no double credit), got %d", store.streaks[tenantID].CachedBalance)
	}
}

func TestU03_LedgerIdempotencyMismatch_ReturnsIntegrityError(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tenantID := uuid.New()
	hzID := uuid.New()
	mgrID := uuid.New()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	adultDate := now.AddDate(-2, 0, 0)

	store := newU03RewardStore()
	store.rulePoints = 50 // Mismatch with existing 25-point entry
	store.streaks[tenantID] = &domain.TenantStreak{TenantID: tenantID, PropertyID: propID}
	refType := "hazard"
	refID := hzID.String()
	store.ledgerEntries[tenantID.String()+":HAZARD_REPORT:hazard:"+refID] = domain.PointsLedgerEntry{
		ID: 1, TenantID: tenantID, PropertyID: propID, RuleCode: "HAZARD_REPORT", Delta: 25, RefType: &refType, RefID: &refID,
	}
	store.hazards[hzID] = domain.HazardReport{
		ID: hzID, PropertyID: propID, ReportedByTenantID: tenantID,
		Status: "resolved", RewardStatus: domain.HazardRewardPending, CreatedAt: now,
	}
	tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tenantID: {ID: tenantID, PropertyID: propID, Status: domain.TenantStatusActive, MajorityDate: &adultDate},
	}}
	svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
	svc.now = func() time.Time { return now }

	err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved")
	if !errors.Is(err, domain.ErrLedgerIdempotencyMismatch) {
		t.Fatalf("expected ErrLedgerIdempotencyMismatch, got %v", err)
	}
	if store.hazards[hzID].PointsAwarded {
		t.Fatalf("hazard must not be marked awarded on mismatch")
	}
}

func TestU03_EligibilityOutcomes_MinorOptOutUnknownAgeAndRecovery(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	mgrID := uuid.New()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	minorDate := now.AddDate(1, 0, 0)
	adultDate := now.AddDate(-2, 0, 0)

	t.Run("minor tenant gets skipped_minor", func(t *testing.T) {
		tid, hid := uuid.New(), uuid.New()
		store := newU03RewardStore()
		store.hazards[hid] = domain.HazardReport{ID: hid, PropertyID: propID, ReportedByTenantID: tid, Status: "open", CreatedAt: now}
		tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
			tid: {ID: tid, PropertyID: propID, MajorityDate: &minorDate},
		}}
		svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
		if err := svc.ResolveHazard(ctx, propID, hid, mgrID, "resolved"); err != nil {
			t.Fatalf("ResolveHazard: %v", err)
		}
		if store.hazards[hid].RewardStatus != domain.HazardRewardSkippedMinor || store.hazards[hid].PointsAwarded {
			t.Fatalf("expected skipped_minor and points_awarded=false, got %+v", store.hazards[hid])
		}
	})

	t.Run("opted-out tenant gets skipped_opt_out", func(t *testing.T) {
		tid, hid := uuid.New(), uuid.New()
		store := newU03RewardStore()
		store.hazards[hid] = domain.HazardReport{ID: hid, PropertyID: propID, ReportedByTenantID: tid, Status: "open", CreatedAt: now}
		tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
			tid: {ID: tid, PropertyID: propID, MajorityDate: &adultDate, IsGamificationDisabled: true},
		}}
		svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
		if err := svc.ResolveHazard(ctx, propID, hid, mgrID, "resolved"); err != nil {
			t.Fatalf("ResolveHazard: %v", err)
		}
		if store.hazards[hid].RewardStatus != domain.HazardRewardSkippedOptOut || store.hazards[hid].PointsAwarded {
			t.Fatalf("expected skipped_opt_out and points_awarded=false, got %+v", store.hazards[hid])
		}
	})

	t.Run("unknown age gets held_age_verification then recovers on adult verification", func(t *testing.T) {
		tid, hid := uuid.New(), uuid.New()
		store := newU03RewardStore()
		store.streaks[tid] = &domain.TenantStreak{TenantID: tid, PropertyID: propID}
		store.hazards[hid] = domain.HazardReport{ID: hid, PropertyID: propID, ReportedByTenantID: tid, Status: "open", CreatedAt: now}
		tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
			tid: {ID: tid, PropertyID: propID, MajorityDate: nil},
		}}
		svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
		if err := svc.ResolveHazard(ctx, propID, hid, mgrID, "resolved"); err != nil {
			t.Fatalf("ResolveHazard: %v", err)
		}
		if store.hazards[hid].RewardStatus != domain.HazardRewardHeldAgeVerification || store.hazards[hid].PointsAwarded {
			t.Fatalf("expected held_age_verification, got %+v", store.hazards[hid])
		}

		// Now verify adult majority date -> RetryHeldHazardReward awards once.
		tenants.tenants[tid] = &domain.Tenant{ID: tid, PropertyID: propID, MajorityDate: &adultDate}
		if err := svc.RetryHeldHazardReward(ctx, propID, hid); err != nil {
			t.Fatalf("RetryHeldHazardReward: %v", err)
		}
		if store.hazards[hid].RewardStatus != domain.HazardRewardAwarded || !store.hazards[hid].PointsAwarded || store.streaks[tid].CachedBalance != 25 {
			t.Fatalf("expected awarded after recovery, got %+v balance=%d", store.hazards[hid], store.streaks[tid].CachedBalance)
		}
	})

	t.Run("rejected hazard gets skipped_rejected and no credit", func(t *testing.T) {
		tid, hid := uuid.New(), uuid.New()
		store := newU03RewardStore()
		store.hazards[hid] = domain.HazardReport{ID: hid, PropertyID: propID, ReportedByTenantID: tid, Status: "open", CreatedAt: now}
		tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
			tid: {ID: tid, PropertyID: propID, MajorityDate: &adultDate},
		}}
		svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
		if err := svc.ResolveHazard(ctx, propID, hid, mgrID, "rejected"); err != nil {
			t.Fatalf("ResolveHazard rejected: %v", err)
		}
		if store.hazards[hid].RewardStatus != domain.HazardRewardSkippedRejected || store.hazards[hid].PointsAwarded {
			t.Fatalf("expected skipped_rejected, got %+v", store.hazards[hid])
		}
	})

	t.Run("cached balance update failure aborts reward marking", func(t *testing.T) {
		tid, hid := uuid.New(), uuid.New()
		store := newU03RewardStore()
		store.upsertStreakErr = errors.New("streak update failed")
		store.streaks[tid] = &domain.TenantStreak{TenantID: tid, PropertyID: propID}
		store.hazards[hid] = domain.HazardReport{ID: hid, PropertyID: propID, ReportedByTenantID: tid, Status: "open", CreatedAt: now}
		tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
			tid: {ID: tid, PropertyID: propID, MajorityDate: &adultDate},
		}}
		svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
		if err := svc.ResolveHazard(ctx, propID, hid, mgrID, "resolved"); err == nil {
			t.Fatal("expected error on UpsertStreakTx failure")
		}
		if store.hazards[hid].PointsAwarded || store.markOutcomeCalls != 0 {
			t.Fatalf("expected no outcome marked on streak failure, got %+v calls=%d", store.hazards[hid], store.markOutcomeCalls)
		}
	})
}

type flippingTenantReader struct {
	reads int
	first *domain.Tenant
	next  *domain.Tenant
}

func (f *flippingTenantReader) GetByID(_ context.Context, _ uuid.UUID) (*domain.Tenant, error) {
	f.reads++
	if f.reads == 1 {
		return f.first, nil
	}
	return f.next, nil
}

func (f *flippingTenantReader) Update(_ context.Context, _ *domain.Tenant) error { return nil }

func TestB4_U03_02_EligibilityConsistency_SingleLockedReadAndNoFalseAward(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tid := uuid.New()
	hid := uuid.New()
	mgrID := uuid.New()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	adultDate := now.AddDate(-2, 0, 0)

	store := newU03RewardStore()
	store.streaks[tid] = &domain.TenantStreak{TenantID: tid, PropertyID: propID}
	store.hazards[hid] = domain.HazardReport{
		ID:                 hid,
		PropertyID:         propID,
		ReportedByTenantID: tid,
		Status:             "open",
		CreatedAt:          now,
	}

	// Simulate a TenantReader that returns adult on read 1 and opted-out on read 2.
	tenants := &flippingTenantReader{
		first: &domain.Tenant{ID: tid, PropertyID: propID, MajorityDate: &adultDate, IsGamificationDisabled: false},
		next:  &domain.Tenant{ID: tid, PropertyID: propID, MajorityDate: &adultDate, IsGamificationDisabled: true},
	}
	svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())
	svc.now = func() time.Time { return now }

	if err := svc.ResolveHazard(ctx, propID, hid, mgrID, "resolved"); err != nil {
		t.Fatalf("ResolveHazard: %v", err)
	}

	// Because processHazardReward locks tenant and reads once, reads must be 1,
	// and points_awarded == true MUST match len(ledgerEntries) == 1.
	if tenants.reads != 1 {
		t.Fatalf("expected single tenant read under lock, got %d reads", tenants.reads)
	}
	hz := store.hazards[hid]
	if hz.PointsAwarded && len(store.ledgerEntries) == 0 {
		t.Fatalf("invariant violation: hazard marked awarded without ledger entry")
	}
	if !hz.PointsAwarded || hz.RewardStatus != domain.HazardRewardAwarded || len(store.ledgerEntries) != 1 {
		t.Fatalf("expected consistent awarded state with 1 ledger entry, got hz=%+v entries=%d", hz, len(store.ledgerEntries))
	}
}

type u0304BatchStore struct {
	*u03RewardStore
	heldRefs []domain.HeldHazardRef
}

func (s *u0304BatchStore) ListHeldHazardsBatch(_ context.Context, _ int) ([]domain.HeldHazardRef, error) {
	return s.heldRefs, nil
}

func TestB4_U03_04_NoRedundantWriteWhenStillHeld_AndCountOnlyTransitions(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tid := uuid.New()
	hid := uuid.New()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	store := &u0304BatchStore{
		u03RewardStore: newU03RewardStore(),
		heldRefs:       []domain.HeldHazardRef{{PropertyID: propID, HazardID: hid}},
	}
	store.hazards[hid] = domain.HazardReport{
		ID:                 hid,
		PropertyID:         propID,
		ReportedByTenantID: tid,
		Status:             "resolved",
		RewardStatus:       domain.HazardRewardHeldAgeVerification,
		CreatedAt:          now,
	}
	tenants := &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tid: {ID: tid, PropertyID: propID, MajorityDate: nil},
	}}
	svc := NewService(store, tenants, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())

	recovered, err := svc.RecoverHeldHazardRewardsBatch(ctx, 100)
	if err != nil {
		t.Fatalf("RecoverHeldHazardRewardsBatch: %v", err)
	}
	if recovered != 0 {
		t.Fatalf("expected 0 transitions when tenant remains unknown-age, got %d", recovered)
	}
	if store.markOutcomeCalls != 0 {
		t.Fatalf("expected 0 redundant MarkHazardRewardOutcomeTx writes, got %d", store.markOutcomeCalls)
	}
}

type reporterSwapStore struct {
	*u03RewardStore
	swappedTenantID uuid.UUID
}

func (s *reporterSwapStore) GetHazardByIDForUpdateTx(_ context.Context, _ pgx.Tx, propertyID, id uuid.UUID) (*domain.HazardReport, error) {
	hz, ok := s.hazards[id]
	if !ok || hz.PropertyID != propertyID {
		return nil, domain.ErrNotFound
	}
	hz.ReportedByTenantID = s.swappedTenantID
	return &hz, nil
}

func TestB4_U03_05_ReporterChangedAfterPreRead_AbortsSafely(t *testing.T) {
	ctx := context.Background()
	propID := uuid.New()
	tid1 := uuid.New()
	tid2 := uuid.New()
	hid := uuid.New()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	store := &reporterSwapStore{
		u03RewardStore:  newU03RewardStore(),
		swappedTenantID: tid2,
	}
	store.hazards[hid] = domain.HazardReport{
		ID:                 hid,
		PropertyID:         propID,
		ReportedByTenantID: tid1,
		Status:             "resolved",
		RewardStatus:       domain.HazardRewardPending,
		CreatedAt:          now,
	}
	svc := NewService(store, &memTenantRepo{}, &noopDueWriter{}, &u01EventRecorder{}, NewBlobStore())

	if err := svc.RetryHeldHazardReward(ctx, propID, hid); !errors.Is(err, ErrHazardReporterChanged) {
		t.Fatalf("expected ErrHazardReporterChanged, got %v", err)
	}
}
