package kyc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestLogKYCInboxBatchError(t *testing.T) {
	t.Run("parent ctx canceled logs INFO with worker and instance", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		logKYCInboxBatchError(ctx, logger, fmt.Errorf("list pending kyc inbox ids: %w", context.Canceled))
		out := buf.String()
		if !strings.Contains(out, "level=INFO") {
			t.Fatalf("expected level=INFO, got %s", out)
		}
		if !strings.Contains(out, "worker=kyc_inbox") {
			t.Fatalf("expected worker=kyc_inbox, got %s", out)
		}
	})

	t.Run("operation timeout while parent ctx active stays ERROR", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		logKYCInboxBatchError(context.Background(), logger, fmt.Errorf("provider call: %w", context.DeadlineExceeded))
		out := buf.String()
		if !strings.Contains(out, "level=ERROR") {
			t.Fatalf("expected level=ERROR, got %s", out)
		}
	})

	t.Run("database error during shutdown stays ERROR", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		logKYCInboxBatchError(ctx, logger, errors.New("connection refused"))
		out := buf.String()
		if !strings.Contains(out, "level=ERROR") {
			t.Fatalf("expected level=ERROR, got %s", out)
		}
	})
}
