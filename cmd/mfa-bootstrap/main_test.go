package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
	"github.com/pg-cashflow/pg-go/internal/postgres"
)

type stubVerifier struct {
	tokens map[string]auth.FirebaseIdentity
	err    error
}

func (s stubVerifier) IdentityFromIDToken(_ context.Context, tok string) (auth.FirebaseIdentity, error) {
	if s.err != nil {
		return auth.FirebaseIdentity{}, s.err
	}
	ident, ok := s.tokens[tok]
	if !ok {
		return auth.FirebaseIdentity{}, errors.New("invalid or revoked token")
	}
	return ident, nil
}

type stubAdminLookup struct {
	err    error
	admins map[string]struct {
		id     uuid.UUID
		email  string
		role   domain.Role
		active bool
	}
}

func (l stubAdminLookup) LookupActiveAdminByUID(_ context.Context, uid string) (uuid.UUID, string, domain.Role, bool, error) {
	if l.err != nil {
		return uuid.Nil, "", "", false, l.err
	}
	a, ok := l.admins[uid]
	if !ok {
		return uuid.Nil, "", "", false, postgres.ErrAdminIdentityNotFound
	}
	return a.id, a.email, a.role, a.active, nil
}

func TestValidateTargetAndAuthorize(t *testing.T) {
	now := time.Now().UTC()
	allowlist := map[string]bool{
		"ops1@example.com": true,
		"ops2@example.com": true,
	}
	verifier := stubVerifier{
		tokens: map[string]auth.FirebaseIdentity{
			"tok-ops1":        {UID: "uid-ops1", Email: "ops1@example.com", EmailVerified: true, AuthTime: now.Add(-1 * time.Minute)},
			"tok-ops2":        {UID: "uid-ops2", Email: "ops2@example.com", EmailVerified: true, AuthTime: now.Add(-2 * time.Minute)},
			"tok-unreg":       {UID: "uid-unreg", Email: "ops1@example.com", EmailVerified: true, AuthTime: now.Add(-1 * time.Minute)},
			"tok-stale":       {UID: "uid-ops1", Email: "ops1@example.com", EmailVerified: true, AuthTime: now.Add(-10 * time.Minute)},
			"tok-unverified":  {UID: "uid-ops1", Email: "ops1@example.com", EmailVerified: false, AuthTime: now.Add(-1 * time.Minute)},
			"tok-nonadmin":    {UID: "uid-other", Email: "other@example.com", EmailVerified: true, AuthTime: now.Add(-1 * time.Minute)},
			"tok-owner-appro": {UID: "uid-owner", Email: "ops2@example.com", EmailVerified: true, AuthTime: now.Add(-1 * time.Minute)},
		},
	}
	admins := stubAdminLookup{
		admins: map[string]struct {
			id     uuid.UUID
			email  string
			role   domain.Role
			active bool
		}{
			"uid-ops1":  {id: uuid.New(), email: "ops1@example.com", role: domain.RolePlatformOps, active: true},
			"uid-ops2":  {id: uuid.New(), email: "ops2@example.com", role: domain.RolePlatformOps, active: true},
			"uid-owner": {id: uuid.New(), email: "ops2@example.com", role: domain.RoleOwner, active: true},
		},
	}

	t.Run("rejects manager target in CLI", func(t *testing.T) {
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleManager, verifier, admins, "tok-ops1", "", allowlist, false, now); err == nil {
			t.Fatalf("expected manager CLI target to be rejected")
		}
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleManager, verifier, admins, "tok-ops1", "", allowlist, true, now); err == nil {
			t.Fatalf("expected manager CLI target to be rejected even with initial-owner flag")
		}
	})

	t.Run("rejects stale auth_time (>5m)", func(t *testing.T) {
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-stale", "", allowlist, false, now); err == nil {
			t.Fatalf("expected stale auth_time to fail")
		}
	})

	t.Run("rejects unverified email", func(t *testing.T) {
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-unverified", "", allowlist, false, now); err == nil {
			t.Fatalf("expected unverified email to fail")
		}
	})

	t.Run("rejects non-allowlisted admin", func(t *testing.T) {
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-nonadmin", "", allowlist, false, now); err == nil {
			t.Fatalf("expected non-allowlisted email to fail")
		}
	})

	t.Run("rejects repeated UID for platform_ops two-person approval", func(t *testing.T) {
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RolePlatformOps, verifier, admins, "tok-ops1", "tok-ops1", allowlist, false, now); err == nil {
			t.Fatalf("expected repeated UID to fail")
		}
	})

	t.Run("rejects non-platform_ops approver", func(t *testing.T) {
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RolePlatformOps, verifier, admins, "tok-ops1", "tok-owner-appro", allowlist, false, now); err == nil {
			t.Fatalf("expected non-platform_ops approver to fail")
		}
	})

	t.Run("accepts two distinct platform_ops admins", func(t *testing.T) {
		iss, app, usedInit, err := validateTargetAndAuthorize(context.Background(), domain.RolePlatformOps, verifier, admins, "tok-ops1", "tok-ops2", allowlist, false, now)
		if err != nil {
			t.Fatalf("expected valid two-person approval, got: %v", err)
		}
		if usedInit {
			t.Fatalf("did not expect initial-owner exception for platform_ops")
		}
		if iss.UID != "uid-ops1" || app == nil || app.UID != "uid-ops2" {
			t.Fatalf("unexpected issuer/approver: %+v %+v", iss, app)
		}
	})

	t.Run("C2-AUTH-01-E-FAILOPEN: missing identity rejected without flag, allowed only for owner with flag", func(t *testing.T) {
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-unreg", "", allowlist, false, now); err == nil {
			t.Fatalf("expected unregistered identity to be rejected when -allow-initial-owner-bootstrap is false")
		}
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RolePlatformOps, verifier, admins, "tok-unreg", "tok-ops2", allowlist, true, now); err == nil {
			t.Fatalf("expected -allow-initial-owner-bootstrap to be rejected for platform_ops")
		}
		iss, _, usedInit, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-unreg", "", allowlist, true, now)
		if err != nil {
			t.Fatalf("expected unregistered allowlisted admin with explicit flag for owner to pass CLI check, got: %v", err)
		}
		if !usedInit {
			t.Fatalf("expected usedInitialOwnerException=true for unregistered initial owner")
		}
		if iss.UID != "uid-unreg" {
			t.Fatalf("unexpected issuer UID: %s", iss.UID)
		}
	})

	t.Run("C2-AUTH-01-INITIAL-02: registered issuer does not activate initial-owner exception even when flag is set", func(t *testing.T) {
		iss, _, usedInit, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-ops1", "", allowlist, true, now)
		if err != nil {
			t.Fatalf("expected registered issuer to succeed, got: %v", err)
		}
		if usedInit {
			t.Fatalf("expected usedInitialOwnerException=false for registered issuer even with flag=true")
		}
		if iss.UID != "uid-ops1" {
			t.Fatalf("unexpected issuer UID: %s", iss.UID)
		}
	})

	t.Run("C2-AUTH-01-E-FAILOPEN: database timeout or permission error always fails closed even with flag", func(t *testing.T) {
		timeoutLookup := stubAdminLookup{err: context.DeadlineExceeded}
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, timeoutLookup, "tok-unreg", "", allowlist, true, now); err == nil {
			t.Fatalf("expected database timeout to fail closed")
		}
		permLookup := stubAdminLookup{err: errors.New("permission denied for function mfa_lookup_admin_by_firebase_uid")}
		if _, _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, permLookup, "tok-unreg", "", allowlist, true, now); err == nil {
			t.Fatalf("expected database permission error to fail closed")
		}
	})
}

