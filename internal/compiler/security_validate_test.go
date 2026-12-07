package compiler

import "testing"

func TestSecurityValidationRejectsImpureRulesAndPipelineAmbiguity(t *testing.T) {
	resources := []Resource{
		{Address: "app/authorization/member", Kind: "scenery.authorization", Spec: map[string]any{
			"strategy": "deny_unless_allowed", "principal": map[string]any{"$ref": "std.type.authenticated_principal"},
			"rule": map[string]any{"name": "bad", "allow": map[string]any{"$expression": `evil.allowed && file("secret") != ""`}},
		}},
		{Address: "app/pipeline/default", Kind: "scenery.pipeline", Spec: map[string]any{"step": []any{
			map[string]any{"name": "one", "use": map[string]any{"$ref": "std.middleware.recover"}},
			map[string]any{"name": "two", "use": map[string]any{"$ref": "std.middleware.recover"}},
			map[string]any{"name": "custom", "use": map[string]any{"$ref": "middleware.custom"}},
		}}},
	}
	diagnostics := validateSecurityResources(resources)
	for _, code := range []string{"SCN4103", "SCN4104", "SCN4201", "SCN4202"} {
		if !diagnosticsContain(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestAuthorizationDefaultsAndAcceptsDenyRules(t *testing.T) {
	resources := []Resource{{Address: "app/authorization/member", Kind: "scenery.authorization", Spec: map[string]any{
		"principal": map[string]any{"$ref": "std.type.authenticated_principal"},
		"rule": []any{
			map[string]any{"name": "allow_member", "allow": true},
			map[string]any{"name": "deny_blocked", "deny": map[string]any{"$expression": `principal.uid == "blocked"`}},
		},
	}}}
	applyAuthoredEffectiveDefaults(resources)
	if resources[0].Spec["strategy"] != "deny_unless_allowed" {
		t.Fatalf("strategy = %#v", resources[0].Spec["strategy"])
	}
	if diagnostics := validateSecurityResources(resources); hasErrors(diagnostics) {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
}

func TestBindingAuthenticationRejectsUnsupportedProviderAndScheme(t *testing.T) {
	authentication := Resource{Address: "app/authentication/standard", Module: "app", Kind: "scenery.authentication", Name: "standard", Spec: map[string]any{
		"provider": map[string]any{"$ref": "std.provider.other"}, "scheme": "magic",
	}}
	binding := Resource{Address: "house/binding/process", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
		"protocol": "http", "authentication": map[string]any{"$ref": "app/authentication/standard"},
	}}
	if diagnostics := validateSecurityResources([]Resource{authentication, binding}); !diagnosticsContain(diagnostics, "SCN4106") {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
	authentication.Spec["provider"] = map[string]any{"$ref": "std.provider.standard_auth"}
	authentication.Spec["scheme"] = "session"
	if diagnostics := validateSecurityResources([]Resource{authentication, binding}); hasErrors(diagnostics) {
		t.Fatalf("supported authentication diagnostics = %#v", diagnostics)
	}
}

func TestAuthorizationRulesAreTypeCheckedAgainstBindingInput(t *testing.T) {
	resources := []Resource{
		{Address: "house/record/input", Module: "house", Kind: "scenery.record", Name: "input", Spec: map[string]any{"field": map[string]any{"name": "count", "type": map[string]any{"$ref": "int32"}}}},
		{Address: "house/operation/process", Module: "house", Kind: "scenery.operation", Name: "process", Spec: map[string]any{"input": map[string]any{"$ref": "record.input"}}},
		{Address: "app/authorization/member", Module: "app", Kind: "scenery.authorization", Name: "member", Spec: map[string]any{
			"principal": map[string]any{"$ref": "std.type.authenticated_principal"}, "strategy": "deny_unless_allowed",
			"rule": []any{
				map[string]any{"name": "missing", "allow": map[string]any{"$expression": `input.missing == 1`}},
				map[string]any{"name": "wrong_type", "allow": map[string]any{"$expression": `input.count == "one"`}},
			},
		}},
		{Address: "house/binding/process", Module: "house", Kind: "scenery.binding", Name: "process", Spec: map[string]any{
			"operation": map[string]any{"$ref": "operation.process"}, "protocol": "http",
			"authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "app/authorization/member"},
		}},
	}
	if diagnostics := validateSecurityResources(resources); !diagnosticsContain(diagnostics, "SCN4107") {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
}

func TestAuthorizationValidatesOperatorProfileAndPrincipalFields(t *testing.T) {
	resources := []Resource{
		{Address: "app/authentication/standard", Module: "app", Kind: "scenery.authentication", Name: "standard", Spec: map[string]any{
			"provider": map[string]any{"$ref": "std.provider.standard_auth"}, "scheme": "session",
		}},
		{Address: "house/record/input", Module: "house", Kind: "scenery.record", Name: "input", Spec: map[string]any{}},
		{Address: "house/operation/inspect", Module: "house", Kind: "scenery.operation", Name: "inspect", Spec: map[string]any{"input": map[string]any{"$ref": "record.input"}}},
		{Address: "app/authorization/custom_operator", Module: "app", Kind: "scenery.authorization", Name: "custom_operator", Spec: map[string]any{
			"principal": map[string]any{"$ref": "std.type.authenticated_principal"}, "strategy": "deny_unless_allowed",
			"rule": []any{
				map[string]any{"name": "op", "allow": map[string]any{"$expression": `principal.superadmin && principal.operator_mode && !principal.impersonating && principal.tenant_id != ""`}},
			},
		}},
		{Address: "house/binding/custom", Module: "house", Kind: "scenery.binding", Name: "custom", Spec: map[string]any{
			"operation": map[string]any{"$ref": "operation.inspect"}, "protocol": "http",
			"authentication": map[string]any{"$ref": "app/authentication/standard"}, "authorization": map[string]any{"$ref": "app/authorization/custom_operator"},
		}},
		{Address: "house/binding/builtin_operator", Module: "house", Kind: "scenery.binding", Name: "builtin_operator", Spec: map[string]any{
			"operation": map[string]any{"$ref": "operation.inspect"}, "protocol": "http",
			"authentication": map[string]any{"$ref": "app/authentication/standard"}, "authorization": map[string]any{"$ref": "std.authorization.operator"},
		}},
		{Address: "house/binding/builtin_org_owner", Module: "house", Kind: "scenery.binding", Name: "builtin_org_owner", Spec: map[string]any{
			"operation": map[string]any{"$ref": "operation.inspect"}, "protocol": "http",
			"authentication": map[string]any{"$ref": "app/authentication/standard"}, "authorization": map[string]any{"$ref": "std.authorization.org_owner"},
		}},
		{Address: "app/authorization/custom_owner", Module: "app", Kind: "scenery.authorization", Name: "custom_owner", Spec: map[string]any{
			"principal": map[string]any{"$ref": "std.type.authenticated_principal"}, "strategy": "deny_unless_allowed",
			"rule": []any{
				map[string]any{"name": "owner", "allow": map[string]any{"$expression": `principal.org_role == "owner"`}},
			},
		}},
		{Address: "house/binding/custom_owner", Module: "house", Kind: "scenery.binding", Name: "custom_owner", Spec: map[string]any{
			"operation": map[string]any{"$ref": "operation.inspect"}, "protocol": "http",
			"authentication": map[string]any{"$ref": "app/authentication/standard"}, "authorization": map[string]any{"$ref": "app/authorization/custom_owner"},
		}},
	}
	if diagnostics := validateSecurityResources(resources); hasErrors(diagnostics) {
		t.Fatalf("valid operator bindings diagnostics = %#v", diagnostics)
	}

	// Non-existent principal.roles must be rejected at compile time.
	bad := append([]Resource(nil), resources...)
	bad[3] = Resource{Address: "app/authorization/custom_operator", Module: "app", Kind: "scenery.authorization", Name: "custom_operator", Spec: map[string]any{
		"principal": map[string]any{"$ref": "std.type.authenticated_principal"}, "strategy": "deny_unless_allowed",
		"rule": []any{map[string]any{"name": "legacy_roles", "allow": map[string]any{"$expression": `contains(principal.roles, "admin")`}}},
	}}
	if diagnostics := validateSecurityResources(bad); !diagnosticsContain(diagnostics, "SCN4107") {
		t.Fatalf("expected SCN4107 for nonexistent principal.roles, got %#v", diagnostics)
	}
}
