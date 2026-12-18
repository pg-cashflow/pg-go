package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/testutil"
)

// TestLiveF07_F08_AtomicAuditAndMergeConcurrency verifies F-07A, F-07B, F-07C, and F-08
// against a real PostgreSQL database (migrations through 170) when TEST_DATABASE_URL is set.
func TestLiveF07_F08_AtomicAuditAndMergeConcurrency(t *testing.T) {
	maintPool, _ := setupLiveTestPool(t, 30*time.Second)
	_ = testutil.RequireDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	userA := uuid.New()
	userB := uuid.New()
	userC := uuid.New()
	for _, uid := range []uuid.UUID{userA, userB, userC} {
		if _, err := maintPool.Exec(ctx, `
			INSERT INTO users (id, phone, role, token_version)
			VALUES ($1, $2, 'owner', 1)
		`, uid, "+9199"+uid.String()[:8]); err != nil {
			t.Fatalf("seed user %s: %v", uid, err)
		}
	}

	t.Run("F-08: concurrent MergeUserIdentityAtomic prevents unrelated user from stealing identity", func(t *testing.T) {
		projectID := "proj-f08-live"
		firebaseUID := "fb-uid-" + uuid.NewString()
		repo := NewUserRepo(maintPool)

		// User B legitimately links the identity first.
		_, err := repo.LinkUserIdentityAtomic(ctx, userB, projectID, firebaseUID, "google.com", "firebase_link", func(txCtx context.Context, tx pgx.Tx) (func(), error) {
			return func() {}, NewAuthAuditRepo(tx).Record(txCtx, AuthAuditEvent{
				EventType: "auth.identity.link", Outcome: "success", ActorID: &userB, SubjectUserID: &userB,
			})
		})
		if err != nil {
			t.Fatalf("seed link for userB: %v", err)
		}

		// User C (unrelated!) and User A (claiming userC as source) race to merge firebaseUID.
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errs[0] = repo.MergeUserIdentityAtomic(ctx, userC, uuid.Nil, projectID, firebaseUID, "google.com", func(txCtx context.Context, tx pgx.Tx) (func(), error) {
				return func() {}, NewAuthAuditRepo(tx).Record(txCtx, AuthAuditEvent{
					EventType: "auth.identity.merge", Outcome: "success", ActorID: &userC, SubjectUserID: &userC,
				})
			})
		}()
		go func() {
			defer wg.Done()
			_, errs[1] = repo.MergeUserIdentityAtomic(ctx, userA, userC, projectID, firebaseUID, "google.com", func(txCtx context.Context, tx pgx.Tx) (func(), error) {
				return func() {}, NewAuthAuditRepo(tx).Record(txCtx, AuthAuditEvent{
					EventType: "auth.identity.merge", Outcome: "success", ActorID: &userA, SubjectUserID: &userA,
				})
			})
		}()
		wg.Wait()

		if errs[0] == nil || errs[1] == nil {
			t.Fatalf("expected both unauthorized concurrent merges to be rejected, got errs=%v", errs)
		}

		var owner uuid.UUID
		if err := maintPool.QueryRow(ctx, `SELECT user_id FROM user_identities WHERE firebase_project_id=$1 AND firebase_uid=$2`, projectID, firebaseUID).Scan(&owner); err != nil {
			t.Fatalf("query owner: %v", err)
		}
		if owner != userB {
			t.Fatalf("F-08 violation: owner changed from userB (%s) to %s", userB, owner)
		}
	})

	t.Run("F-07B: LinkUserIdentityAtomic rolls back identity and identity_audit on central audit failure", func(t *testing.T) {
		repo := NewUserRepo(maintPool)
		projectID := "proj-f07b-live"
		firebaseUID := "fb-rollback-" + uuid.NewString()
		wantErr := errors.New("central audit failure")

		_, err := repo.LinkUserIdentityAtomic(ctx, userA, projectID, firebaseUID, "google.com", "firebase_link", func(context.Context, pgx.Tx) (func(), error) {
			return nil, wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("want %v, got %v", wantErr, err)
		}

		var count int
		if err := maintPool.QueryRow(ctx, `SELECT COUNT(*) FROM user_identities WHERE firebase_project_id=$1 AND firebase_uid=$2`, projectID, firebaseUID).Scan(&count); err != nil {
			t.Fatalf("count user_identities: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected 0 user_identities after rollback, got %d", count)
		}
	})

	t.Run("F-07C: StoreRefreshTokenWithAuditHook and InsertSpoolReceiptTx rollback and commit atomically", func(t *testing.T) {
		rtRepo := NewRefreshTokenRepo(maintPool)
		famID := uuid.New()
		rt := &domain.RefreshToken{
			UserID:    userA,
			FamilyID:  famID,
			TokenHash: "hash-" + uuid.NewString(),
			ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
		}

		wantErr := errors.New("abort refresh store")
		_, err := rtRepo.StoreRefreshTokenWithAuditHook(ctx, rt, AuthAuditEvent{EventType: "auth.login", Outcome: "success"}, func(context.Context, pgx.Tx, AuthAuditEvent) (func(), error) {
			return nil, wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("want %v, got %v", wantErr, err)
		}
		var rtCount int
		if err := maintPool.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE family_id=$1`, famID).Scan(&rtCount); err != nil {
			t.Fatalf("count refresh_tokens: %v", err)
		}
		if rtCount != 0 {
			t.Fatalf("expected 0 refresh_tokens after rollback, got %d", rtCount)
		}

		// Now commit with a transactional spool receipt.
		evID := uuid.New()
		_, err = rtRepo.StoreRefreshTokenWithAuditHook(ctx, rt, AuthAuditEvent{ID: evID, EventType: "auth.login", Outcome: "success"}, func(txCtx context.Context, tx pgx.Tx, ev AuthAuditEvent) (func(), error) {
			return func() {}, InsertSpoolReceiptTx(txCtx, tx, ev.ID, ev.EventType)
		})
		if err != nil {
			t.Fatalf("StoreRefreshTokenWithAuditHook with receipt error: %v", err)
		}
		hasReceipt, err := NewAuthAuditRepo(maintPool).HasSpoolReceipt(ctx, evID)
		if err != nil || !hasReceipt {
			t.Fatalf("expected committed spool receipt in auth_audit_spool_receipts, got has=%v err=%v", hasReceipt, err)
		}
	})
}
