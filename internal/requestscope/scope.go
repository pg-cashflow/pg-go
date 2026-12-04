package requestscope

import (
	"context"

	"github.com/google/uuid"
)

type contextKey struct{}
type userContextKey struct{}
type tenantContextKey struct{}
type roleContextKey struct{}

var (
	propertyKey = contextKey{}
	userKey     = userContextKey{}
	tenantKey   = tenantContextKey{}
	roleKey     = roleContextKey{}
)

// WithPropertyID returns a new context with the given propertyID attached.
func WithPropertyID(ctx context.Context, propertyID uuid.UUID) context.Context {
	return context.WithValue(ctx, propertyKey, propertyID)
}

// PropertyIDFromContext returns the propertyID from the context if present.
func PropertyIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	val := ctx.Value(propertyKey)
	if val == nil {
		return uuid.Nil, false
	}
	id, ok := val.(uuid.UUID)
	if !ok || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

// WithUserID returns a new context with the given verified userID attached.
func WithUserID(ctx context.Context, userID uuid.UUID) context.Context {
	return context.WithValue(ctx, userKey, userID)
}

// UserIDFromContext returns the verified userID from the context if present.
func UserIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	val := ctx.Value(userKey)
	if val == nil {
		return uuid.Nil, false
	}
	id, ok := val.(uuid.UUID)
	if !ok || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

// WithTenantID returns a new context with the given verified tenantID attached.
func WithTenantID(ctx context.Context, tenantID uuid.UUID) context.Context {
	return context.WithValue(ctx, tenantKey, tenantID)
}

// TenantIDFromContext returns the verified tenantID from the context if present.
func TenantIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	val := ctx.Value(tenantKey)
	if val == nil {
		return uuid.Nil, false
	}
	id, ok := val.(uuid.UUID)
	if !ok || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

// WithRole returns a new context with the given verified role attached.
func WithRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, roleKey, role)
}

// RoleFromContext returns the verified role from the context if present.
func RoleFromContext(ctx context.Context) (string, bool) {
	val := ctx.Value(roleKey)
	if val == nil {
		return "", false
	}
	role, ok := val.(string)
	if !ok || role == "" {
		return "", false
	}
	return role, true
}
