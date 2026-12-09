package compiler

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestErgonomicShorthandsCompileToCanonicalGraph(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// Write minimal app.scn using synthesized built-in providers, fail-closed
	// gateway defaults, typescript_client defaults, and zero sibling input wiring.
	writeErgonomicFile(t, root, "app.scn", `
application "ergo" {}

go_module "application" {
  root        = "."
  import_path = "example.com/ergo"
}
go_toolchain "application" { version = "1.27.0" }
go_target "development" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
}

http_gateway "api" {
  exposure = "internet"
}

data_source "db" {
  provider = provider.postgres
}

execution_engine "jobs" {
  provider = provider.durable
}

module "producer" { source = "./producer" }
module "consumer" { source = "./consumer" }

typescript_client "web" {
  package     = "@example/ergo"
  output_root = "web/generated"
}
`)

	// Lock synthesized built-in providers via PlanBuiltinProviderLocks.
	lockPlan, err := PlanBuiltinProviderLocks(root)
	if err != nil {
		t.Fatalf("PlanBuiltinProviderLocks: %v", err)
	}
	if len(lockPlan.Providers) != 2 {
		t.Fatalf("expected 2 synthesized built-in providers (postgres + durable), got %d: %+v", len(lockPlan.Providers), lockPlan.Providers)
	}
	if err := os.WriteFile(filepath.Join(root, "app.lock.scn"), lockPlan.After, 0o644); err != nil {
		t.Fatal(err)
	}

	writeErgonomicFile(t, root, "producer/package.scn", `
package "producer" {
  go_contract { import_path = "example.com/ergo/producer" }
}

event "item_created" {
  external_name = "ergo.item_created"
  payload {
    field "id" { type = string }
  }
}

service "producer" {
  runtime = "go"
  dependency "db" { instance = data_source.db }
  publisher "created" { event = event.item_created }
}

operation "lookup" {
  internal = true
  input {
    field "id" { type = string }
  }
  result "ok" { type = string }
}

export "item_created" { value = event.item_created }
export "lookup_internal" { value = binding.lookup_internal }
`)

	writeErgonomicFile(t, root, "consumer/package.scn", `
package "consumer" {
  go_contract { import_path = "example.com/ergo/consumer" }
}

service "consumer" {
  runtime = "go"
  client "lookup" { binding = module.producer.lookup_internal }
}

operation "handle_created" {
  result "ok" { type = string }
  idempotency {
    mode = "keyed"
    key  = [input.id]
  }
  durable {
    external_name = "ergo.handle_created"
    timeout       = "10s"
  }
  on {
    event = module.producer.item_created
  }
}

operation "tick" {
  result "ok" { type = std.type.unit }
  schedule {
    every = "5m"
  }
}
`)

	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !result.Valid() {
		t.Fatalf("expected valid contract, got diagnostics: %+v", result.Diagnostics)
	}

	byAddr := resourcesByAddress(result.Manifest)

	// Verify synthesized built-in providers & managed durable engine defaults.
	if byAddr["app/provider/postgres"].Kind != "scenery.provider" {
		t.Fatalf("missing synthesized postgres provider")
	}
	if byAddr["app/provider/durable"].Kind != "scenery.provider" {
		t.Fatalf("missing synthesized durable provider")
	}
	if got := stringValue(byAddr["app/execution_engine/jobs"].Spec["lifecycle"]); got != "managed" {
		t.Fatalf("execution_engine lifecycle = %q, want managed", got)
	}

	// Verify fail-closed gateway defaults and typescript_client defaults.
	gw := byAddr["app/http_gateway/api"]
	if refString(gw.Spec["cors"]) != "std.cors.none" || refString(gw.Spec["forwarded"]) != "std.forwarded_headers.reject" {
		t.Fatalf("unexpected gateway defaults: %+v", gw.Spec)
	}
	tsClient := byAddr["app/typescript_client/web"]
	if stringValue(tsClient.Spec["module"]) != "esm" || stringValue(tsClient.Spec["runtime"]) != "fetch" {
		t.Fatalf("unexpected typescript_client defaults: %+v", tsClient.Spec)
	}

	// Verify default constructor and default handler method.
	prodSvc := byAddr["producer/service/producer"]
	if impl, _ := prodSvc.Spec["implementation"].(map[string]any); stringValue(impl["constructor"]) != "NewService" {
		t.Fatalf("expected default Go constructor NewService, got %+v", prodSvc.Spec["implementation"])
	}
	handleOp := byAddr["consumer/operation/handle_created"]
	if handler, _ := handleOp.Spec["handler"].(map[string]any); stringValue(handler["method"]) != "HandleCreated" {
		t.Fatalf("expected default Go handler HandleCreated, got %+v", handleOp.Spec["handler"])
	}

	// Verify inline event payload lowered to canonical record and inherited by `on` operation.
	if byAddr["producer/record/item_created_payload"].Kind != "scenery.record" {
		t.Fatalf("missing inline event payload record")
	}
	if refString(handleOp.Spec["input"]) != "producer/record/item_created_payload" {
		t.Fatalf("expected handle_created input inherited from event payload, got %+v", handleOp.Spec["input"])
	}

	// Verify inline internal binding, durable execution, subscription, and schedule.
	if byAddr["producer/binding/lookup_internal"].Kind != "scenery.binding" {
		t.Fatalf("missing expanded internal binding")
	}
	durExec := byAddr["consumer/execution/handle_created_durable"]
	if durExec.Kind != "scenery.execution" || stringValue(durExec.Spec["lease"]) != "10s" {
		t.Fatalf("unexpected inline durable execution: %+v", durExec)
	}
	if byAddr["consumer/subscription/on_handle_created"].Kind != "scenery.subscription" {
		t.Fatalf("missing expanded subscription")
	}
	if byAddr["consumer/schedule/tick_schedule"].Kind != "scenery.schedule" {
		t.Fatalf("missing expanded schedule")
	}

	// Verify ManagedGeneratedRoots auto-includes internal/scenerygen and non-cached web/generated.
	managed, err := ManagedGeneratedRoots(result)
	if err != nil {
		t.Fatalf("ManagedGeneratedRoots: %v", err)
	}
	for _, want := range []string{"internal/scenerygen", "web/generated", "producer/scenerycontract", "consumer/scenerycontract"} {
		if !slices.Contains(managed, want) {
			t.Fatalf("ManagedGeneratedRoots = %v, missing %q", managed, want)
		}
	}
}

func TestHttpGatewayStillRequiresExplicitExposure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeErgonomicFile(t, root, "app.scn", `
application "failclosed" {}
http_gateway "api" {}
`)
	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if result.Valid() {
		t.Fatal("expected http_gateway without explicit exposure to fail validation")
	}
}

func writeErgonomicFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
