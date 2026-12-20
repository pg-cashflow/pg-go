package api

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// elevatedManagerSessionStore wraps an auth.SessionStore to simulate live,
// database-verified TOTP step-up elevation for specific session family IDs.
// Unlisted family IDs return false so negative MFA tests remain strict.
type elevatedManagerSessionStore struct {
	auth.SessionStore
	elevated map[uuid.UUID]bool
}

func (s *elevatedManagerSessionStore) IsFamilyActive(_ context.Context, familyID uuid.UUID) (bool, error) {
	return s.elevated[familyID], nil
}

func (s *elevatedManagerSessionStore) IsFamilyMFAElevated(_ context.Context, _, familyID uuid.UUID) (bool, error) {
	return s.elevated[familyID], nil
}

func (s *elevatedManagerSessionStore) IsFamilyMFAElevatedWithin(_ context.Context, _, familyID uuid.UUID, _ time.Duration) (bool, error) {
	return s.elevated[familyID], nil
}

func issueTestToken(secret string, user *domain.User, familyID ...*uuid.UUID) (string, error) {
	var fam *uuid.UUID
	if len(familyID) > 0 {
		fam = familyID[0]
	}
	if user != nil && auth.IsPrivilegedRole(user.Role) {
		return auth.IssuePrivilegedAccessToken(secret, user, fam)
	}
	if fam != nil {
		return auth.IssueAccessTokenWithFamily(secret, user, fam)
	}
	return auth.IssueAccessToken(secret, user)
}
