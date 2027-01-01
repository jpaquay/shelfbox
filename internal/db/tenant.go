package db

import (
	"context"
	"strings"
)

// DefaultUserID is used in single-user local/SQLite deployments without authentication.
const DefaultUserID = "default"

type userIDContextKey struct{}

// WithUserID binds a tenant/user UID to ctx for multi-user storage scoping.
func WithUserID(ctx context.Context, uid string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, userIDContextKey{}, strings.TrimSpace(uid))
}

// UserIDFromContext extracts the tenant/user UID from ctx, or empty string if unset.
func UserIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(userIDContextKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
