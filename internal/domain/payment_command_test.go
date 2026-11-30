package domain

import (
	"testing"
	"time"
)

func TestPaymentCommand_RetryWindowStart(t *testing.T) {
	created := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	requeued := time.Date(2026, 11, 30, 5, 0, 0, 0, time.UTC)

	t.Run("nil command returns zero time", func(t *testing.T) {
		var cmd *PaymentCommand
		if got := cmd.RetryWindowStart(); !got.IsZero() {
			t.Fatalf("expected zero time, got %v", got)
		}
	})

	t.Run("uses CreatedAt when LastRequeuedAt is nil", func(t *testing.T) {
		cmd := &PaymentCommand{CreatedAt: created}
		if got := cmd.RetryWindowStart(); !got.Equal(created) {
			t.Fatalf("expected %v, got %v", created, got)
		}
	})

	t.Run("uses CreatedAt when LastRequeuedAt is zero", func(t *testing.T) {
		zero := time.Time{}
		cmd := &PaymentCommand{CreatedAt: created, LastRequeuedAt: &zero}
		if got := cmd.RetryWindowStart(); !got.Equal(created) {
			t.Fatalf("expected %v, got %v", created, got)
		}
	})

	t.Run("uses LastRequeuedAt when set", func(t *testing.T) {
		cmd := &PaymentCommand{CreatedAt: created, LastRequeuedAt: &requeued}
		if got := cmd.RetryWindowStart(); !got.Equal(requeued) {
			t.Fatalf("expected %v, got %v", requeued, got)
		}
	})
}
