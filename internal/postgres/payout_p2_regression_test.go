package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSettleDepartureUnderLock_RejectsNegativeProratedRent(t *testing.T) {
	var r PayoutRepo
	_, err := r.SettleDepartureUnderLock(context.Background(), SettleDepartureParams{
		DepartureID:       uuid.New(),
		ActualVacateDate:  time.Now().UTC(),
		ProratedRentPaise: -100,
	})
	if err == nil || !strings.Contains(err.Error(), "non-negative") {
		t.Fatalf("expected non-negative prorated_rent_paise error, got: %v", err)
	}
}
