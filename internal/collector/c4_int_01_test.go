package collector

import (
	"testing"

	"github.com/pg-cashflow/pg-go/internal/cashfree"
)

func TestIsRecoverableActiveOrder_RequiresExactAmountMatch(t *testing.T) {
	tests := []struct {
		name     string
		order    *cashfree.OrderDetails
		expected int64
		want     bool
	}{
		{
			name:     "exact match succeeds",
			order:    &cashfree.OrderDetails{OrderStatus: "ACTIVE", PaymentSessionID: "sess_1", OrderAmountPaise: 500000},
			expected: 500000,
			want:     true,
		},
		{
			name:     "amount mismatch rejected",
			order:    &cashfree.OrderDetails{OrderStatus: "ACTIVE", PaymentSessionID: "sess_1", OrderAmountPaise: 499900},
			expected: 500000,
			want:     false,
		},
		{
			name:     "zero expected rejected",
			order:    &cashfree.OrderDetails{OrderStatus: "ACTIVE", PaymentSessionID: "sess_1", OrderAmountPaise: 0},
			expected: 0,
			want:     false,
		},
		{
			name:     "empty session rejected",
			order:    &cashfree.OrderDetails{OrderStatus: "ACTIVE", PaymentSessionID: "", OrderAmountPaise: 500000},
			expected: 500000,
			want:     false,
		},
		{
			name:     "non-ACTIVE status rejected",
			order:    &cashfree.OrderDetails{OrderStatus: "EXPIRED", PaymentSessionID: "sess_1", OrderAmountPaise: 500000},
			expected: 500000,
			want:     false,
		},
		{
			name:     "nil order rejected",
			order:    nil,
			expected: 500000,
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRecoverableActiveOrder(tc.order, tc.expected); got != tc.want {
				t.Fatalf("isRecoverableActiveOrder() = %v, want %v", got, tc.want)
			}
		})
	}
}
