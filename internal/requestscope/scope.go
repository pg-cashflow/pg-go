package requestscope

import (
	"context"

	"github.com/google/uuid"
)

type contextKey struct{}
type userContextKey struct{}

var (
	propertyKey = contextKey{}
	userKey     = userContextKey{}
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
