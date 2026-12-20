package auth

import (
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/pg-cashflow/pg-go/internal/domain"
)

// DefaultTokenVersion matches users.token_version DEFAULT 1.
const DefaultTokenVersion = 1

// Claims are embedded in JWTs issued after successful OTP verification.
type Claims struct {
	UserID       uuid.UUID   `json:"user_id"`
	Role         domain.Role `json:"role"`
	TenantID     *uuid.UUID  `json:"tenant_id,omitempty"`
	PropertyID   *uuid.UUID  `json:"property_id,omitempty"`
	TokenVersion int         `json:"token_version"`
	FamilyID     *uuid.UUID  `json:"family_id,omitempty"`
	MFARequired  bool        `json:"mfa_required,omitempty"`
	MFAVerified  bool        `json:"mfa_verified,omitempty"`
	jwt.RegisteredClaims
}

// RequiresGlobalMFA reports whether role requires mandatory TOTP step-up authentication
// on all protected routes (Owner and Platform Operations).
func RequiresGlobalMFA(role domain.Role) bool {
	switch role {
	case domain.RoleOwner, domain.RolePlatformOps:
		return true
	default:
		return false
	}
}

// CanEnrollMFA reports whether role is permitted to enroll and verify TOTP MFA
// (Owner, Manager for sensitive capabilities, and Platform Operations).
func CanEnrollMFA(role domain.Role) bool {
	switch role {
	case domain.RoleOwner, domain.RoleManager, domain.RolePlatformOps:
		return true
	default:
		return false
	}
}

// IsPrivilegedRole reports whether role requires mandatory global TOTP step-up authentication.
// Managers are excluded from global MFA (A2-04) and instead require route-level step-up
// elevation on sensitive capabilities.
func IsPrivilegedRole(role domain.Role) bool {
	return RequiresGlobalMFA(role)
}

func tokenVersionOf(user *domain.User) int {
	if user == nil || user.TokenVersion < DefaultTokenVersion {
		return DefaultTokenVersion
	}
	return user.TokenVersion
}

const (
	// JWTIssuer and JWTAudience bind access tokens to this API; VerifyToken enforces both.
	JWTIssuer   = "pg-cashflow"
	JWTAudience = "pg-cashflow-api"

	AccessTokenTTL                  = 15 * time.Minute
	ManagerSensitiveMFAElevationTTL = 15 * time.Minute
	RefreshTokenTTL                 = 30 * 24 * time.Hour
)

func issueTokenWithTTLAndMFA(secret string, user *domain.User, ttl time.Duration, mfaRequired, mfaVerified bool, familyID ...*uuid.UUID) (string, error) {
	now := time.Now().UTC()
	var famID *uuid.UUID
	if len(familyID) > 0 {
		famID = familyID[0]
	}
	claims := Claims{
		UserID:       user.ID,
		Role:         user.Role,
		TenantID:     user.TenantID,
		PropertyID:   user.PropertyID,
		TokenVersion: tokenVersionOf(user),
		FamilyID:     famID,
		MFARequired:  mfaRequired,
		MFAVerified:  mfaVerified,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.New().String(),
			Subject:   user.ID.String(),
			Issuer:    JWTIssuer,
			Audience:  jwt.ClaimStrings{JWTAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(secret))
	if err != nil {
		return "", fmt.Errorf("sign token: %w", err)
	}
	return signed, nil
}

func issueTokenWithTTL(secret string, user *domain.User, ttl time.Duration, familyID ...*uuid.UUID) (string, error) {
	return issueTokenWithTTLAndMFA(secret, user, ttl, false, false, familyID...)
}

// IssueRestrictedPreMFAAccessToken creates a restricted 15-minute access token for a privileged user
// who has passed first-factor authentication but has not yet completed TOTP verification.
func IssueRestrictedPreMFAAccessToken(secret string, user *domain.User, familyID *uuid.UUID) (string, error) {
	return issueTokenWithTTLAndMFA(secret, user, AccessTokenTTL, true, false, familyID)
}

// IssuePrivilegedAccessToken creates a 15-minute access token for a privileged user whose session family
// has completed TOTP (or recovery-code) MFA verification.
func IssuePrivilegedAccessToken(secret string, user *domain.User, familyID *uuid.UUID) (string, error) {
	return issueTokenWithTTLAndMFA(secret, user, AccessTokenTTL, false, true, familyID)
}

// IssueAccessToken creates a signed JWT with a 15-minute TTL.
func IssueAccessToken(secret string, user *domain.User) (string, error) {
	return issueTokenWithTTL(secret, user, AccessTokenTTL)
}

// IssueAccessTokenWithFamily creates a signed JWT with a 15-minute TTL and binds it to a refresh token family.
func IssueAccessTokenWithFamily(secret string, user *domain.User, familyID *uuid.UUID) (string, error) {
	return issueTokenWithTTL(secret, user, AccessTokenTTL, familyID)
}

// IssueToken issues a 15-minute access token.
// Deprecated: Use IssueAccessToken or IssueAccessTokenWithFamily.
// Retained as an alias to enforce 15-minute TTL globally across legacy test callers.
func IssueToken(secret string, user *domain.User) (string, error) {
	return IssueAccessToken(secret, user)
}

// VerifyToken parses and validates a JWT, returning its claims.
// Hardened with strict HS256 method allowlisting and mandatory expiration check.
func VerifyToken(secret, tokenString string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(
		tokenString,
		&Claims{},
		func(t *jwt.Token) (any, error) {
			if t.Method != jwt.SigningMethodHS256 {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			return []byte(secret), nil
		},
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(JWTIssuer),
		jwt.WithAudience(JWTAudience),
	)
	if err != nil {
		return nil, fmt.Errorf("parse token: %w", err)
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid token claims")
	}
	if claims.ExpiresAt == nil {
		return nil, fmt.Errorf("token missing exp claim")
	}
	return claims, nil
}
