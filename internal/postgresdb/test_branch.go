package postgresdb

import (
	"context"
	"strings"
)

type testBranchURLKey struct{}

// WithTestBranchURL binds a development/test PostgreSQL database URL override
// onto ctx so datasource.SQL handles route queries for that request into the
// isolated test branch database without touching the default database.
func WithTestBranchURL(ctx context.Context, rawURL string) context.Context {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, testBranchURLKey{}, trimmed)
}

// TestBranchURLFromContext returns the active test branch database base URL,
// or empty string when no branch override is active on ctx.
func TestBranchURLFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	raw, _ := ctx.Value(testBranchURLKey{}).(string)
	return raw
}
