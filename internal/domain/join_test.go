package domain

import "testing"

func TestPaymentIntentStatus_IsBlockingManualSettlement(t *testing.T) {
	tests := []struct {
		status PaymentIntentStatus
		want   bool
	}{
		{IntentInitiating, true},
		{IntentCreated, true},
		{IntentDispatchUnknown, true},
		{IntentNeedsReview, true},
		{IntentPaid, true},
		{IntentExpired, false},
		{IntentFailed, false},
		{IntentSuperseded, false},
		{PaymentIntentStatus("unknown"), false},
		{PaymentIntentStatus(""), false},
	}

	for _, tc := range tests {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := tc.status.IsBlockingManualSettlement(); got != tc.want {
				t.Fatalf("PaymentIntentStatus(%q).IsBlockingManualSettlement() = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}
