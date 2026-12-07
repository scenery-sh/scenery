package compiler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInlineOperationRecordsAndTenantParamCompileAndInherit(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/inline\n\ngo 1.27.0\n")
	writeFile("app.scn", `workspace {}
go_module "application" {
  root        = "."
  import_path = "example.com/inline"
}
go_toolchain "application" { version = "1.27.4" }
go_target "dev" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
}
application "inline_demo" {}
http_gateway "public_api" {
  exposure = "internet"
  base_path = "/"
  cors = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded = std.forwarded_headers.reject
}
authentication "session" {
  provider = std.provider.standard_auth
  scheme   = "session"
}
authorization "member" {
  principal = std.type.authenticated_principal
  strategy  = "deny_unless_allowed"
  rule "signed_in" { allow = principal.uid != "" }
}
pipeline "http" {}
module "notes" {
  source = "./notes"
  inputs = {
    gateway        = http_gateway.public_api
    authentication = authentication.session
    authorization  = authorization.member
    http_pipeline  = pipeline.http
  }
}
`)
	writeFile("notes/package.scn", `package "notes" {
  go_contract {
    import_path = "example.com/inline/notes/scenerycontract"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "authentication" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "notes" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = var.authentication
    authorization  = var.authorization
    pipeline       = var.http_pipeline
    exposure       = "internet"
    auto_bind      = true
    tenant_param   = "tenant_id"
  }
}

operation "create_note" {
  input {
    field "tenant_id" { type = string }
    field "body" { type = string }
  }
  result "ok" {
    field "id" { type = string }
    field "body" { type = string }
  }
  handler { method = "CreateNote" }
  http {
    method = "POST"
    path   = "/v1/tenants/{tenant_id}/notes"
  }
}

operation "health" {
  input = std.type.unit
  result "ok" {
    field "status" { type = string }
  }
  handler { method = "Health" }
  http {
    method = "GET"
    path   = "/v1/notes/health"
  }
}
`)

	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile returned error: %v", err)
	}
	if len(result.Diagnostics) > 0 {
		t.Fatalf("unexpected diagnostics: %+v", result.Diagnostics)
	}

	byAddr := resourcesByAddress(result.Manifest)
	if _, ok := byAddr["notes/record/create_note_input"]; !ok {
		t.Fatal("expected synthetic record notes/record/create_note_input")
	}
	if _, ok := byAddr["notes/record/create_note_ok_result"]; !ok {
		t.Fatal("expected synthetic record notes/record/create_note_ok_result")
	}
	if _, ok := byAddr["notes/record/health_ok_result"]; !ok {
		t.Fatal("expected synthetic record notes/record/health_ok_result")
	}

	createBinding := byAddr["notes/binding/create_note_http"]
	createHTTP, _ := createBinding.Spec["http"].(map[string]any)
	if got := stringValue(createHTTP["tenant_param"]); got != "tenant_id" {
		t.Fatalf("create_note_http tenant_param = %q, want tenant_id", got)
	}
	if got := namedChildren(createHTTP, "path_parameter"); len(got) != 1 || stringValue(got[0]["name"]) != "tenant_id" {
		t.Fatalf("expected auto_bind to map inline input tenant_id path_parameter, got %+v", got)
	}

	healthBinding := byAddr["notes/binding/health_http"]
	healthHTTP, _ := healthBinding.Spec["http"].(map[string]any)
	if got := stringValue(healthHTTP["tenant_param"]); got != "" {
		t.Fatalf("health_http should not inherit tenant_param when path lacks {tenant_id}, got %q", got)
	}
}

func TestTenantParamRejectsMissingPathParamAndInlineOutcomeErrors(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/badinline\n\ngo 1.27.0\n")
	writeFile("app.scn", `workspace {}
go_module "application" {
  root        = "."
  import_path = "example.com/inline"
}
go_toolchain "application" { version = "1.27.4" }
go_target "dev" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
}
application "bad_inline" {}
http_gateway "public_api" {
  exposure = "internet"
  base_path = "/"
  cors = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded = std.forwarded_headers.reject
}
authentication "session" {
  provider = std.provider.standard_auth
  scheme   = "session"
}
authorization "member" {
  principal = std.type.authenticated_principal
  strategy  = "deny_unless_allowed"
  rule "signed_in" { allow = principal.uid != "" }
}
pipeline "http" {}
module "notes" {
  source = "./notes"
  inputs = {
    gateway        = http_gateway.public_api
    authentication = authentication.session
    authorization  = authorization.member
    http_pipeline  = pipeline.http
  }
}
`)
	writeFile("notes/package.scn", `package "notes" {
  go_contract {
    import_path = "example.com/inline/notes/scenerycontract"
  }
}
input "gateway" { type = resource_ref("http_gateway") }
input "authentication" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "notes" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = var.authentication
    authorization  = var.authorization
    pipeline       = var.http_pipeline
    exposure       = "internet"
  }
}

operation "bad_route" {
  input = std.type.unit
  result "ok" {
    type = std.type.unit
    field "extra" { type = string }
  }
  handler { method = "BadRoute" }
  http {
    method       = "GET"
    path         = "/v1/notes"
    tenant_param = "tenant_id"
  }
}
`)

	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	var messages []string
	for _, d := range result.Diagnostics {
		messages = append(messages, d.Code+": "+d.Message)
	}
	joined := strings.Join(messages, "\n")
	if !strings.Contains(joined, "cannot specify both type and inline field blocks") {
		t.Fatalf("expected inline outcome conflict diagnostic, got:\n%s", joined)
	}
	if !strings.Contains(joined, "HTTP tenant_param tenant_id must match a declared path parameter") {
		t.Fatalf("expected tenant_param path mismatch diagnostic, got:\n%s", joined)
	}
}
