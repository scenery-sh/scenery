package compiler

import (
	"os"
	"path/filepath"
	"testing"
)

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

func TestAppSharedRecordsCompileAcrossEventsSubscriptionsAndHTTP(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/sharedapp\n\ngo 1.27\n",
		"app.scn": `
application "shared_app" {}

go_module "application" {
  root        = "."
  import_path = "example.com/sharedapp"
}

go_toolchain "application" {
  version     = "1.27.4"
  experiments = []
}

go_target "contract_check" {
  role      = "contract"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  cgo       = "disabled"
}

http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/"
  cors            = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

pipeline "http_default" {
  step "request_id" { use = std.middleware.request_id }
}

provider "durable" {
  source = "registry.scenery.dev/core/durable"
}

execution_engine "durable_tasks" {
  provider             = provider.durable
  lifecycle            = "managed"
  require_capabilities = ["execution.durable/v1"]
}

record "shared_meta" {
  field "source_key" { type = string }
}

record "milestone_event" {
  field "tenant_id" { type = string }
  field "source_key" { type = string }
  field "meta" { type = optional(record.shared_meta) }
}

module "orders" {
  source = "./orders"
  inputs = {
    gateway       = http_gateway.public_api
    http_pipeline = pipeline.http_default
  }
}

module "webhooks" {
  source = "./webhooks"
  inputs = {
    task_engine = execution_engine.durable_tasks
    milestone   = module.orders.milestone
  }
}
`,
		"orders/package.scn": `
package "orders" {
  go_contract { import_path = "example.com/sharedapp/orders" }
}

input "gateway" { type = resource_ref("http_gateway") }
input "http_pipeline" { type = resource_ref("pipeline") }

event "milestone" {
  payload       = record.milestone_event
  external_name = "orders.milestone"
  idempotency {
    mode = "keyed"
    key  = [payload.source_key]
  }
}

export "milestone" { value = event.milestone }

service "orders" {
  runtime = "go"
  implementation { constructor = "NewService" }
  publisher "milestone" { event = event.milestone }
  http_defaults {
    gateway        = var.gateway
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = var.http_pipeline
    auto_bind      = true
  }
}

operation "publish_milestone" {
  input = record.milestone_event
  handler { method = "PublishMilestone" }
  result "ok" { type = std.type.unit }
  http {
    method = "POST"
    path   = "/orders/milestone"
  }
}
`,
		"webhooks/package.scn": `
package "webhooks" {
  go_contract { import_path = "example.com/sharedapp/webhooks" }
}

input "task_engine" {
  type     = resource_ref("execution_engine")
  phase    = "deployment"
  requires = ["execution.durable/v1"]
}

input "milestone" { type = resource_ref("event") }

service "webhooks" {
  runtime = "go"
  implementation { constructor = "NewService" }
}

operation "record_milestone" {
  service = service.webhooks
  input   = record.milestone_event
  handler { method = "RecordMilestone" }
  result "ok" { type = std.type.unit }
  idempotency {
    mode = "keyed"
    key  = [input.source_key]
  }
}

execution "record_milestone_durable" {
  operation     = operation.record_milestone
  mode          = "durable"
  engine        = var.task_engine
  external_name = "webhooks.record_milestone"
  revision      = 1
  timeout       = "30s"
  lease         = "15s"
  attempts      = 3
  retry {
    strategy = "exponential"
    initial  = "500ms"
    factor   = 2
    maximum  = "10s"
  }
  retention {
    success = "1d"
    failure = "1w"
  }
  deduplication {
    retention = "7d"
    conflict  = "return_existing"
  }
}

subscription "on_milestone" {
  event = var.milestone
  invoke {
    operation     = operation.record_milestone
    execution     = execution.record_milestone_durable
    authorization = std.authorization.application
    pipeline      = std.pipeline.empty
  }
}
`,
	}
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lockPlan, err := PlanBuiltinProviderLocks(root)
	if err != nil {
		t.Fatalf("PlanBuiltinProviderLocks failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.lock.scn"), lockPlan.After, 0o644); err != nil {
		t.Fatalf("write app.lock.scn: %v", err)
	}
	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if !result.Valid() {
		t.Fatalf("expected valid contract with top-level app.scn shared records, got diagnostics: %+v", result.Diagnostics)
	}
	byAddr := map[string]Resource{}
	for _, r := range result.Manifest.Resources {
		byAddr[r.Address] = r
	}
	if _, ok := byAddr["app/record/milestone_event"]; !ok {
		t.Fatalf("expected app/record/milestone_event in manifest")
	}
	if got := refString(byAddr["orders/event/milestone"].Spec["payload"]); got != "app/record/milestone_event" {
		t.Fatalf("expected orders/event/milestone payload to canonicalize to app/record/milestone_event, got %q", got)
	}
	if got := refString(byAddr["webhooks/operation/record_milestone"].Spec["input"]); got != "app/record/milestone_event" {
		t.Fatalf("expected webhooks/operation/record_milestone input to canonicalize to app/record/milestone_event, got %q", got)
	}
	for _, field := range namedChildren(byAddr["app/record/milestone_event"].Spec, "field") {
		if stringValue(field["name"]) == "meta" {
			if got := typeExpression(field["type"]); got != "optional(app/record/shared_meta)" {
				t.Fatalf("expected nested app record field to canonicalize to optional(app/record/shared_meta), got %q", got)
			}
		}
	}
}
