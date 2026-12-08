package compiler

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeLoweringTestFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSynthesizedBuiltinProvidersAndLockPlanningMatchExplicitContractRevision(t *testing.T) {
	t.Parallel()

	conciseRoot := t.TempDir()
	writeLoweringTestFiles(t, conciseRoot, map[string]string{
		"app.scn": `application "demo" {}

data_source "main" {
  provider = provider.postgres
}

data_source "blobs" {
  provider = provider.storage
  config   = { bucket = "blobs" }
}

execution_engine "jobs" {
  provider             = provider.durable
  lifecycle            = "managed"
  require_capabilities = ["execution.durable/v1"]
}
`,
	})
	plan, err := PlanBuiltinProviderLocks(conciseRoot)
	if err != nil {
		t.Fatalf("PlanBuiltinProviderLocks: %v", err)
	}
	if len(plan.Providers) != 3 {
		t.Fatalf("expected 3 synthesized builtin providers in lock plan, got %#v", plan.Providers)
	}
	if err := os.WriteFile(filepath.Join(conciseRoot, appLockFilename), plan.After, 0o644); err != nil {
		t.Fatal(err)
	}

	concise, err := Compile(conciseRoot)
	if err != nil || !concise.Valid() {
		t.Fatalf("concise compile failed: err=%v diagnostics=%#v", err, concise.Diagnostics)
	}

	explicitRoot := t.TempDir()
	writeLoweringTestFiles(t, explicitRoot, map[string]string{
		"app.scn": `application "demo" {}

provider "postgres" { source = "registry.scenery.dev/core/postgres" }
provider "storage" { source = "registry.scenery.dev/core/storage" }
provider "durable" { source = "registry.scenery.dev/core/durable" }

data_source "main" {
  provider = provider.postgres
}

data_source "blobs" {
  provider = provider.storage
  config   = { bucket = "blobs" }
}

execution_engine "jobs" {
  provider             = provider.durable
  lifecycle            = "managed"
  require_capabilities = ["execution.durable/v1"]
}
`,
		appLockFilename: string(plan.After),
	})
	explicit, err := Compile(explicitRoot)
	if err != nil || !explicit.Valid() {
		t.Fatalf("explicit compile failed: err=%v diagnostics=%#v", err, explicit.Diagnostics)
	}
	if concise.Manifest.ContractRevision != explicit.Manifest.ContractRevision {
		t.Fatalf("ContractRevision mismatch: concise=%s explicit=%s", concise.Manifest.ContractRevision, explicit.Manifest.ContractRevision)
	}
	// Declaration-only revision tracks app.lock.scn mutations.
	decl1, err := CompileDeclarationsUnvalidatedContext(context.Background(), conciseRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conciseRoot, appLockFilename), append(slices.Clone(plan.After), '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	decl2, err := CompileDeclarationsUnvalidatedContext(context.Background(), conciseRoot)
	if err != nil {
		t.Fatal(err)
	}
	if decl1.WorkspaceRevision == decl2.WorkspaceRevision {
		t.Fatalf("expected app.lock.scn change to update declaration workspace revision (%s)", decl1.WorkspaceRevision)
	}
}

func TestPolyglotToolchainsCoordinatesHandlersAndManagedRootsDefaults(t *testing.T) {
	t.Parallel()

	conciseRoot := t.TempDir()
	writeLoweringTestFiles(t, conciseRoot, map[string]string{
		"go.mod": "module example.test/poly\n\ngo 1.27\ntoolchain go1.27.0\n",
		"app.scn": `application "poly" {}

http_gateway "public_api" {
  exposure = "internet"
}

module "api" { source = "./api" }
module "guard" { source = "./guard" }
module "webworker" { source = "./webworker" }
module "analytics" { source = "./analytics" }

typescript_client "public_api" {
  package     = "@example/poly-client"
  output_root = "web/generated"
}

typescript_client "cached_api" {
  package         = "@example/poly-cached"
  output_root     = "web/cached-ignored"
  materialization = "cache"
}
`,
		"api/package.scn": `package "api" {}

service "api" {
  runtime = "go"
  http_defaults {
    gateway        = http_gateway.public_api
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
  }
}

operation "list_items" {
  input = std.type.unit
  result "ok" { type = string }
  http {
    method = "GET"
    path   = "/items"
  }
}

export "list_items" { value = operation.list_items }
`,
		"guard/Cargo.toml": "[package]\nname = \"poly_guard\" # inline comment\nversion = \"0.1.0\"\nedition = \"2024\"\n",
		"guard/package.scn": `package "guard" {}

service "guard" {
  runtime = "rust"
}

operation "check_url" {
  input = std.type.unit
  result "ok" { type = string }
}
`,
		"webworker/service.ts": "export const newService = () => ({ enrichLink: async () => ({}) });\n",
		"webworker/package.scn": `package "webworker" {}

service "webworker" {
  runtime = "ts"
}

operation "enrich_link" {
  input = std.type.unit
  result "ok" { type = string }
}
`,
		"analytics/service.py": "def new_service(input):\n    return None\n",
		"analytics/package.scn": `package "analytics" {}

service "analytics" {
  runtime = "python"
}

operation "record_click" {
  input = std.type.unit
  result "ok" { type = string }
}
`,
	})

	result, err := Compile(conciseRoot)
	if err != nil || !result.Valid() {
		t.Fatalf("compile concise polyglot app: err=%v diagnostics=%#v", err, result.Diagnostics)
	}

	byAddr := resourcesByAddress(result.Manifest)
	if got := stringValue(byAddr["app/go_module/application"].Spec["import_path"]); got != "example.test/poly" {
		t.Fatalf("go_module import_path = %q", got)
	}
	if got := stringValue(byAddr["app/go_toolchain/application"].Spec["version"]); got != "1.27.0" {
		t.Fatalf("go_toolchain version = %q", got)
	}
	if got := stringValue(byAddr["app/rust_workspace/application"].Spec["root"]); got != "guard" {
		t.Fatalf("rust_workspace root = %q, want guard", got)
	}
	if got := stringValue(byAddr["app/rust_toolchain/application"].Spec["version"]); got != defaultRustToolchainVersion {
		t.Fatalf("rust_toolchain version = %q", got)
	}
	if got := stringValue(byAddr["app/js_toolchain/application"].Spec["version"]); got != defaultJSToolchainVersion {
		t.Fatalf("js_toolchain version = %q", got)
	}
	if got := stringValue(byAddr["app/python_toolchain/application"].Spec["version"]); got != defaultPythonToolchainVersion {
		t.Fatalf("python_toolchain version = %q", got)
	}

	// Verify inferred package contracts, constructors, and handler methods.
	checkModule := func(modName, contractField, contractKey, wantCoord, svcAddr, wantCtor, opAddr, wantMethod string) {
		t.Helper()
		pkgMeta, _ := byAddr["app/module/"+modName].Spec["package"].(map[string]any)
		coordMap, _ := pkgMeta[contractField].(map[string]any)
		if got := stringValue(coordMap[contractKey]); got != wantCoord {
			t.Fatalf("%s %s.%s = %q, want %q", modName, contractField, contractKey, got, wantCoord)
		}
		impl, _ := byAddr[svcAddr].Spec["implementation"].(map[string]any)
		if got := stringValue(impl["constructor"]); got != wantCtor {
			t.Fatalf("%s constructor = %q, want %q", svcAddr, got, wantCtor)
		}
		handler, _ := byAddr[opAddr].Spec["handler"].(map[string]any)
		if got := stringValue(handler["method"]); got != wantMethod {
			t.Fatalf("%s handler.method = %q, want %q", opAddr, got, wantMethod)
		}
	}
	checkModule("api", "go_contract", "import_path", "example.test/poly/api", "api/service/api", "NewService", "api/operation/list_items", "ListItems")
	checkModule("guard", "rust_contract", "crate", "poly_guard", "guard/service/guard", "new_service", "guard/operation/check_url", "check_url")
	checkModule("webworker", "js_contract", "entry", "service.ts", "webworker/service/webworker", "newService", "webworker/operation/enrich_link", "enrichLink")
	checkModule("analytics", "python_contract", "entry", "service.py", "analytics/service/analytics", "new_service", "analytics/operation/record_click", "record_click")

	// Verify gateway and TypeScript client defaults.
	gw := byAddr["app/http_gateway/public_api"]
	if stringValue(gw.Spec["base_path"]) != "/" || refOrString(gw.Spec["cors"]) != "std.cors.none" ||
		refOrString(gw.Spec["trusted_proxies"]) != "std.trusted_proxies.none" || refOrString(gw.Spec["forwarded"]) != "std.forwarded_headers.reject" {
		t.Fatalf("unexpected gateway defaults: %#v", gw.Spec)
	}
	tsClient := byAddr["app/typescript_client/public_api"]
	if stringValue(tsClient.Spec["module"]) != "esm" || stringValue(tsClient.Spec["runtime"]) != "fetch" || len(anyList(tsClient.Spec["gateways"])) != 1 {
		t.Fatalf("unexpected typescript_client defaults: %#v", tsClient.Spec)
	}

	// Verify ManagedGeneratedRoots includes internal/scenerygen and source TS output_root, but NOT cache TS output_root.
	managed, err := ManagedGeneratedRoots(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"internal/scenerygen", "web/generated", "api/scenerycontract", "guard/scenerycontract", "webworker/scenerycontract", "analytics/scenerycontract"} {
		if !slices.Contains(managed, want) {
			t.Fatalf("ManagedGeneratedRoots = %v, missing %q", managed, want)
		}
	}
	if slices.Contains(managed, "web/cached-ignored") {
		t.Fatalf("ManagedGeneratedRoots must not auto-include cache-materialized output_root: %v", managed)
	}

	// Verify declaredResourceFileInputs registered go.mod, root Cargo.toml (absent), and guard/Cargo.toml (present).
	inputs, err := WorkspaceRevisionInputs(result)
	if err != nil {
		t.Fatal(err)
	}
	inputStates := map[string]WorkspaceRevisionInput{}
	for _, in := range inputs {
		inputStates[in.Path] = in
	}
	for _, path := range []string{"go.mod", "guard/Cargo.toml"} {
		in, ok := inputStates[path]
		if !ok || !in.Present || in.Implementation {
			t.Fatalf("expected %s as present graph input, got %+v (all=%+v)", path, in, inputs)
		}
	}
	if in, ok := inputStates["Cargo.toml"]; !ok || in.Present || in.Implementation {
		t.Fatalf("expected absent root Cargo.toml to be tracked for workspace invalidation, got %+v", in)
	}

	// Non-exact go.mod version without toolchain line must fail closed with SCN6132.
	writeLoweringTestFiles(t, conciseRoot, map[string]string{
		"go.mod": "module example.test/poly\n\ngo 1.27\n",
	})
	nonExact, err := Compile(conciseRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !hasDiagnostic(nonExact.Diagnostics, "SCN6132") {
		t.Fatalf("expected SCN6132 for non-exact go.mod version, got %#v", nonExact.Diagnostics)
	}
}

func TestDirectSiblingModuleExportsOrderingCollisionCycleAndExternalIsolation(t *testing.T) {
	t.Parallel()

	// 1. Direct sibling references resolve regardless of alphabetical module order
	// ("alpha" consumes exports from "zeta", including wrapped optional type).
	root := t.TempDir()
	writeLoweringTestFiles(t, root, map[string]string{
		"app.scn": `application "siblings" {}

http_gateway "api" { exposure = "internet" }

execution_engine "jobs" {
  provider             = provider.durable
  lifecycle            = "managed"
  require_capabilities = ["execution.durable/v1"]
}

module "alpha" { source = "./alpha" }
module "zeta" { source = "./zeta" }
`,
		"zeta/package.scn": `package "zeta" {}

record "badge" {
  field "label" { type = string }
}

event "badge_issued" {
  payload = record.badge
}

service "zeta" { runtime = "go" }

operation "verify_badge" {
  input = record.badge
  result "ok" { type = bool }
}

execution "verify_direct" {
  operation = operation.verify_badge
  mode      = "direct"
  timeout   = "5s"
}

binding "verify_internal" {
  operation      = operation.verify_badge
  execution      = execution.verify_direct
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

export "badge" { value = record.badge }
export "badge_issued" { value = event.badge_issued }
export "verify_internal" { value = binding.verify_internal }
`,
		"alpha/package.scn": `package "alpha" {}

service "alpha" {
  runtime = "go"
  client "verifier" { binding = module.zeta.verify_internal }
}

operation "on_badge" {
  input = module.zeta.badge
  result "ok" { type = optional(module.zeta.badge) }
}

execution "on_badge_durable" {
  operation = operation.on_badge
  mode      = "durable"
  engine    = execution_engine.jobs
  revision  = 1
  timeout   = "10s"
  lease     = "5s"
  attempts  = 3
  retry {
    strategy = "exponential"
    initial  = "250ms"
    factor   = 2
    maximum  = "2s"
  }
  retention {
    success = "1d"
    failure = "1w"
  }
}

subscription "watch_badges" {
  event = module.zeta.badge_issued
  invoke {
    operation     = operation.on_badge
    execution     = execution.on_badge_durable
    authorization = std.authorization.application
    pipeline      = std.pipeline.empty
  }
}
`,
	})
	lockPlan, err := PlanBuiltinProviderLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, appLockFilename), lockPlan.After, 0o644); err != nil {
		t.Fatal(err)
	}

	compiled, err := Compile(root)
	if err != nil || !compiled.Valid() {
		t.Fatalf("sibling export compile failed: err=%v diagnostics=%#v", err, compiled.Diagnostics)
	}
	byAddr := resourcesByAddress(compiled.Manifest)
	sub := byAddr["alpha/subscription/watch_badges"]
	if got := refString(sub.Spec["event"]); got != "zeta/event/badge_issued" {
		t.Fatalf("subscription event = %q, want zeta/event/badge_issued", got)
	}
	if prov := sub.Origin.FieldProvenance["/spec/event"]; prov.ProvidedBy != "app/module/zeta/export/badge_issued" {
		t.Fatalf("unexpected sibling export provenance: %#v", prov)
	}

	// 2. Mutual sibling reference cycle reports SCN3009.
	cycleRoot := t.TempDir()
	writeLoweringTestFiles(t, cycleRoot, map[string]string{
		"app.scn": `application "cycle" {}
module "a" { source = "./a" }
module "b" { source = "./b" }
`,
		"a/package.scn": `package "a" {}
record "ra" {
  field "x" { type = module.b.rb }
}
export "ra" { value = record.ra }
`,
		"b/package.scn": `package "b" {}
record "rb" {
  field "y" { type = module.a.ra }
}
export "rb" { value = record.rb }
`,
	})
	cycled, err := Compile(cycleRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !hasDiagnostic(cycled.Diagnostics, "SCN3009") {
		t.Fatalf("expected SCN3009 for sibling cycle, got %#v", cycled.Diagnostics)
	}

	// 3. Collision between nested module name and root sibling module name reports SCN3010.
	collisionRoot := t.TempDir()
	writeLoweringTestFiles(t, collisionRoot, map[string]string{
		"app.scn": `application "collision" {}
module "shared" { source = "./shared" }
module "consumer" { source = "./consumer" }
`,
		"shared/package.scn": `package "shared" {}
record "item" {
  field "id" { type = string }
}
export "item" { value = record.item }
`,
		"consumer/child/package.scn": `package "child" {}
record "item" {
  field "id" { type = string }
}
export "item" { value = record.item }
`,
		"consumer/package.scn": `package "consumer" {}
module "shared" { source = "./child" }
record "wrapper" {
  field "v" { type = module.shared.item }
}
`,
	})
	collided, err := Compile(collisionRoot)
	if err != nil {
		t.Fatal(err)
	}
	foundCollision := false
	for _, d := range collided.Diagnostics {
		if d.Code == "SCN3010" && strings.Contains(d.Message, "collides with root sibling module shared") {
			foundCollision = true
		}
	}
	if !foundCollision {
		t.Fatalf("expected explicit SCN3010 collision diagnostic, got %#v", collided.Diagnostics)
	}

	// 4. External/locked packages cannot reference ambient root resources, root types, or sibling modules.
	extDiags := validateExternalPackageIsolation(
		[]Resource{
			{
				Address: "ext/service/svc",
				Kind:    "scenery.service",
				Name:    "svc",
				Module:  "ext",
				Spec: map[string]any{
					"runtime":    "go",
					"dependency": map[string]any{"name": "db", "instance": map[string]any{"$ref": "data_source.ambient"}},
					"client":     map[string]any{"name": "peer", "binding": map[string]any{"$ref": "module.sibling.internal_api"}},
				},
			},
			{
				Address: "ext/record/bad",
				Kind:    "scenery.record",
				Name:    "bad",
				Module:  "ext",
				Spec: map[string]any{
					"field": map[string]any{"name": "shared", "type": map[string]any{"$expression": "optional(record.root_shared)"}},
				},
			},
		},
		[]*Source{{External: true}},
		nil,
	)
	for _, code := range []string{"SCN1207", "SCN3010", "SCN1203"} {
		if !hasDiagnostic(extDiags, code) {
			t.Fatalf("expected %s in external package isolation diagnostics: %#v", code, extDiags)
		}
	}
}
