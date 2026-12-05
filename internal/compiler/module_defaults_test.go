package compiler

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestModuleDefaultsManagedContractRootsAndAutoContractGoTarget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	appSCN := `
workspace {
  managed_generated_roots = ["internal/scenerygen"]
}

application "demo" {}

go_module "application" {
  root        = "."
  import_path = "example.test/demo"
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
}

http_gateway "public" {
  exposure        = "internet"
  base_path       = "/"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

http_gateway "admin" {
  exposure        = "internal"
  base_path       = "/admin"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

authentication "session" {
  provider = std.provider.standard_auth
  scheme   = "session"
}

authorization "authenticated" {
  principal = string
  rule "allow_all" {
    allow = true
  }
}

pipeline "http" {}

module_defaults {
  inputs = {
    gateway        = http_gateway.public
    authentication = authentication.session
    authorization  = authorization.authenticated
    http_pipeline  = pipeline.http
    unused_default = "ignored_when_undeclared"
  }
}

module "items" {
  source = "./items"
}

module "admin_items" {
  source = "./solar/admin_items"
  inputs = {
    gateway = http_gateway.admin
  }
}
`
	if err := os.WriteFile(filepath.Join(root, "app.scn"), []byte(appSCN), 0o644); err != nil {
		t.Fatal(err)
	}

	itemsPkg := `
package "items" {
  go_contract {
    import_path = "example.test/demo/items"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "authentication" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "items" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = var.authentication
    authorization  = var.authorization
    pipeline       = var.http_pipeline
  }
}

record "item" {
  field "id" { type = string }
}

operation "ping" {
  input = std.type.unit
  handler { method = "Ping" }
  result "success" { type = record.item }
  http {
    method = "GET"
    path   = "/items/ping"
  }
}
`
	adminPkg := `
package "admin_items" {
  go_contract {
    import_path = "example.test/demo/solar/admin_items"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "authentication" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "admin_items" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = var.authentication
    authorization  = var.authorization
    pipeline       = var.http_pipeline
  }
}

record "item" {
  field "id" { type = string }
}

operation "ping" {
  input = std.type.unit
  handler { method = "Ping" }
  result "success" { type = record.item }
  http {
    method = "GET"
    path   = "/ping"
  }
}
`
	for rel, content := range map[string]string{
		"items/package.scn":             itemsPkg,
		"solar/admin_items/package.scn": adminPkg,
	} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !result.Valid() {
		t.Fatalf("expected valid contract, got diagnostics: %+v", result.Diagnostics)
	}

	byAddr := map[string]Resource{}
	for _, r := range result.Manifest.Resources {
		byAddr[r.Address] = r
	}

	// Verify inherited gateway vs explicit override.
	if got := refOrString(byAddr["items/binding/ping_http"].Spec["gateway"]); got != "http_gateway.public" {
		t.Fatalf("items gateway = %q, want http_gateway.public", got)
	}
	if got := refOrString(byAddr["admin_items/binding/ping_http"].Spec["gateway"]); got != "http_gateway.admin" {
		t.Fatalf("admin_items gateway = %q, want http_gateway.admin", got)
	}

	// Verify ManagedGeneratedRoots auto-includes local module scenerycontract directories.
	managed, err := ManagedGeneratedRoots(result)
	if err != nil {
		t.Fatalf("ManagedGeneratedRoots: %v", err)
	}
	for _, want := range []string{"internal/scenerygen", "items/scenerycontract", "solar/admin_items/scenerycontract"} {
		if !slices.Contains(managed, want) {
			t.Fatalf("ManagedGeneratedRoots = %v, missing %q", managed, want)
		}
	}

	// Verify contract go_target auto-populated packages.
	contractTarget := byAddr["app/go_target/contract_check"]
	gotPkgs := stringValues(contractTarget.Spec["packages"])
	wantPkgs := []string{"./items/scenerycontract", "./solar/admin_items/scenerycontract"}
	if !slices.Equal(gotPkgs, wantPkgs) {
		t.Fatalf("contract_check packages = %v, want %v", gotPkgs, wantPkgs)
	}
}

func TestAutoGoTargetContractPackagesOrderIndependent(t *testing.T) {
	t.Parallel()
	makeResources := func(childFirst bool) []Resource {
		parent := Resource{
			Address: "app/go_target/base_contract",
			Kind:    "scenery.go-target",
			Name:    "base_contract",
			Module:  "app",
			Spec: map[string]any{
				"role":      "contract",
				"platform":  "host",
				"toolchain": map[string]any{"$ref": "go_toolchain.app"},
				"module":    map[string]any{"$ref": "go_module.root"},
			},
		}
		child := Resource{
			Address: "app/go_target/sub_contract",
			Kind:    "scenery.go-target",
			Name:    "sub_contract",
			Module:  "app",
			Spec: map[string]any{
				"extends": map[string]any{"$ref": "go_target.base_contract"},
				"module":  map[string]any{"$ref": "go_module.sub"},
			},
		}
		common := []Resource{
			{Address: "app/go_module/root", Kind: "scenery.go-module", Name: "root", Module: "app", Spec: map[string]any{"root": "."}},
			{Address: "app/go_module/sub", Kind: "scenery.go-module", Name: "sub", Module: "app", Spec: map[string]any{"root": "submod"}},
			{Address: "app/module/items", Kind: "scenery.module", Name: "items", Module: "app", Spec: map[string]any{"workspace_package_root": "items", "package": map[string]any{"go_contract": map[string]any{"import_path": "example.test/items"}}}},
			{Address: "app/module/sub_items", Kind: "scenery.module", Name: "sub_items", Module: "app", Spec: map[string]any{"workspace_package_root": "submod/svc", "package": map[string]any{"go_contract": map[string]any{"import_path": "example.test/submod/svc"}}}},
		}
		if childFirst {
			return append([]Resource{child, parent}, common...)
		}
		return append([]Resource{parent, child}, common...)
	}

	for _, childFirst := range []bool{false, true} {
		resources := makeResources(childFirst)
		applyGoTargetContractPackageDefaults(resources)
		byAddr := map[string]Resource{}
		for _, r := range resources {
			byAddr[r.Address] = r
		}
		if got := stringValues(byAddr["app/go_target/base_contract"].Spec["packages"]); !slices.Equal(got, []string{"./items/scenerycontract"}) {
			t.Fatalf("childFirst=%v base_contract packages = %v, want [./items/scenerycontract]", childFirst, got)
		}
		if got := stringValues(byAddr["app/go_target/sub_contract"].Spec["packages"]); !slices.Equal(got, []string{"./svc/scenerycontract"}) {
			t.Fatalf("childFirst=%v sub_contract packages = %v, want [./svc/scenerycontract]", childFirst, got)
		}
	}
}
