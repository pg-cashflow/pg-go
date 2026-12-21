package postgres

import (
	"os"
	"strings"
	"testing"

	"github.com/pg-cashflow/pg-go/internal/kyc"
)

// TestKYCInboxRepo_InterfaceCompliance guarantees at compile-time that KYCInboxRepo
// satisfies the kyc.KYCInboxStore interface.
func TestKYCInboxRepo_InterfaceCompliance(t *testing.T) {
	var _ kyc.KYCInboxStore = (*KYCInboxRepo)(nil)
}

// TestKYCInboxRepo_PurgeProcessedInbox_SQLPredicateSafety verifies that
// PurgeProcessedInbox strictly targets only terminal ('processed' with non-null
// processed_at, and 'duplicate') rows older than the retention cutoff and never
// deletes pending ('received'), 'processing', 'failed', or 'dead_letter' rows.
func TestKYCInboxRepo_PurgeProcessedInbox_SQLPredicateSafety(t *testing.T) {
	src, err := os.ReadFile("kyc_inbox_repo.go")
	if err != nil {
		t.Fatalf("read kyc_inbox_repo.go: %v", err)
	}
	fnIdx := strings.Index(string(src), "func (r *KYCInboxRepo) PurgeProcessedInbox")
	if fnIdx < 0 {
		t.Fatal("PurgeProcessedInbox not found in kyc_inbox_repo.go")
	}
	body := string(src)[fnIdx:]

	required := []string{
		"processing_status = 'processed' AND processed_at IS NOT NULL AND processed_at < $1",
		"processing_status = 'duplicate' AND COALESCE(processed_at, received_at) < $1",
		"FOR UPDATE SKIP LOCKED",
	}
	for _, needle := range required {
		if !strings.Contains(body, needle) {
			t.Errorf("PurgeProcessedInbox SQL missing required predicate %q", needle)
		}
	}

	forbidden := []string{
		"'received'",
		"'processing'",
		"'failed'",
		"'dead_letter'",
		"'in_flight'",
	}
	for _, needle := range forbidden {
		if strings.Contains(body, needle) {
			t.Errorf("PurgeProcessedInbox SQL must never target non-terminal status %s", needle)
		}
	}
}
