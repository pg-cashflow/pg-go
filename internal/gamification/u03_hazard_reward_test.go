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
	awardCalls       int
	awardedRefs      map[string]int
	markAwardedCalls int
}

func (s *u03RewardStore) GetSettings(_ context.Context, propID uuid.UUID) (*domain.PropertyGamificationSettings, error) {
	if s.awardErr != nil {
		s.awardCalls++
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
	return &domain.PointRule{
		Code:   ruleCode,
		Points: 25,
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

func (s *u03RewardStore) GetStreakForUpdate(_ context.Context, _ pgx.Tx, _ uuid.UUID) (*domain.TenantStreak, error) {
	return nil, nil
}

func (s *u03RewardStore) InsertLedgerEntryTx(_ context.Context, _ pgx.Tx, entry *domain.PointsLedgerEntry) error {
	s.awardCalls++
	if s.awardErr != nil {
		return s.awardErr
	}
	key := entry.RuleCode + ":" + *entry.RefType + ":" + *entry.RefID
	if s.awardedRefs[key] > 0 {
		return nil
	}
	s.awardedRefs[key]++
	return nil
}

func (s *u03RewardStore) MarkHazardPointsAwarded(_ context.Context, propertyID, id uuid.UUID) error {
	s.markAwardedCalls++
	hz, ok := s.hazards[id]
	if ok && hz.PropertyID == propertyID {
		hz.PointsAwarded = true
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
	adultMajority := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC)

	base := newF1F2MemStore()
	base.hazards[hzID] = domain.HazardReport{
		ID:                 hzID,
		PropertyID:         propID,
		ReportedByTenantID: tenantID,
		Category:           "plumbing",
		Description:        "Water leak",
		Status:             "open",
		PointsAwarded:      false,
	}
	store := &u03RewardStore{
		f1f2MemStore: base,
		awardErr:     errors.New("transient ledger outage"),
		awardedRefs:  make(map[string]int),
	}
	pub := &u01EventRecorder{}
	svc := NewService(store, &memTenantRepo{tenants: map[uuid.UUID]*domain.Tenant{
		tenantID: {ID: tenantID, PropertyID: propID, MajorityDate: &adultMajority},
	}}, &noopDueWriter{}, pub, NewBlobStore())

	// 1. First attempt: hazard transitions to resolved, AwardPoints fails -> error returned, points_awarded stays false.
	err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved")
	if err == nil {
		t.Fatal("U-03: expected ResolveHazard to return error when AwardPoints fails")
	}
	if store.hazards[hzID].PointsAwarded {
		t.Fatal("U-03: points_awarded must remain false when AwardPoints fails")
	}
	if store.markAwardedCalls != 0 {
		t.Fatalf("U-03: MarkHazardPointsAwarded should not be called on AwardPoints failure, got %d", store.markAwardedCalls)
	}

	// 2. Retry after transient error clears: AwardPoints succeeds, points_awarded becomes true, event not duplicated.
	store.awardErr = nil
	if err := svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved"); err != nil {
		t.Fatalf("U-03: retry ResolveHazard failed: %v", err)
	}
	if !store.hazards[hzID].PointsAwarded {
		t.Fatal("U-03: points_awarded should be true after retry succeeds")
	}
	if store.awardedRefs["HAZARD_REPORT:hazard:"+hzID.String()] != 1 {
		t.Fatalf("U-03: expected exactly 1 reward credit, got %d", store.awardedRefs["HAZARD_REPORT:hazard:"+hzID.String()])
	}

	// 3. Subsequent call after points_awarded=true returns ErrHazardAlreadyResolved and awards no extra points.
	err = svc.ResolveHazard(ctx, propID, hzID, mgrID, "resolved")
	if !errors.Is(err, domain.ErrHazardAlreadyResolved) {
		t.Fatalf("U-03: expected ErrHazardAlreadyResolved after reward already issued, got %v", err)
	}
	if store.awardCalls != 2 {
		t.Fatalf("U-03: expected no extra AwardPoints call on third attempt, got %d", store.awardCalls)
	}

	resolvedEvents := 0
	for _, ev := range pub.events {
		if ev.EventType == domain.EvtHazardResolved {
			resolvedEvents++
		}
	}
	if resolvedEvents != 1 {
		t.Fatalf("U-03: expected EvtHazardResolved published exactly once, got %d", resolvedEvents)
	}
}
