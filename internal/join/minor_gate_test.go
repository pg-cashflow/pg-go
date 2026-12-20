package join

import (
	"errors"
	"testing"
	"time"

	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestValidateProfileV1_AdultOnlyLaunchGate(t *testing.T) {
	now := time.Now().UTC()
	minorDOB := now.AddDate(-16, 0, 0)
	adultDOB := now.AddDate(-22, 0, 0)

	base := ProfileInput{
		Name:                 "Test Tenant",
		EmergencyPhone:       "+919999999999",
		EmergencyContactName: "Emergency Contact",
		OccupationType:       domain.OccupationOther,
		GuardianName:         "Parent One",
		GuardianPhone:        "+918888888888",
	}

	minor := base
	minor.DateOfBirth = &minorDOB
	if err := ValidateProfileV1(minor, "+919876543210", 1); !errors.Is(err, ErrMinorOnboardingDisabled) {
		t.Fatalf("expected ErrMinorOnboardingDisabled for minor DOB, got %v", err)
	}

	adult := base
	adult.DateOfBirth = &adultDOB
	if err := ValidateProfileV1(adult, "+919876543210", 1); err != nil {
		t.Fatalf("expected nil error for adult DOB, got %v", err)
	}
}
