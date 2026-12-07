package compiler

import "testing"

func TestCrossModuleSharedTypesAndAuthorizationCheckValidation(t *testing.T) {
	resources := []Resource{
		{Address: "app/record/pagination", Module: "app", Name: "pagination", Kind: "scenery.record", Spec: map[string]any{
			"field": []any{map[string]any{"name": "limit", "type": map[string]any{"$ref": "int32"}}},
		}},
		{Address: "shared/record/money", Module: "shared", Name: "money", Kind: "scenery.record", Spec: map[string]any{
			"field": []any{map[string]any{"name": "cents", "type": map[string]any{"$ref": "int64"}}},
		}},
		{Address: "orders/record/list_in", Module: "orders", Name: "list_in", Kind: "scenery.record", Spec: map[string]any{
			"field": []any{
				map[string]any{"name": "page", "type": map[string]any{"$ref": "record.pagination"}},
				map[string]any{"name": "total", "type": map[string]any{"$ref": "module.shared.record.money"}},
			},
		}},
		{Address: "projects/operation/check_access", Module: "projects", Name: "check_access", Kind: "scenery.operation", Spec: map[string]any{
			"input": map[string]any{"$ref": "std.type.unit"},
		}},
		{Address: "orders/authorization/project_member", Module: "orders", Name: "project_member", Kind: "scenery.authorization", Spec: map[string]any{
			"strategy": "all_must_allow",
			"rule":     []any{map[string]any{"name": "signed_in", "allow": map[string]any{"$expression": "principal.authenticated"}}},
			"check": map[string]any{
				"operation":     map[string]any{"$ref": "projects/operation/check_access"},
				"resource_key":  "input.project_id",
				"action":        "read",
				"cache_ttl":     "30s",
				"invalidate_on": []any{"project.membership_changed"},
			},
		}},
	}
	if diags := validateTypeSystem(resources); len(diags) > 0 {
		t.Fatalf("expected cross-module and root shared types to validate, got %+v", diags)
	}
	if diags := validateSecurityResources(resources); len(diags) > 0 {
		t.Fatalf("expected valid authorization.check to pass, got %+v", diags)
	}

	// Invalid check TTL (> 5m) and invalid resource_key must report SCN4108.
	bad := append([]Resource(nil), resources...)
	bad[4].Spec = map[string]any{
		"strategy": "all_must_allow",
		"check": map[string]any{
			"operation":    map[string]any{"$ref": "projects/operation/check_access"},
			"resource_key": "project_id",
			"cache_ttl":    "10m",
		},
	}
	diags := validateSecurityResources(bad)
	if !hasDiagnostic(diags, "SCN4108") {
		t.Fatalf("expected SCN4108 for invalid authorization.check, got %+v", diags)
	}

	// Subscriptions and schedules cannot use authorization.check.
	withSub := append([]Resource(nil), resources...)
	withSub = append(withSub, Resource{
		Address: "orders/subscription/on_evt",
		Module:  "orders",
		Name:    "on_evt",
		Kind:    "scenery.subscription",
		Spec:    map[string]any{"invoke": map[string]any{"authorization": map[string]any{"$ref": "orders/authorization/project_member"}}},
	})
	if diags := validateSecurityResources(withSub); !hasDiagnostic(diags, "SCN4108") {
		t.Fatalf("expected SCN4108 for subscription with authorization.check, got %+v", diags)
	}

	// Assistant surfaces also cannot use authorization.check.
	withAssistant := append([]Resource(nil), resources...)
	withAssistant = append(withAssistant, Resource{
		Address: "app/assistant/support",
		Module:  "app",
		Name:    "support",
		Kind:    "scenery.assistant",
		Spec:    map[string]any{"surface": map[string]any{"authorization": map[string]any{"$ref": "orders/authorization/project_member"}}},
	})
	if diags := validateSecurityResources(withAssistant); !hasDiagnostic(diags, "SCN4108") {
		t.Fatalf("expected SCN4108 for assistant with authorization.check, got %+v", diags)
	}
}
