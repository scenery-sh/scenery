package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
)

func TestAgentContextStaticHandlerEffectiveAndBlastRadius(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(".scenery.json", `{
  "name": "ctxapp",
  "frontends": { "web": { "root": "web" } },
  "envs": { "local": { "default": true } }
}`)
	write("go.mod", "module example.test/ctxapp\n\ngo 1.27.0\n")
	write("app.scn", `application "ctxapp" {}
workspace {
  managed_generated_roots = ["web/generated"]
}
go_module "application" {
  root        = "."
  import_path = "example.test/ctxapp"
}
go_toolchain "application" { version = "1.27.0" }
go_target "development" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
  cgo       = "disabled"
}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/api"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}
provider "durable" { source = "registry.scenery.dev/core/durable" }
execution_engine "jobs" {
  provider             = provider.durable
  lifecycle            = "managed"
  require_capabilities = ["execution.durable/v1"]
}
module "orders" {
  source = "./orders"
}
module "billing" {
  source = "./billing"
  inputs = {
    jobs         = execution_engine.jobs
    order_placed = module.orders.order_placed
    get_order    = module.orders.get_order_internal
  }
}
typescript_client "public_api" {
  gateways    = [http_gateway.public_api]
  package     = "@example/ctx-client"
  module      = "esm"
  runtime     = "fetch"
  output_root = "web/generated"
}
`)
	write("orders/package.scn", `package "orders" {
  go_contract { import_path = "example.test/ctxapp/orders" }
}
record "order_item" {
  field "order_id" { type = string }
  field "total_cents" { type = int64 }
}
event "order_placed" {
  payload               = record.order_item
  external_name         = "orders.placed"
  client_visible        = true
  client_visible_fields = ["order_id", "total_cents"]
}
export "order_placed" { value = event.order_placed }
service "orders" {
  runtime = "go"
  implementation { constructor = "NewStore" }
  publisher "placed" { event = event.order_placed }
  http_defaults {
    gateway        = http_gateway.public_api
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    auto_bind      = true
    timeout        = "7s"
  }
}
operation "place_order" {
  handler { method = "PlaceOrder" }
  problems = ["invalid_input", "conflict"]
  input {
    field "customer" { type = string }
    field "coupon" { type = optional(string) }
  }
  result "created" { type = record.order_item }
  http {
    method = "POST"
    path   = "/orders"
  }
}
operation "get_order" {
  handler { method = "GetOrder" }
  problems = ["not_found"]
  input {
    field "order_id" { type = string }
  }
  result "ok" { type = record.order_item }
  http {
    method = "GET"
    path   = "/orders/{order_id}"
  }
}
execution "get_order_internal_direct" {
  operation = operation.get_order
  mode      = "direct"
  timeout   = "3s"
}
binding "get_order_internal" {
  operation      = operation.get_order
  execution      = execution.get_order_internal_direct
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
export "get_order_internal" { value = binding.get_order_internal }
`)
	// Note: no scenerycontract/ directory exists on disk; static context must still resolve AST lines and exact contract signatures.
	write("orders/service.go", `package orders

import "context"

func helperString() string { return "ignore" }

type Store struct{}

func NewStore(ctx context.Context, in any) (*Store, error) {
	return &Store{}, nil
}

func (s *Store) PlaceOrder(ctx context.Context, in any) (any, error) {
	return nil, nil
}
`)
	write("billing/package.scn", `package "billing" {
  go_contract { import_path = "example.test/ctxapp/billing" }
}
input "jobs" {
  type     = resource_ref("execution_engine")
  phase    = "deployment"
  requires = ["execution.durable/v1"]
}
input "order_placed" { type = resource_ref("event") }
input "get_order" { type = resource_ref("binding") }
service "billing" {
  runtime = "go"
  implementation { constructor = "NewService" }
  client "orders" { binding = var.get_order }
}
operation "charge_order" {
  input = record.charge_input
  handler { method = "ChargeOrder" }
  result "ok" { type = bool }
  idempotency {
    mode = "keyed"
    key  = [input.order_id]
  }
}
record "charge_input" {
  field "order_id" { type = string }
  field "total_cents" { type = int64 }
}
execution "charge_durable" {
  operation     = operation.charge_order
  mode          = "durable"
  engine        = var.jobs
  external_name = "ctxapp.charge_order"
  revision      = 1
  timeout       = "10s"
  lease         = "5s"
  attempts      = 2
  retry {
    strategy = "exponential"
    initial  = "1s"
    factor   = 2
    maximum  = "5s"
  }
  retention {
    success = "1d"
    failure = "7d"
  }
  deduplication {
    retention = "1d"
    conflict  = "return_existing"
  }
}
subscription "on_order_placed" {
  event = var.order_placed
  invoke {
    operation     = operation.charge_order
    execution     = execution.charge_durable
    authorization = std.authorization.application
    pipeline      = std.pipeline.empty
  }
}
`)
	write("web/src/OrdersView.tsx", `import type { OrderItem } from "../generated/index";
export function OrdersView(api: any) {
  const q = useQuery("getOrder", { orderId: "ord_1" });
  const m = useMutation("placeOrder");
  useLiveEvent("orders.placed", (_ev: OrderItem) => {});
  return api.placeOrder({ customer: "petr" }) || q || m;
}
`)

	lockPlan, err := compiler.PlanBuiltinProviderLocks(root)
	if err != nil {
		t.Fatalf("PlanBuiltinProviderLocks: %v", err)
	}
	write("app.lock.scn", string(lockPlan.After))

	// Query focused by Go file:line inside PlaceOrder.
	var out bytes.Buffer
	if err := runAgentContext(context.Background(), &out, []string{"--app-root", root, "--for", "orders/service.go:14", "-o", "json"}); err != nil {
		t.Fatalf("runAgentContext failed: %v\n%s", err, out.String())
	}

	var envelope struct {
		OK   bool `json:"ok"`
		Data struct {
			Module string `json:"module"`
			Focus  struct {
				Address   string                  `json:"address"`
				Kind      string                  `json:"kind"`
				Handler   agentHandlerContext     `json:"handler"`
				Effective agentEffectiveOperation `json:"effective"`
				UsedBy    []agentUsageEdge        `json:"used_by"`
			} `json:"focus"`
			Operations []agentOperationResource `json:"operations"`
			Events     []agentTrackedResource   `json:"events"`
			Types      []agentTrackedResource   `json:"types"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal context JSON: %v", err)
	}
	if !envelope.OK || envelope.Data.Focus.Address != "orders/operation/place_order" {
		t.Fatalf("unexpected focus: %+v", envelope.Data.Focus)
	}

	// 1. Exact file:line + receiver-accurate handler signature + contract types without scenerycontract/.
	h := envelope.Data.Focus.Handler
	if !h.Found || h.Location != "orders/service.go:13" {
		t.Fatalf("handler location = %+v, want orders/service.go:13", h)
	}
	wantSig := "func (service *Store) PlaceOrder(ctx context.Context, input scenerycontract.PlaceOrderInput) (scenerycontract.PlaceOrderOutcome, error)"
	if h.Signature != wantSig {
		t.Fatalf("handler signature = %q, want %q", h.Signature, wantSig)
	}
	if len(h.ContractTypes.Input.Fields) != 2 || len(h.ContractTypes.Variants) != 3 {
		t.Fatalf("unexpected contract types: %+v", h.ContractTypes)
	}

	// 2. Effective operation view after http_defaults, gateway base_path, auto_bind, and standard problem responses.
	eff := envelope.Data.Focus.Effective
	if len(eff.HTTPBindings) != 1 {
		t.Fatalf("expected 1 effective HTTP binding, got %+v", eff.HTTPBindings)
	}
	hb := eff.HTTPBindings[0]
	if hb.Method != "POST" || hb.EffectivePath != "/api/orders" || !hb.AutoBind || hb.Exposure != "internet" {
		t.Fatalf("unexpected effective HTTP binding: %+v", hb)
	}
	if hb.Body == nil || hb.Body["codec"] != "json" {
		t.Fatalf("expected auto-bound JSON body, got %+v", hb.Body)
	}
	if len(eff.Executions) != 1 || eff.Executions[0]["mode"] != "direct" {
		t.Fatalf("expected synthesized direct execution, got %+v", eff.Executions)
	}

	// 3. Blast radius (used_by) across sibling modules, TS client, and frontend TSX locations.
	hasEdge := func(edges []agentUsageEdge, kind, consumer, loc string) bool {
		return slices.ContainsFunc(edges, func(e agentUsageEdge) bool {
			return e.Kind == kind && e.Consumer == consumer && (loc == "" || e.Location == loc)
		})
	}
	if !hasEdge(envelope.Data.Focus.UsedBy, "typescript_client", "app/typescript_client/public_api", "") ||
		!hasEdge(envelope.Data.Focus.UsedBy, "frontend", "web", "web/src/OrdersView.tsx:4") ||
		!hasEdge(envelope.Data.Focus.UsedBy, "frontend", "web", "web/src/OrdersView.tsx:6") {
		t.Fatalf("place_order used_by missing frontend/client edges: %+v", envelope.Data.Focus.UsedBy)
	}

	// Unimplemented GetOrder still points to orders/service.go with found=false and cross-module service_client blast radius.
	var getOrder agentOperationResource
	for _, op := range envelope.Data.Operations {
		if op.Address == "orders/operation/get_order" {
			getOrder = op
		}
	}
	if getOrder.Handler.Found || getOrder.Handler.File != "orders/service.go" {
		t.Fatalf("unimplemented get_order handler = %+v", getOrder.Handler)
	}
	if !hasEdge(getOrder.UsedBy, "service_client", "billing/service/billing", "") ||
		!hasEdge(getOrder.UsedBy, "frontend", "web", "web/src/OrdersView.tsx:3") {
		t.Fatalf("get_order used_by missing cross-module or frontend edge: %+v", getOrder.UsedBy)
	}

	// Event blast radius includes cross-module subscription and frontend useLiveEvent.
	if len(envelope.Data.Events) != 1 ||
		!hasEdge(envelope.Data.Events[0].UsedBy, "subscription", "billing/subscription/on_order_placed", "") ||
		!hasEdge(envelope.Data.Events[0].UsedBy, "frontend", "web", "web/src/OrdersView.tsx:5") {
		t.Fatalf("order_placed event used_by = %+v", envelope.Data.Events)
	}

	// Record blast radius includes operations, event payload, TS client, and frontend import/annotation.
	var orderItem agentTrackedResource
	for _, typ := range envelope.Data.Types {
		if typ.Address == "orders/record/order_item" {
			orderItem = typ
		}
	}
	if !hasEdge(orderItem.UsedBy, "event_payload", "orders/event/order_placed", "") ||
		!hasEdge(orderItem.UsedBy, "frontend", "web", "web/src/OrdersView.tsx:1") ||
		!hasEdge(orderItem.UsedBy, "frontend", "web", "web/src/OrdersView.tsx:5") {
		t.Fatalf("order_item used_by = %+v", orderItem.UsedBy)
	}
}

func TestContractCheckJSONIncludesHandlerLineSignatureAndBlastRadius(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(".scenery.json", `{"name":"chkapp","frontends":{"web":{"root":"web"}},"envs":{"local":{"default":true}}}`)
	nativeMod, err := os.ReadFile(filepath.Join(repoRoot, "internal", "compiler", "testdata", "native", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	nativeSum, err := os.ReadFile(filepath.Join(repoRoot, "internal", "compiler", "testdata", "native", "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	modText := strings.Replace(string(nativeMod), "module example.test/nativeapp", "module example.test/chkapp", 1)
	modText = strings.Replace(modText, "replace scenery.sh => ../../../..", "replace scenery.sh => "+filepath.ToSlash(repoRoot), 1)
	write("go.mod", modText)
	write("go.sum", string(nativeSum))
	write("app.scn", `application "chkapp" {}
workspace {
  managed_generated_roots = ["web/generated"]
}
go_module "application" {
  root        = "."
  import_path = "example.test/chkapp"
}
go_toolchain "application" { version = "1.27.0" }
go_target "development" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
  cgo       = "disabled"
}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/api"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}
module "items" {
  source = "./items"
}
typescript_client "public_api" {
  gateways    = [http_gateway.public_api]
  package     = "@example/chk-client"
  module      = "esm"
  runtime     = "fetch"
  output_root = "web/generated"
}
`)
	write("items/package.scn", `package "items" {
  go_contract { import_path = "example.test/chkapp/items" }
}
service "items" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = http_gateway.public_api
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    auto_bind      = true
  }
}
operation "create_item" {
  handler { method = "CreateItem" }
  problems = ["invalid_input"]
  input {
    field "title" { type = string }
  }
  result "ok" {
    field "id" { type = string }
  }
  http {
    method = "POST"
    path   = "/items"
  }
}
`)
	// Intentional wrong signature on line 14 of items/service.go.
	write("items/service.go", `package items

