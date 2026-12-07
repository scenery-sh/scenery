package compiler

import (
	"strings"
	"testing"
)

func TestValidateObjectDataSourceQuotas(t *testing.T) {
	provider := Resource{
		Address: "app/provider/storage",
		Kind:    "scenery.provider",
		Name:    "storage",
		Module:  "app",
	}
	valid := Resource{
		Address: "app/data_source/files",
		Kind:    "scenery.data-source",
		Name:    "files",
		Module:  "app",
		Spec: map[string]any{
			"provider":             map[string]any{"$ref": "provider.storage"},
			"lifecycle":            "managed",
			"require_capabilities": []any{"object.read/v1", "object.write/v1"},
			"config": map[string]any{
				"bucket":             "uploads",
				"max_tenant_bytes":   1048576,
				"max_tenant_objects": 250,
			},
		},
	}
	if diags := validateDataSemantics([]Resource{provider, valid}); len(diags) != 0 {
		t.Fatalf("unexpected diagnostics for valid object quotas: %+v", diags)
	}

	invalid := Resource{
		Address: "app/data_source/bad_files",
		Kind:    "scenery.data-source",
		Name:    "bad_files",
		Module:  "app",
		Spec: map[string]any{
			"provider":             map[string]any{"$ref": "provider.storage"},
			"lifecycle":            "managed",
			"require_capabilities": []any{"object.write/v1"},
			"config": map[string]any{
				"max_tenant_bytes":   -10,
				"max_tenant_objects": "many",
			},
		},
	}
	diags := validateDataSemantics([]Resource{provider, invalid})
	if len(diags) != 2 {
		t.Fatalf("expected 2 diagnostics, got %+v", diags)
	}
	for _, d := range diags {
		if d.Code != "SCN2505" || !strings.Contains(d.Message, "must be a non-negative integer") {
			t.Fatalf("unexpected diagnostic: %+v", d)
		}
	}

	unscoped := Resource{
		Address: "app/data_source/unscoped_files",
		Kind:    "scenery.data-source",
		Name:    "unscoped_files",
		Module:  "app",
		Spec: map[string]any{
			"provider":             map[string]any{"$ref": "provider.storage"},
			"lifecycle":            "managed",
			"require_capabilities": []any{"object.write/v1"},
			"config": map[string]any{
				"tenant_scoped":    false,
				"max_tenant_bytes": 1024,
			},
		},
	}
	diags = validateDataSemantics([]Resource{provider, unscoped})
	if len(diags) != 1 || diags[0].Code != "SCN2505" || !strings.Contains(diags[0].Message, "tenant_scoped = true") {
		t.Fatalf("expected tenant_scoped diagnostic, got %+v", diags)
	}
}
