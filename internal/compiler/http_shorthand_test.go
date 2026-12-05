package compiler

import (
	"os"
	"path/filepath"
	"testing"
)

func writeHTTPShorthandFixture(t *testing.T, pkgSource string) string {
	t.Helper()
	root := t.TempDir()
	appSCN := `
workspace {
  managed_generated_roots = ["generated"]
}

application "demo" {
  go_contract {
    import_path = "example.test/demo"
  }
}

http_gateway "public" {
  exposure        = "internet"
  base_path       = "/"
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

module "items" {
  source = "./solar/items"
  inputs = {
    gateway        = http_gateway.public
    authentication = authentication.session
    authorization  = authorization.authenticated
    http_pipeline  = pipeline.http
  }
}
`
	if err := os.WriteFile(filepath.Join(root, "app.scn"), []byte(appSCN), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(root, "solar", "items")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.scn"), []byte(pkgSource), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestHTTPShorthandExpandsDefaultsProblemsExecutionsAndResponses(t *testing.T) {
	t.Parallel()
	pkgSCN := `
package "items" {
  go_contract {
    import_path = "example.test/demo/solar/items"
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
    timeout        = "45s"
  }
}

record "get_item_input" {
  field "id" { type = string }
}

record "item" {
  field "id" { type = string }
}

operation "get_item" {
  input    = record.get_item_input
  problems = ["invalid_input", "not_found"]
  handler { method = "GetItem" }
  result "success" { type = record.item }

  http {
    method = "GET"
    path   = "/items/{id}"
    path_parameter "id" { to = operation.get_item.input.id }
  }
}

operation "delete_item" {
  input    = record.get_item_input
  problems = ["not_found", "conflict"]
  handler { method = "DeleteItem" }
  result "success" { type = std.type.unit }

  http {
    method  = "DELETE"
    path    = "/items/{id}"
    timeout = "15s"
    path_parameter "id" { to = operation.delete_item.input.id }
  }
}

operation "public_ping" {
  input = std.type.unit
  handler { method = "PublicPing" }
  result "ok" { type = string }
}

binding "public_ping_http" {
  operation      = operation.public_ping
  authentication = std.authentication.none
  authorization  = std.authorization.public

  http {
    method = "GET"
    path   = "/ping"
  }
}
`
	root := writeHTTPShorthandFixture(t, pkgSCN)
	compiled, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !compiled.Valid() {
		t.Fatalf("expected valid compile, got diagnostics: %#v", compiled.Diagnostics)
	}

	byAddr := resourcesByAddress(compiled.Manifest)

	// Single-service defaulting + problems expansion on get_item.
	getOp, ok := byAddr["items/operation/get_item"]
	if !ok {
		t.Fatal("missing items/operation/get_item")
	}
	if got := refString(getOp.Spec["service"]); got != "service.items" {
		t.Fatalf("get_item service = %q, want service.items", got)
	}
	if getOp.Spec["problems"] != nil || getOp.Spec["http"] != nil {
		t.Fatalf("expanded operation retained shorthand fields: %#v", getOp.Spec)
	}
	errNames := map[string]bool{}
	for _, errVariant := range namedChildren(getOp.Spec, "error") {
		errNames[stringValue(errVariant["name"])] = refOrString(errVariant["type"]) == "std.type.problem"
	}
	if !errNames["invalid_input"] || !errNames["not_found"] {
		t.Fatalf("expanded errors = %#v, want invalid_input and not_found", errNames)
	}

	// Expanded binding for get_item inherits service.http_defaults, directory group prefix, and auto responses.
	getBinding, ok := byAddr["items/binding/get_item_http"]
	if !ok {
		t.Fatal("missing expanded binding items/binding/get_item_http")
	}
	if !IsOperationExpandedHTTPBinding(getBinding) {
		t.Fatalf("expected operation-expanded HTTP binding lineage, got %#v", getBinding.Origin)
	}
	if got := refString(getBinding.Spec["execution"]); got != "execution.get_item_direct" {
		t.Fatalf("get_item_http execution = %q, want execution.get_item_direct", got)
	}
	getExec, ok := byAddr["items/execution/get_item_direct"]
	if !ok || stringValue(getExec.Spec["mode"]) != "direct" {
		t.Fatalf("missing/invalid direct execution: %#v", getExec)
	}
	if got := stringValue(getExec.Spec["timeout"].(map[string]any)["nanoseconds"]); got != "45000000000" {
		t.Fatalf("get_item_direct timeout = %#v, want 45s", getExec.Spec["timeout"])
	}
	httpSpec, _ := getBinding.Spec["http"].(map[string]any)
	if got := stringValue(httpSpec["path"]); got != "/solar/items/{id}" {
		t.Fatalf("get_item_http path = %q, want /solar/items/{id}", got)
	}
	responses := map[string]string{}
	for _, resp := range namedChildren(httpSpec, "response") {
		responses[refOrString(resp["when"])] = stringValue(resp["status"])
	}
	for when, want := range map[string]string{"result.success": "200", "error.invalid_input": "400", "error.not_found": "404"} {
		if responses[when] != want {
			t.Fatalf("get_item_http response[%s] = %q, want %q", when, responses[when], want)
		}
	}

	// delete_item uses unit result -> 204 without body and per-operation timeout override 15s.
	deleteBinding := byAddr["items/binding/delete_item_http"]
	deleteHTTP, _ := deleteBinding.Spec["http"].(map[string]any)
	for _, resp := range namedChildren(deleteHTTP, "response") {
		if refOrString(resp["when"]) == "result.success" {
			if stringValue(resp["status"]) != "204" || resp["body"] != nil {
				t.Fatalf("delete_item unit result = %#v, want 204 without body", resp)
			}
		}
	}
	deleteExec := byAddr["items/execution/delete_item_direct"]
	if got := stringValue(deleteExec.Spec["timeout"].(map[string]any)["nanoseconds"]); got != "15000000000" {
		t.Fatalf("delete_item_direct timeout = %#v, want 15s", deleteExec.Spec["timeout"])
	}

	// Standalone binding inherits gateway/pipeline, overrides auth/authz, gets implicit direct execution.
	pingBinding := byAddr["items/binding/public_ping_http"]
	if got := refOrString(pingBinding.Spec["authentication"]); got != "std.authentication.none" {
		t.Fatalf("public_ping_http auth = %q, want std.authentication.none", got)
	}
	if got := refString(pingBinding.Spec["execution"]); got != "execution.public_ping_http_direct" {
		t.Fatalf("public_ping_http execution = %q, want execution.public_ping_http_direct", got)
	}
	if _, ok := byAddr["items/execution/public_ping_http_direct"]; !ok {
		t.Fatal("missing implicit direct execution items/execution/public_ping_http_direct")
	}

	// Source view preserves authored shorthand fields before expansion.
	sourceByAddr := resourcesByAddress(compiled.ViewManifests["source"])
	sourceOp := sourceByAddr["items/operation/get_item"]
	if sourceOp.Spec["problems"] == nil || sourceOp.Spec["http"] == nil {
		t.Fatalf("source view lost authored shorthand fields: %#v", sourceOp.Spec)
	}
}

func TestHTTPShorthandRejectsInvalidProblemsAndConflictingTimeout(t *testing.T) {
	t.Parallel()
	pkgSCN := `
package "items" {
  go_contract {
    import_path = "example.test/demo/solar/items"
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

operation "bad_problems" {
  input    = std.type.unit
  problems = ["not_found", "not_found", "made_up_error"]
  handler { method = "BadProblems" }
  result "ok" { type = string }

  http {
    method    = "GET"
    path      = "/bad"
    execution = execution.explicit_direct
    timeout   = "10s"
  }
}

execution "explicit_direct" {
  operation = operation.bad_problems
  mode      = "direct"
  timeout   = "30s"
}
`
	root := writeHTTPShorthandFixture(t, pkgSCN)
	compiled, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !hasDiagnostic(compiled.Diagnostics, "SCN2005") {
		t.Fatalf("expected SCN2005 for invalid/duplicate problems, got %#v", compiled.Diagnostics)
	}
	if !hasDiagnostic(compiled.Diagnostics, "SCN2001") {
		t.Fatalf("expected SCN2001 for specifying both execution and timeout, got %#v", compiled.Diagnostics)
	}
}