type stubTokenStore struct {
	revokedIDs   []uuid.UUID
	revokeResult bool
	revokeErr    error
	auditErr     error
	audits       []struct {
		tokenID  uuid.UUID
		method   string
		outcome  string
		revState string
	}
}

func (s *stubTokenStore) RevokeAdminBootstrapToken(_ context.Context, tokenID uuid.UUID, _ string) (bool, error) {
	s.revokedIDs = append(s.revokedIDs, tokenID)
	return s.revokeResult, s.revokeErr
}

func (s *stubTokenStore) RecordBootstrapDeliveryAudit(_ context.Context, tokenID uuid.UUID, deliveryMethod, deliveryOutcome, revocationOutcome string) error {
	s.audits = append(s.audits, struct {
		tokenID  uuid.UUID
		method   string
		outcome  string
		revState string
	}{
		tokenID:  tokenID,
		method:   deliveryMethod,
		outcome:  deliveryOutcome,
		revState: revocationOutcome,
	})
	return s.auditErr
}

func TestResolveDeliveryMethod(t *testing.T) {
	if _, _, err := resolveDeliveryMethod("", false); err == nil {
		t.Fatalf("expected missing delivery flag to fail")
	}
	if _, _, err := resolveDeliveryMethod("out.txt", true); err == nil {
		t.Fatalf("expected mutually exclusive delivery flags to fail")
	}
	m, p, err := resolveDeliveryMethod("  out.txt ", false)
	if err != nil || m != deliveryFile || p != "out.txt" {
		t.Fatalf("unexpected file delivery resolution: method=%q path=%q err=%v", m, p, err)
	}
	m, _, err = resolveDeliveryMethod("", true)
	if err != nil || m != deliveryInteractive {
		t.Fatalf("unexpected interactive resolution: method=%q err=%v", m, err)
	}
}

func TestDeliverSecretFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "bootstrap.tok")

	if err := deliverSecretFile(target, "secret-token-123"); err != nil {
		t.Fatalf("deliverSecretFile failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read delivered file: %v", err)
	}
	if string(got) != "secret-token-123" {
		t.Fatalf("unexpected file contents: %q", string(got))
	}

	// Existing file must be rejected.
	if err := deliverSecretFile(target, "another-token"); err == nil {
		t.Fatalf("expected existing output file to be rejected")
	}

	// Existing symlink must be rejected (if OS allows symlink creation).
	symPath := filepath.Join(dir, "link.tok")
	if err := os.Symlink(filepath.Join(dir, "nonexistent.tok"), symPath); err == nil {
		if err := deliverSecretFile(symPath, "token"); err == nil {
			t.Fatalf("expected existing symlink to be rejected")
		}
	}
}

func TestDeliverWithRevocation_Crisis(t *testing.T) {
	tokenID := uuid.New()
	plain := "super-secret-bootstrap-token"

	t.Run("revokes and audits on delivery failure without leaking token", func(t *testing.T) {
		store := &stubTokenStore{revokeResult: true}
		var alerts []string
		err := deliverWithRevocation(
			context.Background(),
			store,
			tokenID,
			deliveryFile,
			"bad.tok",
			plain,
			func(deliveryMethod, string, string) error {
				return errors.New("disk full")
			},
			func(format string, args ...any) {
				alerts = append(alerts, format)
			},
		)
		if err == nil {
			t.Fatalf("expected delivery error")
		}
		if strings.Contains(err.Error(), plain) {
			t.Fatalf("error leaked plaintext token")
		}
		if len(store.revokedIDs) != 1 || store.revokedIDs[0] != tokenID {
			t.Fatalf("expected token %s to be revoked, got %+v", tokenID, store.revokedIDs)
		}
		if len(store.audits) != 1 || store.audits[0].outcome != "failure" || store.audits[0].revState != "revoked" {
			t.Fatalf("unexpected audit record: %+v", store.audits)
		}
		if len(alerts) != 0 {
			t.Fatalf("did not expect critical alert when revocation succeeded")
		}
	})

	t.Run("emits critical alert when both delivery and revocation fail", func(t *testing.T) {
		store := &stubTokenStore{revokeResult: false, revokeErr: errors.New("db down")}
		var alerts []string
		err := deliverWithRevocation(
			context.Background(),
			store,
			tokenID,
			deliveryInteractive,
			"",
			plain,
			func(deliveryMethod, string, string) error {
				return errors.New("no tty")
			},
			func(format string, args ...any) {
				alerts = append(alerts, format)
			},
		)
		if err == nil {
			t.Fatalf("expected delivery error")
		}
		if len(alerts) != 1 {
			t.Fatalf("expected 1 critical alert, got %d", len(alerts))
		}
		if len(store.audits) != 1 || store.audits[0].revState != "revocation_failed" {
			t.Fatalf("unexpected audit record: %+v", store.audits)
		}
	})

	t.Run("records success audit on successful delivery", func(t *testing.T) {
		store := &stubTokenStore{}
		err := deliverWithRevocation(
			context.Background(),
			store,
			tokenID,
			deliveryFile,
			"ok.tok",
			plain,
			func(deliveryMethod, string, string) error {
				return nil
			},
			nil,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(store.revokedIDs) != 0 {
			t.Fatalf("did not expect revocation on success")
		}
		if len(store.audits) != 1 || store.audits[0].outcome != "success" {
			t.Fatalf("unexpected audit record: %+v", store.audits)
		}
	})

	t.Run("does not revoke delivered token when audit persistence fails", func(t *testing.T) {
		store := &stubTokenStore{auditErr: errors.New("audit write timeout")}
		var alerts []string
		err := deliverWithRevocation(
			context.Background(),
			store,
			tokenID,
			deliveryFile,
			"ok.tok",
			plain,
			func(deliveryMethod, string, string) error {
				return nil
			},
			func(format string, args ...any) {
				alerts = append(alerts, format)
			},
		)
		if !errors.Is(err, ErrDeliveryAuditFailed) {
			t.Fatalf("expected ErrDeliveryAuditFailed, got: %v", err)
		}
		if len(store.revokedIDs) != 0 {
			t.Fatalf("must NOT revoke delivered token on audit failure, got revocations: %+v", store.revokedIDs)
		}
		if len(alerts) != 1 {
			t.Fatalf("expected 1 critical alert on audit failure, got %d", len(alerts))
		}
	})

	t.Run("alerts when both delivery and delivery-failure audit fail", func(t *testing.T) {
		store := &stubTokenStore{revokeResult: true, auditErr: errors.New("audit write timeout")}
		var alerts []string
		err := deliverWithRevocation(
			context.Background(),
			store,
			tokenID,
			deliveryFile,
			"bad.tok",
			plain,
			func(deliveryMethod, string, string) error {
				return errors.New("disk full")
			},
			func(format string, args ...any) {
				alerts = append(alerts, format)
			},
		)
		if err == nil || errors.Is(err, ErrDeliveryAuditFailed) {
			t.Fatalf("expected delivery error, got: %v", err)
		}
		if len(store.revokedIDs) != 1 {
			t.Fatalf("expected revocation on delivery failure")
		}
		if len(alerts) != 1 {
			t.Fatalf("expected 1 critical alert for failed audit persistence, got %d", len(alerts))
		}
	})
}

func TestRequireExplicitMaintDBURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/pg_app")
	t.Setenv("DATABASE_MAINT_URL", "")
	if _, err := requireExplicitMaintDBURL(); err == nil {
		t.Fatalf("expected empty DATABASE_MAINT_URL to fail even when DATABASE_URL is set")
	}

	t.Setenv("DATABASE_MAINT_URL", "postgres://pgapp_maint:pass@localhost:5432/pg_maint")
	got, err := requireExplicitMaintDBURL()
	if err != nil || got != "postgres://pgapp_maint:pass@localhost:5432/pg_maint" {
		t.Fatalf("unexpected result: got=%q err=%v", got, err)
	}
}
