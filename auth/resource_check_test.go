package auth

import (
	"context"
	"errors"
	"slices"
	"testing"

	"scenery.sh/internal/appsdk"
)

type authzTestHost struct {
	appsdk.Host
	checkFn  func(ctx context.Context, policy, resourceID string) (bool, error)
	filterFn func(ctx context.Context, policy string, resourceIDs []string) ([]string, error)
}

func (h authzTestHost) CheckAuthzResource(ctx context.Context, policy, resourceID string) (bool, error) {
	return h.checkFn(ctx, policy, resourceID)
}

func (h authzTestHost) FilterAuthzResources(ctx context.Context, policy string, resourceIDs []string) ([]string, error) {
	return h.filterFn(ctx, policy, resourceIDs)
}

func TestCheckAndFilterResourcesDelegateToHost(t *testing.T) {
	previous := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(previous) })

	appsdk.RegisterHost(nil)
	if _, err := CheckResource(context.Background(), "project_viewer", "p-1"); !errors.Is(err, appsdk.ErrNoHost) {
		t.Fatalf("expected ErrNoHost without linked runtime, got %v", err)
	}
	if _, err := FilterResources(context.Background(), "project_viewer", []string{"p-1"}); !errors.Is(err, appsdk.ErrNoHost) {
		t.Fatalf("expected ErrNoHost without linked runtime, got %v", err)
	}

	if _, err := CheckResource(context.Background(), "", "p-1"); err == nil {
		t.Fatal("expected error for empty policy")
	}
	if allowed, err := CheckResource(context.Background(), "project_viewer", "  "); err != nil || allowed {
		t.Fatalf("expected (false, nil) for empty resourceID, got (%v, %v)", allowed, err)
	}
	if allowed, err := FilterResources(context.Background(), "project_viewer", nil); err != nil || len(allowed) != 0 {
		t.Fatalf("expected (nil, nil) for empty resourceIDs, got (%v, %v)", allowed, err)
	}

	appsdk.RegisterHost(authzTestHost{
		checkFn: func(_ context.Context, policy, resourceID string) (bool, error) {
			return policy == "project_viewer" && resourceID == "p-1", nil
		},
		filterFn: func(_ context.Context, policy string, resourceIDs []string) ([]string, error) {
			if policy != "site_id_viewer" {
				return nil, errors.New("unexpected policy")
			}
			var out []string
			for _, id := range resourceIDs {
				if id != "s-denied" {
					out = append(out, id)
				}
			}
			return out, nil
		},
	})

	ok, err := CheckResource(context.Background(), " project_viewer ", " p-1 ")
	if err != nil || !ok {
		t.Fatalf("expected allowed=true, got (%v, %v)", ok, err)
	}
	filtered, err := FilterResources(context.Background(), "site_id_viewer", []string{"s-1", "s-denied", "s-2"})
	if err != nil || !slices.Equal(filtered, []string{"s-1", "s-2"}) {
		t.Fatalf("expected [s-1 s-2], got (%v, %v)", filtered, err)
	}
}
