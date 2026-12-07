package auth

import (
	"context"
	"strings"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

// CheckResource evaluates a declarative authorization check policy (by policy
// name such as "project_viewer" or full address such as
// "app/authorization/project_viewer") for resourceID against the current
// request's authenticated principal via the Scenery Host's shared authz cache.
func CheckResource(ctx context.Context, policy, resourceID string) (bool, error) {
	policy = strings.TrimSpace(policy)
	if policy == "" {
		return false, errs.B().Code(errs.InvalidArgument).Msg("authorization policy is required").Err()
	}
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return false, nil
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return false, appsdk.ErrNoHost
	}
	return host.CheckAuthzResource(ctx, policy, resourceID)
}

// FilterResources evaluates a declarative authorization check policy across
// resourceIDs via the Scenery Host's shared authz cache and returns the allowed
// IDs preserving input order (with duplicates removed).
func FilterResources(ctx context.Context, policy string, resourceIDs []string) ([]string, error) {
	policy = strings.TrimSpace(policy)
	if policy == "" {
		return nil, errs.B().Code(errs.InvalidArgument).Msg("authorization policy is required").Err()
	}
	if len(resourceIDs) == 0 {
		return nil, nil
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return nil, appsdk.ErrNoHost
	}
	return host.FilterAuthzResources(ctx, policy, resourceIDs)
}