import (
	"context"

	contract "example.test/chkapp/items/scenerycontract"
)

type Service struct{}

func NewService(context.Context, contract.ItemsConstructorInput) (*Service, error) {
	return &Service{}, nil
}

func (s *Service) CreateItem(ctx context.Context) error {
	return nil
}
`)
	write("web/src/App.tsx", `export const run = () => useMutation("createItem");`+"\n")

	var out bytes.Buffer
	checkErr := runContractCheck(&out, []string{"--app-root", root, "-o", "json"})
	if checkErr == nil {
		t.Fatalf("expected check failure on wrong handler signature, got nil")
	}

	var envelope struct {
		OK          bool `json:"ok"`
		Diagnostics []struct {
			Code        string   `json:"code"`
			Address     string   `json:"address"`
			Path        string   `json:"path"`
			Suggestions []string `json:"suggestions"`
			Range       *struct {
				Start struct {
					Line int `json:"line"`
				} `json:"start"`
			} `json:"range"`
			Details map[string]any `json:"details"`
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal check JSON (checkErr=%v): %v\n%s", checkErr, err, out.String())
	}
	if envelope.OK || len(envelope.Diagnostics) == 0 {
		t.Fatalf("expected SCN6104 diagnostic, got %+v", envelope)
	}
	var foundDiag bool
	for _, d := range envelope.Diagnostics {
		if d.Code != "SCN6104" {
			continue
		}
		foundDiag = true
		if d.Path != "items/service.go" || d.Range == nil || d.Range.Start.Line != 15 {
			t.Fatalf("unexpected diagnostic location: %+v", d)
		}
		joinedSuggestions := strings.Join(d.Suggestions, "\n")
		for _, want := range []string{
			"Expected signature: func (service *Service) CreateItem(ctx context.Context, input scenerycontract.CreateItemInput) (scenerycontract.CreateItemOutcome, error)",
			"Contract types (go):",
			"Title: string",
			"scenerycontract.CreateItemOk{Value: scenerycontract.CreateItemOkResult}",
			"scenerycontract.CreateItemInvalidInput{Problem: scenery.Problem}",
		} {
			if !strings.Contains(joinedSuggestions, want) {
				t.Fatalf("diagnostic suggestions missing %q:\n%s", want, joinedSuggestions)
			}
		}
		if d.Details["location"] != "items/service.go:15" || d.Details["effective"] == nil || d.Details["used_by"] == nil {
			t.Fatalf("diagnostic details missing static context: %#v", d.Details)
		}
	}
	if !foundDiag {
		t.Fatalf("expected SCN6104 in diagnostics:\n%s", out.String())
	}
}

func TestScanFrontendConsumersSkipsArtifactsAndHiddenDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("web/src/App.tsx", `export const run = () => client.createItem();`+"\n")
	write("web/test-results/trace.ts", `export const a = () => client.createItem();`+"\n")
	write("web/playwright-report/index.js", `export const b = () => client.createItem();`+"\n")
	write("web/src-tauri/target/gen.ts", `export const c = () => client.createItem();`+"\n")
	write("web/.debug/preview.tsx", `export const d = () => client.createItem();`+"\n")
	write("web/public/bundle.js", `export const e = () => client.createItem();`+"\n")
	write("web/src/huge.js", strings.Repeat("// filler\n", 60*1024)+`client.createItem();`+"\n")

	g := agentGraph{Result: &compiler.Result{Root: root}}
	cfg := appcfg.Config{Frontends: map[string]appcfg.FrontendConfig{"web": {Root: "web"}}}
	var files []string
	g.scanFrontendConsumers(cfg, map[string][]string{"createItem": {"items/operation/create_item"}}, nil, nil, func(_ string, edge agentUsageEdge) {
		files = append(files, edge.File)
	})
	if len(files) != 1 || files[0] != "web/src/App.tsx" {
		t.Fatalf("scanned frontend files = %v, want [web/src/App.tsx]", files)
	}
}
