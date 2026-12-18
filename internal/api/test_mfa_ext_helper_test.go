package api_test

import (
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/auth"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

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
