package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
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
	admins map[string]struct {
		id     uuid.UUID
		email  string
		role   domain.Role
		active bool
	}
}

func (l stubAdminLookup) LookupActiveAdminByUID(_ context.Context, uid string) (uuid.UUID, string, domain.Role, bool, error) {
	a, ok := l.admins[uid]
	if !ok {
		return uuid.Nil, "", "", false, errors.New("not found")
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
		if _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleManager, verifier, admins, "tok-ops1", "", allowlist, now); err == nil {
			t.Fatalf("expected manager CLI target to be rejected")
		}
	})

	t.Run("rejects stale auth_time (>5m)", func(t *testing.T) {
		if _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-stale", "", allowlist, now); err == nil {
			t.Fatalf("expected stale auth_time to fail")
		}
	})

	t.Run("rejects unverified email", func(t *testing.T) {
		if _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-unverified", "", allowlist, now); err == nil {
			t.Fatalf("expected unverified email to fail")
		}
	})

	t.Run("rejects non-allowlisted admin", func(t *testing.T) {
		if _, _, err := validateTargetAndAuthorize(context.Background(), domain.RoleOwner, verifier, admins, "tok-nonadmin", "", allowlist, now); err == nil {
			t.Fatalf("expected non-allowlisted email to fail")
		}
	})

	t.Run("rejects repeated UID for platform_ops two-person approval", func(t *testing.T) {
		if _, _, err := validateTargetAndAuthorize(context.Background(), domain.RolePlatformOps, verifier, admins, "tok-ops1", "tok-ops1", allowlist, now); err == nil {
			t.Fatalf("expected repeated UID to fail")
		}
	})

	t.Run("rejects non-platform_ops approver", func(t *testing.T) {
		if _, _, err := validateTargetAndAuthorize(context.Background(), domain.RolePlatformOps, verifier, admins, "tok-ops1", "tok-owner-appro", allowlist, now); err == nil {
			t.Fatalf("expected non-platform_ops approver to fail")
		}
	})

	t.Run("accepts two distinct platform_ops admins", func(t *testing.T) {
		iss, app, err := validateTargetAndAuthorize(context.Background(), domain.RolePlatformOps, verifier, admins, "tok-ops1", "tok-ops2", allowlist, now)
		if err != nil {
			t.Fatalf("expected valid two-person approval, got: %v", err)
		}
		if iss.UID != "uid-ops1" || app == nil || app.UID != "uid-ops2" {
			t.Fatalf("unexpected issuer/approver: %+v %+v", iss, app)
		}
	})
}
