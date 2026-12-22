package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type fakeJoinProps struct {
	props []domain.Property
	err   error
}

func (f fakeJoinProps) List(context.Context) ([]domain.Property, error) {
	return f.props, f.err
}

type fakeJoinSettings struct {
	byProp map[uuid.UUID]*domain.PropertyOnboardingSettings
	errs   map[uuid.UUID]error
}

func (f fakeJoinSettings) Get(_ context.Context, pid uuid.UUID) (*domain.PropertyOnboardingSettings, error) {
	if err, ok := f.errs[pid]; ok {
		return nil, err
	}
	if s, ok := f.byProp[pid]; ok {
		return s, nil
	}
	return nil, pgx.ErrNoRows
}

type fakeJoinRejector struct {
	cutoffs map[uuid.UUID]time.Time
	err     error
	count   int64
}

func (f *fakeJoinRejector) RejectStalePendingForProperty(_ context.Context, pid uuid.UUID, olderThan time.Time) (int64, error) {
	if f.cutoffs == nil {
		f.cutoffs = map[uuid.UUID]time.Time{}
	}
	f.cutoffs[pid] = olderThan
	if f.err != nil {
		return 0, f.err
	}
	return f.count, nil
}

// WWO-04: verify per-property join_pending_ttl_days isolation, ErrNoRows fallback, and fail-closed skip on DB error.
func TestRunJoinPendingExpiry_PerPropertyTTL_WWO04(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	pCustom := uuid.New()
	pDefault := uuid.New()
	pErr := uuid.New()

	props := fakeJoinProps{props: []domain.Property{{ID: pCustom}, {ID: pDefault}, {ID: pErr}}}
	settings := fakeJoinSettings{
		byProp: map[uuid.UUID]*domain.PropertyOnboardingSettings{
			pCustom: {PropertyID: pCustom, JoinPendingTTLDays: 7},
		},
		errs: map[uuid.UUID]error{
			pErr: errors.New("temporary db timeout"),
		},
	}
	rejector := &fakeJoinRejector{count: 2}

	total, err := runJoinPendingExpiry(context.Background(), now, props, settings, rejector)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 4 {
		t.Fatalf("expected total=4 (pCustom + pDefault, pErr skipped), got %d", total)
	}
	if got := rejector.cutoffs[pCustom]; !got.Equal(now.AddDate(0, 0, -7)) {
		t.Fatalf("pCustom cutoff mismatch: want %v, got %v", now.AddDate(0, 0, -7), got)
	}
	if got := rejector.cutoffs[pDefault]; !got.Equal(now.AddDate(0, 0, -defaultJoinPendingTTLDays)) {
		t.Fatalf("pDefault cutoff mismatch: want %v, got %v", now.AddDate(0, 0, -defaultJoinPendingTTLDays), got)
	}
	if _, called := rejector.cutoffs[pErr]; called {
		t.Fatal("pErr must be skipped when settings lookup fails with non-ErrNoRows error")
	}
}

type perPropRejector struct {
	called []uuid.UUID
	errs   map[uuid.UUID]error
	count  int64
}

func (f *perPropRejector) RejectStalePendingForProperty(_ context.Context, pid uuid.UUID, _ time.Time) (int64, error) {
	f.called = append(f.called, pid)
	if err, ok := f.errs[pid]; ok {
		return 0, err
	}
	return f.count, nil
}

// WWO-04: a single property reject failure must not abort sweeping remaining properties.
func TestRunJoinPendingExpiry_ContinuesOnRejectErrorAndJoinsErrors(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	p1, p2, p3 := uuid.New(), uuid.New(), uuid.New()
	props := fakeJoinProps{props: []domain.Property{{ID: p1}, {ID: p2}, {ID: p3}}}
	settings := fakeJoinSettings{}
	wantErr := errors.New("reject failed for p1")
	rejector := &perPropRejector{
		errs:  map[uuid.UUID]error{p1: wantErr},
		count: 3,
	}

	total, err := runJoinPendingExpiry(context.Background(), now, props, settings, rejector)
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected joined error containing %v, got %v", wantErr, err)
	}
	if total != 6 {
		t.Fatalf("expected total=6 (p2 + p3), got %d", total)
	}
	if len(rejector.called) != 3 {
		t.Fatalf("expected all 3 properties attempted, got %d", len(rejector.called))
	}
}

// WWO-04: canceled jobCtx must stop sweeping promptly.
func TestRunJoinPendingExpiry_StopsOnCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	props := fakeJoinProps{props: []domain.Property{{ID: uuid.New()}, {ID: uuid.New()}}}
	rejector := &perPropRejector{count: 1}

	total, err := runJoinPendingExpiry(ctx, time.Now().UTC(), props, fakeJoinSettings{}, rejector)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if total != 0 || len(rejector.called) != 0 {
		t.Fatalf("expected zero work on canceled context, got total=%d called=%d", total, len(rejector.called))
	}
}
