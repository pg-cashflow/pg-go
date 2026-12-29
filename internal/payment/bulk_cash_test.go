package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

type spyBulkOTPProvider struct {
	requestCalls int
	verifyCalls  int
	lastPhone    string
	lastPurpose  string
	lastBatchID  *uuid.UUID
}

func (s *spyBulkOTPProvider) RequestStepUpOTPWithChannel(_ context.Context, phone, purpose string, batchID *uuid.UUID) (string, string, error) {
	s.requestCalls++
	s.lastPhone = phone
	s.lastPurpose = purpose
	s.lastBatchID = batchID
	return "sms", "sms", nil
}

func (s *spyBulkOTPProvider) VerifyStepUpOTPSpecific(_ context.Context, phone, otp, purpose string, batchID *uuid.UUID) error {
	s.verifyCalls++
	s.lastPhone = phone
	s.lastPurpose = purpose
	s.lastBatchID = batchID
	return nil
}

func TestBulkCashService_PreviewValidation_BeforeDBAccess(t *testing.T) {
	otpSpy := &spyBulkOTPProvider{}
	// Nil pool proves Preview rejects invalid inputs BEFORE touching PostgreSQL.
	svc := NewBulkCashService(BulkCashConfig{
		OTP: otpSpy,
	})

	propID := uuid.New()
	actorID := uuid.New()

	t.Run("empty_due_ids_returns_ErrBulkInvalidDueCount", func(t *testing.T) {
		_, err := svc.Preview(context.Background(), BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: actorID,
			DueIDs:      nil,
		})
		if !errors.Is(err, ErrBulkInvalidDueCount) {
			t.Fatalf("want ErrBulkInvalidDueCount, got %v", err)
		}
		if otpSpy.requestCalls != 0 {
			t.Fatalf("Preview must never send OTP, got %d calls", otpSpy.requestCalls)
		}
	})

	t.Run("51_due_ids_returns_ErrBulkInvalidDueCount", func(t *testing.T) {
		ids := make([]string, 51)
		for i := range ids {
			ids[i] = uuid.NewString()
		}
		_, err := svc.Preview(context.Background(), BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: actorID,
			DueIDs:      ids,
		})
		if !errors.Is(err, ErrBulkInvalidDueCount) {
			t.Fatalf("want ErrBulkInvalidDueCount, got %v", err)
		}
	})

	t.Run("malformed_uuid_returns_ErrBulkInvalidDueID", func(t *testing.T) {
		_, err := svc.Preview(context.Background(), BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: actorID,
			DueIDs:      []string{uuid.NewString(), "not-a-uuid"},
		})
		if !errors.Is(err, ErrBulkInvalidDueID) {
			t.Fatalf("want ErrBulkInvalidDueID, got %v", err)
		}
	})

	t.Run("exact_duplicate_uuid_returns_ErrBulkDuplicateDue", func(t *testing.T) {
		dup := uuid.NewString()
		_, err := svc.Preview(context.Background(), BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: actorID,
			DueIDs:      []string{dup, dup},
		})
		if !errors.Is(err, ErrBulkDuplicateDue) {
			t.Fatalf("want ErrBulkDuplicateDue, got %v", err)
		}
	})

	t.Run("case_variant_duplicate_uuid_returns_ErrBulkDuplicateDue", func(t *testing.T) {
		dup := uuid.NewString()
		_, err := svc.Preview(context.Background(), BulkPreviewRequest{
			PropertyID:  propID,
			ActorUserID: actorID,
			DueIDs:      []string{strings.ToLower(dup), strings.ToUpper(dup)},
		})
		if !errors.Is(err, ErrBulkDuplicateDue) {
			t.Fatalf("want ErrBulkDuplicateDue, got %v", err)
		}
	})
}

func TestBulkCashService_CanonicalHashes(t *testing.T) {
	propID := uuid.New()
	actorID := uuid.New()
	d1 := uuid.New()
	d2 := uuid.New()
	t1 := uuid.New()
	t2 := uuid.New()

	// Canonical payload_hash must be deterministic regardless of input slice order.
	itemsA := []domain.BulkMarkPaidSnapshotItem{
		{DueID: d1, TenantID: t1, AmountPaise: 1500000, ExpectedStatus: domain.DueStatusPending},
		{DueID: d2, TenantID: t2, AmountPaise: 1200000, ExpectedStatus: domain.DueStatusPartial},
	}
	itemsB := []domain.BulkMarkPaidSnapshotItem{itemsA[1], itemsA[0]}
	hA, err := computeBulkPayloadHash(propID, actorID, itemsA, 2700000)
	if err != nil {
		t.Fatalf("computeBulkPayloadHash A: %v", err)
	}
	hB, err := computeBulkPayloadHash(propID, actorID, itemsB, 2700000)
	if err != nil {
		t.Fatalf("computeBulkPayloadHash B: %v", err)
	}
	if hA == "" || hA != hB {
		t.Fatalf("payload_hash not deterministic across item ordering: %q vs %q", hA, hB)
	}

	// Request fingerprint must exclude raw OTP and Idempotency-Key, and change when note or batch_ref changes.
	fp1 := computeBulkRequestFingerprint(propID, actorID, "bulk_ref_1", "cash received")
	fp2 := computeBulkRequestFingerprint(propID, actorID, "bulk_ref_1", "cash received")
	fpDiffNote := computeBulkRequestFingerprint(propID, actorID, "bulk_ref_1", "different note")
	fpDiffRef := computeBulkRequestFingerprint(propID, actorID, "bulk_ref_2", "cash received")
	if fp1 != fp2 {
		t.Fatalf("identical request fingerprints differed: %q vs %q", fp1, fp2)
	}
	if fp1 == fpDiffNote || fp1 == fpDiffRef {
		t.Fatalf("request fingerprint failed to detect note/batch_ref change")
	}
	if len(fp1) != 64 {
		t.Fatalf("expected 64-hex SHA-256 fingerprint, got len=%d (%q)", len(fp1), fp1)
	}
	_ = fmt.Sprint(time.Second)
}
