package cashfree

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestIsOrderNotFoundError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "exact 404 order_not_found",
			err:  &APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: `{"message":"order not found","code":"order_not_found"}`},
			want: true,
		},
		{
			name: "wrapped exact 404 order_not_found",
			err:  fmt.Errorf("fetch successful provider payment: %w", &APIError{StatusCode: http.StatusNotFound, Body: `{"code":"ORDER_NOT_FOUND"}`}),
			want: true,
		},
		{
			name: "generic 404 without order_not_found code",
			err:  &APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: `{"message":"route not found"}`},
			want: false,
		},
		{
			name: "500 with order_not_found code",
			err:  &APIError{StatusCode: http.StatusInternalServerError, Body: `{"code":"order_not_found"}`},
			want: false,
		},
		{
			name: "429 rate limited",
			err:  &APIError{StatusCode: http.StatusTooManyRequests, Body: `{"code":"too_many_requests"}`},
			want: false,
		},
		{
			name: "plain error string",
			err:  errors.New("cashfree fetch: 404 Not Found (code: order_not_found)"),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsOrderNotFoundError(tc.err); got != tc.want {
				t.Fatalf("IsOrderNotFoundError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
