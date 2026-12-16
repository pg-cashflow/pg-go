package domain

import (
	"testing"
	"time"
)

func TestTenant_GamificationActive_FailsClosedForUnknownAge(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	adultDate := now.AddDate(-2, 0, 0)
	minorDate := now.AddDate(1, 0, 0)

	cases := []struct {
		name   string
		tenant Tenant
		want   bool
	}{
		{
			name:   "unknown age (MajorityDate nil) is blocked",
			tenant: Tenant{MajorityDate: nil, IsGamificationDisabled: false},
			want:   false,
		},
		{
			name:   "confirmed minor is blocked",
			tenant: Tenant{MajorityDate: &minorDate, IsGamificationDisabled: false},
			want:   false,
		},
		{
			name:   "opted-out adult is blocked",
			tenant: Tenant{MajorityDate: &adultDate, IsGamificationDisabled: true},
			want:   false,
		},
		{
			name:   "confirmed adult and enabled is allowed",
			tenant: Tenant{MajorityDate: &adultDate, IsGamificationDisabled: false},
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tenant.GamificationActive(now); got != tc.want {
				t.Fatalf("GamificationActive() = %v, want %v", got, tc.want)
			}
		})
	}
}
