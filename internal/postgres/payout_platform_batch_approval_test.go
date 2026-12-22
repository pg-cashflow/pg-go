package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

func TestPayoutRepo_UnsignedApprovalFailsClosed(t *testing.T) {
	var r PayoutRepo
	if _, err := r.ApprovePayoutBatchApprovalCase(context.Background(), uuid.New(), uuid.New(), "notes"); !errors.Is(err, domain.ErrInvalidSigningKey) {
		t.Fatalf("expected ErrInvalidSigningKey from unsigned ApprovePayoutBatchApprovalCase, got %v", err)
	}
	if _, err := r.ApprovePayoutBatchApprovalCaseSigned(context.Background(), uuid.New(), uuid.New(), "notes", []byte("short"), "v1"); !errors.Is(err, domain.ErrInvalidSigningKey) {
		t.Fatalf("expected ErrInvalidSigningKey for short signing key, got %v", err)
	}
}
