package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type plainRefreshRepo struct {
	RefreshTokenRepository
}

func TestF10_MandatoryAtomicAudit_FailClosed(t *testing.T) {
	ctx := context.Background()
	user := &domain.User{ID: uuid.New(), Role: domain.RoleOwner, TokenVersion: 1}

	t.Run("IssueSessionWithClient fails closed when refreshRepo is nil without minting access token", func(t *testing.T) {
		svc := NewService(nil, newStubF1UserRepo(), nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetAtomicAudit(&stubAtomicAudit{})

		acc, ref, err := svc.IssueSessionWithClient(ctx, user, "ua", "127.0.0.1")
		if !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("want ErrAtomicAuditUnavailable, got %v", err)
		}
		if acc != "" || ref != "" {
			t.Fatalf("expected empty tokens when refreshRepo is nil, got acc=%q ref=%q", acc, ref)
		}
	})

	t.Run("IssueSessionWithClient fails closed when atomicAudit is nil", func(t *testing.T) {
		svc := NewService(nil, newStubF1UserRepo(), nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetRefreshTokenRepo(newMemoryRefreshTokenRepo())

		if _, _, err := svc.IssueSessionWithClient(ctx, user, "ua", "127.0.0.1"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("want ErrAtomicAuditUnavailable, got %v", err)
		}
	})

	t.Run("IssueSessionWithClient fails closed when refreshRepo lacks auditedHookRefreshRepo", func(t *testing.T) {
		svc := NewService(nil, newStubF1UserRepo(), nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetAtomicAudit(&stubAtomicAudit{})
		svc.SetRefreshTokenRepo(&plainRefreshRepo{})

		if _, _, err := svc.IssueSessionWithClient(ctx, user, "ua", "127.0.0.1"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("want ErrAtomicAuditUnavailable, got %v", err)
		}
	})

	t.Run("RotateRefreshTokenWithClient fails closed when atomicAudit is nil", func(t *testing.T) {
		svc := NewService(nil, newStubF1UserRepo(), nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetRefreshTokenRepo(newMemoryRefreshTokenRepo())

		if _, _, _, err := svc.RotateRefreshTokenWithClient(ctx, "some-token", "ua", "127.0.0.1"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("want ErrAtomicAuditUnavailable, got %v", err)
		}
	})

	t.Run("RotateRefreshTokenWithClient fails closed when refreshRepo lacks auditedHookRefreshRepo", func(t *testing.T) {
		svc := NewService(nil, newStubF1UserRepo(), nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetAtomicAudit(&stubAtomicAudit{})
		svc.SetRefreshTokenRepo(&plainRefreshRepo{})

		if _, _, _, err := svc.RotateRefreshTokenWithClient(ctx, "some-token", "ua", "127.0.0.1"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("want ErrAtomicAuditUnavailable, got %v", err)
		}
	})

	t.Run("ValidateAtomicAuditDependencies enforces all required capabilities", func(t *testing.T) {
		svc := NewService(nil, newStubF1UserRepo(), nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		if err := svc.ValidateAtomicAuditDependencies(); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("expected missing atomicAudit error, got %v", err)
		}
		svc.SetAtomicAudit(&stubAtomicAudit{})
		if err := svc.ValidateAtomicAuditDependencies(); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("expected missing refreshRepo hook error, got %v", err)
		}
		svc.SetRefreshTokenRepo(newMemoryRefreshTokenRepo())
		if err := svc.ValidateAtomicAuditDependencies(); err != nil {
			t.Fatalf("expected valid dependencies, got %v", err)
		}
	})
}

type f08aMergeCaptureRepo struct {
	*stubF1UserRepo
	gotTarget uuid.UUID
	gotSource uuid.UUID
	mergeErr  error
}

func (r *f08aMergeCaptureRepo) MergeUserIdentityAtomic(ctx context.Context, targetUserID, sourceUserID uuid.UUID, projectID, firebaseUID, provider string, auditTxFn func(context.Context, pgx.Tx) (func(), error)) (func(), error) {
	r.gotTarget = targetUserID
	r.gotSource = sourceUserID
	if r.mergeErr != nil {
		return nil, r.mergeErr
	}
	return r.stubF1UserRepo.MergeUserIdentityAtomic(ctx, targetUserID, sourceUserID, projectID, firebaseUID, provider, auditTxFn)
}

func TestF08A_MergeIdentity_ShellTransferAndRejection(t *testing.T) {
	ctx := context.Background()
	targetID := uuid.New()
	shellSourceID := uuid.New()
	now := time.Now()

	newSetup := func(sourceDisabled bool, mergeErr error) (*Service, *f08aMergeCaptureRepo) {
		base := newStubF1UserRepo()
		target := &domain.User{ID: targetID, Role: domain.RoleOwner, TokenVersion: 1}
		source := &domain.User{ID: shellSourceID, Role: domain.RoleOwner, TokenVersion: 1}
		if sourceDisabled {
			ts := now.Add(-time.Hour)
			source.DisabledAt = &ts
		}
		base.byID[targetID] = target
		base.byID[shellSourceID] = source
		base.byFirebaseUID["primary-uid"] = target
		base.byFirebaseUID["secondary-uid"] = source

		repo := &f08aMergeCaptureRepo{stubF1UserRepo: base, mergeErr: mergeErr}
		fb := &stubFixesFirebaseVerifier{
			identities: map[string]FirebaseIdentity{
				"primary-tok":   {UID: "primary-uid", AuthTime: now, ProjectID: "proj"},
				"secondary-tok": {UID: "secondary-uid", AuthTime: now, ProjectID: "proj"},
			},
		}
		svc := NewService(nil, repo, nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetFirebaseVerifier(fb)
		svc.SetAtomicAudit(&stubAtomicAudit{})
		return svc, repo
	}

	t.Run("passes non-nil sourceUserID for active existing secondary owner", func(t *testing.T) {
		svc, repo := newSetup(false, nil)
		if err := svc.MergeIdentity(ctx, targetID, "primary-tok", "secondary-tok"); err != nil {
			t.Fatalf("expected shell transfer to pass service boundary, got %v", err)
		}
		if repo.gotTarget != targetID || repo.gotSource != shellSourceID {
			t.Fatalf("expected target=%s source=%s, got target=%s source=%s", targetID, shellSourceID, repo.gotTarget, repo.gotSource)
		}
	})

	t.Run("rejects disabled source user immediately", func(t *testing.T) {
		svc, _ := newSetup(true, nil)
		if err := svc.MergeIdentity(ctx, targetID, "primary-tok", "secondary-tok"); !errors.Is(err, ErrIdentityAlreadyLinked) {
			t.Fatalf("expected ErrIdentityAlreadyLinked for disabled source, got %v", err)
		}
	})

	t.Run("maps postgres.ErrIdentityAlreadyLinked from repo to auth.ErrIdentityAlreadyLinked", func(t *testing.T) {
		svc, _ := newSetup(false, postgres.ErrIdentityAlreadyLinked)
		if err := svc.MergeIdentity(ctx, targetID, "primary-tok", "secondary-tok"); !errors.Is(err, ErrIdentityAlreadyLinked) {
			t.Fatalf("expected ErrIdentityAlreadyLinked when repo rejects ineligible source, got %v", err)
		}
	})
}

type f09ExternalTxRefreshRepo struct {
	*memoryRefreshTokenRepo
	onCommit func()
}

func (r *f09ExternalTxRefreshRepo) StoreRefreshTokenWithAuditHook(_ context.Context, _ *domain.RefreshToken, _ postgres.AuthAuditEvent, _ func(context.Context, pgx.Tx, postgres.AuthAuditEvent) (func(), error)) (func(), error) {
	return r.onCommit, nil
}

func (r *f09ExternalTxRefreshRepo) RotateTokenWithAuditHookTx(_ context.Context, _ string, newRT *domain.RefreshToken, _, _ *postgres.AuthAuditEvent, _ func(context.Context, pgx.Tx, postgres.AuthAuditEvent) (func(), error)) (*domain.RefreshToken, func(), error) {
	return newRT, r.onCommit, nil
}

type f09ExternalTxUserRepo struct {
	*stubF1UserRepo
	onCommit func()
}

func (r *f09ExternalTxUserRepo) LinkUserIdentityAtomic(_ context.Context, _ uuid.UUID, _, _, _, _ string, _ func(context.Context, pgx.Tx) (func(), error)) (func(), error) {
	return r.onCommit, nil
}

func (r *f09ExternalTxUserRepo) MergeUserIdentityAtomic(_ context.Context, _, _ uuid.UUID, _, _, _ string, _ func(context.Context, pgx.Tx) (func(), error)) (func(), error) {
	return r.onCommit, nil
}

func TestF09_ServiceFailsClosedOnUnownedExternalTxCallback(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New()
	now := time.Now()

	t.Run("IssueSessionWithClient and RotateRefreshTokenWithClient fail closed when repo returns pending onCommit", func(t *testing.T) {
		called := false
		memRT := newMemoryRefreshTokenRepo()
		rtRepo := &f09ExternalTxRefreshRepo{
			memoryRefreshTokenRepo: memRT,
			onCommit:               func() { called = true },
		}
		userRepo := newStubF1UserRepo()
		user := &domain.User{ID: uid, Role: domain.RoleOwner, TokenVersion: 1}
		userRepo.byID[uid] = user

		// Seed a refresh token for RotateRefreshTokenWithClient preflight lookup.
		plainTok := "f09-test-refresh-token"
		_ = memRT.StoreRefreshToken(ctx, &domain.RefreshToken{
			ID:        uuid.New(),
			UserID:    uid,
			FamilyID:  uuid.New(),
			TokenHash: HashRefreshToken(plainTok),
			ExpiresAt: now.Add(time.Hour),
		})

		svc := NewService(nil, userRepo, nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetAtomicAudit(&stubAtomicAudit{})
		svc.SetRefreshTokenRepo(rtRepo)

		if _, _, err := svc.IssueSessionWithClient(ctx, user, "ua", "127.0.0.1"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("IssueSessionWithClient: want ErrAtomicAuditUnavailable, got %v", err)
		}
		if called {
			t.Fatal("F-09 violation: IssueSessionWithClient executed unowned onCommit")
		}

		if _, _, _, err := svc.RotateRefreshTokenWithClient(ctx, plainTok, "ua", "127.0.0.1"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("RotateRefreshTokenWithClient: want ErrAtomicAuditUnavailable, got %v", err)
		}
		if called {
			t.Fatal("F-09 violation: RotateRefreshTokenWithClient executed unowned onCommit")
		}
	})

	t.Run("LinkIdentity and MergeIdentity fail closed when repo returns pending onCommit", func(t *testing.T) {
		called := false
		base := newStubF1UserRepo()
		u := &domain.User{ID: uid, Role: domain.RoleOwner, TokenVersion: 1}
		base.byID[uid] = u
		base.byFirebaseUID["primary-uid"] = u

		repo := &f09ExternalTxUserRepo{
			stubF1UserRepo: base,
			onCommit:       func() { called = true },
		}
		fb := &stubFixesFirebaseVerifier{
			identities: map[string]FirebaseIdentity{
				"primary-tok":   {UID: "primary-uid", AuthTime: now, ProjectID: "proj"},
				"secondary-tok": {UID: "secondary-uid", AuthTime: now, ProjectID: "proj"},
			},
		}
		svc := NewService(nil, repo, nil, nil, nil, "otp-secret-32-chars-minimum-len", "jwt-secret-32-chars-minimum-len")
		svc.SetFirebaseVerifier(fb)
		svc.SetAtomicAudit(&stubAtomicAudit{})

		if err := svc.LinkIdentity(ctx, uid, "secondary-tok"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("LinkIdentity: want ErrAtomicAuditUnavailable, got %v", err)
		}
		if called {
			t.Fatal("F-09 violation: LinkIdentity executed unowned onCommit")
		}

		if err := svc.MergeIdentity(ctx, uid, "primary-tok", "secondary-tok"); !errors.Is(err, ErrAtomicAuditUnavailable) {
			t.Fatalf("MergeIdentity: want ErrAtomicAuditUnavailable, got %v", err)
		}
		if called {
			t.Fatal("F-09 violation: MergeIdentity executed unowned onCommit")
		}
	})
}
