package kyc

import (
	"testing"
	"time"
)

func TestComputeNextReconcileAt_BackoffAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	got1 := computeNextReconcileAt(now, 1, 0)
	if !got1.Equal(now.Add(1 * time.Minute)) {
		t.Fatalf("attempt 1 backoff = %v, want %v", got1, now.Add(1*time.Minute))
	}

	got4 := computeNextReconcileAt(now, 4, 0)
	if !got4.Equal(now.Add(8 * time.Minute)) {
		t.Fatalf("attempt 4 backoff = %v, want %v", got4, now.Add(8*time.Minute))
	}

	// Cap at 30 minutes
	gotCap := computeNextReconcileAt(now, 20, 0)
	if !gotCap.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("capped backoff = %v, want %v", gotCap, now.Add(30*time.Minute))
	}

	// Provider Retry-After dominates shorter backoff
	gotRA := computeNextReconcileAt(now, 1, 45*time.Minute)
	if !gotRA.Equal(now.Add(45 * time.Minute)) {
		t.Fatalf("Retry-After override = %v, want %v", gotRA, now.Add(45*time.Minute))
	}
}
