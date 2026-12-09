package compiler

import (
	"encoding/json"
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

func TestPR4ShorthandsMatchExplicitContractRevision(t *testing.T) {
	t.Parallel()

	appScn := `
application "parity" {}

go_module "application" {
  root        = "."
  import_path = "example.com/parity"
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

execution_engine "jobs" {
  provider = provider.durable
}

module "orders" { source = "./orders" }
module "billing" { source = "./billing" }
`

	buildRoot := func(ordersScn, billingScn string) *Result {
		root := t.TempDir()
		writeErgonomicFile(t, root, "app.scn", appScn)
		lockPlan, err := PlanBuiltinProviderLocks(root)
		if err != nil {
			t.Fatalf("PlanBuiltinProviderLocks: %v", err)
		}
		writeErgonomicFile(t, root, "app.lock.scn", string(lockPlan.After))
		writeErgonomicFile(t, root, "orders/package.scn", ordersScn)
		writeErgonomicFile(t, root, "billing/package.scn", billingScn)
		res, err := Compile(root)
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		if !res.Valid() {
			t.Fatalf("expected valid contract, got diagnostics: %+v", res.Diagnostics)
		}
		return res
	}

	concise := buildRoot(`
package "orders" {
  go_contract { import_path = "example.com/parity/orders" }
}

event "order_created" {
  external_name   = "parity.order_created"
  idempotency_key = payload.order_id
  payload {
    field "order_id" { type = string }
  }
}

service "orders" {
  runtime = "go"
  publisher "created" { event = event.order_created }
  http_defaults {
    gateway        = http_gateway.api
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    auto_bind      = true
  }
}

operation "get_order" {
  internal = true
  input {
    field "order_id" { type = string }
  }
  result "ok" { type = string }
  http {
    method = "GET"
    path   = "/orders/{order_id}"
  }
}

export "order_created" { value = event.order_created }
export "order_created_payload" { value = record.order_created_payload }
export "get_order_internal" { value = binding.get_order_internal }
`, `
package "billing" {
  go_contract { import_path = "example.com/parity/billing" }
}

service "billing" {
  runtime = "go"
  client "orders" { binding = module.orders.get_order_internal }
}

operation "charge_order" {
  result "ok" { type = string }
  idempotency_key = [input.order_id]
  durable {
    external_name = "parity.charge_order"
  }
  on = module.orders.order_created
}

operation "reconcile" {
  result "ok" { type = std.type.unit }
  every = "5m"
}
`)

	explicit := buildRoot(`
package "orders" {
  go_contract { import_path = "example.com/parity/orders" }
}

record "order_created_payload" {
  field "order_id" { type = string }
}

event "order_created" {
  payload       = record.order_created_payload
  external_name = "parity.order_created"
  idempotency {
    mode = "keyed"
    key  = [payload.order_id]
  }
}

service "orders" {
  runtime = "go"
  publisher "created" { event = event.order_created }
  http_defaults {
    gateway        = http_gateway.api
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    auto_bind      = true
  }
}

record "get_order_input" {
  field "order_id" { type = string }
}

operation "get_order" {
  service = service.orders
  input   = record.get_order_input
  result "ok" { type = string }
  http {
    execution = execution.get_order_direct
    method    = "GET"
    path      = "/orders/{order_id}"
  }
}

execution "get_order_direct" {
  operation = operation.get_order
  mode      = "direct"
  timeout   = "30s"
}

binding "get_order_internal" {
  operation      = operation.get_order
  execution      = execution.get_order_direct
  protocol       = "internal"
  exposure       = "application"
  delivery       = "call"
  authentication = std.authentication.inherit
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  internal {
    visibility = "application"
    principal  = "inherit"
  }
}

export "order_created" { value = event.order_created }
export "order_created_payload" { value = record.order_created_payload }
export "get_order_internal" { value = binding.get_order_internal }
`, `
package "billing" {
  go_contract { import_path = "example.com/parity/billing" }
}

service "billing" {
  runtime = "go"
  client "orders" { binding = module.orders.get_order_internal }
}

operation "charge_order" {
  service = service.billing
  input   = module.orders.order_created_payload
  result "ok" { type = string }
  idempotency {
    mode = "keyed"
    key  = [input.order_id]
  }
}

execution "charge_order_durable" {
  operation     = operation.charge_order
  mode          = "durable"
  engine        = execution_engine.jobs
  external_name = "parity.charge_order"
  revision      = 1
  timeout       = "30s"
  lease         = "15s"
  attempts      = 3
  retry {
    strategy = "exponential"
    initial  = "1s"
    factor   = 2
    maximum  = "30s"
  }
  retention {
    success = "1d"
    failure = "1w"
  }
  deduplication {
    retention = "1d"
    conflict  = "return_existing"
  }
}

subscription "on_charge_order" {
  event = module.orders.order_created
  invoke {
    operation     = operation.charge_order
    execution     = execution.charge_order_durable
    authorization = std.authorization.application
    pipeline      = std.pipeline.empty
  }
}

operation "reconcile" {
  service = service.billing
  input   = std.type.unit
  result "ok" { type = std.type.unit }
}

execution "reconcile_direct" {
  operation = operation.reconcile
  mode      = "direct"
  timeout   = "30s"
}

schedule "reconcile_schedule" {
  trigger {
    every = "5m"
  }
  overlap = "skip"
  invoke {
    operation     = operation.reconcile
    execution     = execution.reconcile_direct
    identity      = std.workload_identity.scheduler
    authorization = std.authorization.scheduled
    pipeline      = std.pipeline.empty
    input         = {}
  }
}
`)

	if concise.Manifest.ContractRevision != explicit.Manifest.ContractRevision {
		cMap := resourcesByAddress(concise.Manifest)
		eMap := resourcesByAddress(explicit.Manifest)
		for addr, cRes := range cMap {
			eRes, ok := eMap[addr]
			if !ok {
				t.Errorf("concise-only resource: %s", addr)
				continue
			}
			cJSON, _ := json.Marshal(cRes.Spec)
			eJSON, _ := json.Marshal(eRes.Spec)
			if string(cJSON) != string(eJSON) {
				t.Errorf("spec diff for %s:\n  concise:  %s\n  explicit: %s", addr, cJSON, eJSON)
			}
		}
		for addr := range eMap {
			if _, ok := cMap[addr]; !ok {
				t.Errorf("explicit-only resource: %s", addr)
			}
		}
		t.Fatalf("ContractRevision mismatch between concise (%s) and explicit (%s)", concise.Manifest.ContractRevision, explicit.Manifest.ContractRevision)
	}
}

func TestPR4Guardrails(t *testing.T) {
	t.Parallel()

	baseApp := `
application "guards" {}

go_module "application" {
  root        = "."
  import_path = "example.com/guards"
}
go_toolchain "application" { version = "1.27.0" }
go_target "development" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
}

execution_engine "jobs" {
  provider = provider.durable
}

module "svc" { source = "./svc" }
`

	cases := []struct {
		name     string
		appScn   string
		pkgScn   string
		wantCode string
	}{
		{
			name:   "durable requires explicit external_name",
			appScn: baseApp,
			pkgScn: `
package "svc" {}
service "svc" { runtime = "go" }
operation "job" {
  result "ok" { type = string }
  durable { timeout = "10s" }
}
`,
			wantCode: "SCN1015",
		},
		{
			name:   "inline event payload validates client_visible_fields",
			appScn: baseApp,
			pkgScn: `
package "svc" {}
event "bad_ev" {
  external_name         = "guards.bad_ev"
  client_visible        = true
  client_visible_fields = ["nonexistent"]
  payload {
    field "id" { type = string }
  }
}
service "svc" {
  runtime = "go"
  publisher "bad" { event = event.bad_ev }
}
`,
			wantCode: "SCN2316",
		},
		{
			name:   "event idempotency_key conflicts with idempotency block",
			appScn: baseApp,
			pkgScn: `
package "svc" {}
event "dup_ev" {
  external_name   = "guards.dup_ev"
  idempotency_key = payload.id
  payload { field "id" { type = string } }
  idempotency {
    mode = "keyed"
    key  = [payload.id]
  }
}
service "svc" {
  runtime = "go"
  publisher "dup" { event = event.dup_ev }
}
`,
			wantCode: "SCN2312",
		},
		{
			name:   "operation idempotency_key conflicts with idempotency block",
			appScn: baseApp,
			pkgScn: `
package "svc" {}
service "svc" { runtime = "go" }
operation "dup_op" {
  input {
    field "id" { type = string }
  }
  result "ok" { type = string }
  idempotency_key = input.id
  idempotency {
    mode = "keyed"
    key  = [input.id]
  }
}
`,
			wantCode: "SCN2003",
		},
		{
			name:   "every conflicts with schedule block",
			appScn: baseApp,
			pkgScn: `
package "svc" {}
service "svc" { runtime = "go" }
operation "dup_sched" {
  result "ok" { type = std.type.unit }
  every = "5m"
  schedule { every = "1m" }
}
`,
			wantCode: "SCN2304",
		},
		{
			name: "durable requires explicit engine when multiple execution engines exist",
			appScn: baseApp + `
execution_engine "jobs_two" {
  provider = provider.durable
}
`,
			pkgScn: `
package "svc" {}
service "svc" { runtime = "go" }
operation "multi_engine" {
  result "ok" { type = string }
  durable { external_name = "guards.multi_engine" }
}
`,
			wantCode: "SCN2201",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeErgonomicFile(t, root, "app.scn", tc.appScn)
			lockPlan, err := PlanBuiltinProviderLocks(root)
			if err != nil {
				t.Fatalf("PlanBuiltinProviderLocks: %v", err)
			}
			writeErgonomicFile(t, root, "app.lock.scn", string(lockPlan.After))
			writeErgonomicFile(t, root, "svc/package.scn", tc.pkgScn)
			res, err := Compile(root)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			if res.Valid() {
				t.Fatalf("expected error %s, got valid manifest", tc.wantCode)
			}
			found := false
			for _, diag := range res.Diagnostics {
				if diag.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected diagnostic %s, got: %+v", tc.wantCode, res.Diagnostics)
			}
		})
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
