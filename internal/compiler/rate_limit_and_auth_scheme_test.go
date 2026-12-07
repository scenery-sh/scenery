package compiler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeM3Fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return root
}

func TestRateLimitAndAuthSchemesCompileAndValidate(t *testing.T) {
	t.Parallel()
	pkgSCN := `
package "media_api" {
  go_contract {
    import_path = "example.test/demo/media_api"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "api_auth" { type = resource_ref("authentication") }
input "media_auth" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "media_api" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = var.api_auth
    authorization  = var.authorization
    pipeline       = var.http_pipeline
    rate_limit {
      per_minute = 120
      burst      = 30
      key        = "api_key"
    }
  }
}

record "empty_input" {}
record "ok_result" {
  field "ok" { type = bool }
}

operation "read_data" {
  input = record.empty_input
  handler { method = "ReadData" }
  result "success" { type = record.ok_result }
  http {
    method = "GET"
    path   = "/v1/data"
  }
}

operation "write_data" {
  input = record.empty_input
  handler { method = "WriteData" }
  result "success" { type = record.ok_result }
  http {
    method = "POST"
    path   = "/v1/data"
    rate_limit {
      per_minute = 10
      key        = "tenant"
    }
  }
}

operation "serve_asset" {
  input = record.empty_input
  handler { method = "ServeAsset" }
  result "success" { type = record.ok_result }
  http {
    method         = "GET"
    path           = "/v1/asset"
    authentication = var.media_auth
  }
}
`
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

authentication "api_auth" {
  provider = std.provider.standard_auth
  scheme   = "session_or_api_key"
}

authentication "media_auth" {
  provider = std.provider.standard_auth
  scheme   = "session_or_media_cookie"
}

authorization "scoped_authz" {
  principal = string
  strategy  = "deny_unless_allowed"
  rule "allow_session_or_scope" {
    allow = principal.auth_method == "session" || principal.auth_method == "media_cookie" || contains(principal.scopes, "maps:read")
  }
}

pipeline "http" {}

module "media_api" {
  source = "./media_api"
  inputs = {
    gateway       = http_gateway.public
    api_auth      = authentication.api_auth
    media_auth    = authentication.media_auth
    authorization = authorization.scoped_authz
    http_pipeline = pipeline.http
  }
}
`
	root := writeM3Fixture(t, map[string]string{
		"app.scn":               appSCN,
		"media_api/package.scn": pkgSCN,
	})
	res, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if !res.Valid() {
		t.Fatalf("unexpected diagnostics: %#v", res.Diagnostics)
	}
	byAddr := map[string]Resource{}
	for _, r := range res.Manifest.Resources {
		byAddr[r.Address] = r
	}
	readRL, ok := byAddr["media_api/binding/read_data_http"].Spec["http"].(map[string]any)["rate_limit"].(map[string]any)
	if !ok {
		t.Fatalf("read_data_http missing inherited rate_limit: %#v", byAddr["media_api/binding/read_data_http"].Spec["http"])
	}
	if pm, ok := integerValue(readRL["per_minute"]); !ok || pm != 120 {
		t.Fatalf("read_data_http per_minute = %v, want 120", readRL["per_minute"])
	}
	if burst, ok := integerValue(readRL["burst"]); !ok || burst != 30 {
		t.Fatalf("read_data_http burst = %v, want 30", readRL["burst"])
	}
	if stringValue(readRL["key"]) != "api_key" {
		t.Fatalf("read_data_http key = %v, want api_key", readRL["key"])
	}
	writeRL, ok := byAddr["media_api/binding/write_data_http"].Spec["http"].(map[string]any)["rate_limit"].(map[string]any)
	if !ok {
		t.Fatalf("write_data_http missing override rate_limit")
	}
	if pm, ok := integerValue(writeRL["per_minute"]); !ok || pm != 10 {
		t.Fatalf("write_data_http per_minute = %v, want 10", writeRL["per_minute"])
	}
	if stringValue(writeRL["key"]) != "tenant" {
		t.Fatalf("write_data_http key = %v, want tenant", writeRL["key"])
	}
}

func TestMediaCookieRejectsMutatingMethods(t *testing.T) {
	t.Parallel()
	pkgSCN := `
package "media_post" {
  go_contract {
    import_path = "example.test/demo/media_post"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "media_auth" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "media_post" {
  runtime = "go"
  implementation { constructor = "NewService" }
}

record "empty_input" {}
record "ok_result" {
  field "ok" { type = bool }
}

operation "mutate_asset" {
  input = record.empty_input
  handler { method = "MutateAsset" }
  result "success" { type = record.ok_result }
  http {
    gateway        = var.gateway
    authentication = var.media_auth
    authorization  = var.authorization
    pipeline       = var.http_pipeline
    method         = "POST"
    path           = "/v1/asset"
  }
}
`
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

authentication "media_auth" {
  provider = std.provider.standard_auth
  scheme   = "media_cookie"
}

authorization "authz" {
  principal = string
  rule "allow" {
    allow = true
  }
}

pipeline "http" {}

module "media_post" {
  source = "./media_post"
  inputs = {
    gateway       = http_gateway.public
    media_auth    = authentication.media_auth
    authorization = authorization.authz
    http_pipeline = pipeline.http
  }
}
`
	root := writeM3Fixture(t, map[string]string{
		"app.scn":                appSCN,
		"media_post/package.scn": pkgSCN,
	})
	res, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	found := false
	for _, d := range res.Diagnostics {
		if strings.Contains(d.Message, "media_cookie") && strings.Contains(d.Message, "GET or HEAD") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected GET/HEAD diagnostic for media_cookie POST route, got %#v", res.Diagnostics)
	}
}

func TestSharedRateLimitBucketsAcrossHTTPAndMCP(t *testing.T) {
	t.Parallel()
	pkgSCN := `
package "ai_api" {
  go_contract {
    import_path = "example.test/demo/ai_api"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "api_auth" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "ai_api" {
  runtime = "go"
  implementation { constructor = "NewService" }
}

record "empty_input" {}
record "ok_result" {
  field "ok" { type = bool }
}

operation "extract" {
  input = record.empty_input
  handler { method = "Extract" }
  result "success" { type = record.ok_result }
  http {
    gateway        = var.gateway
    authentication = var.api_auth
    authorization  = var.authorization
    pipeline       = var.http_pipeline
    method         = "POST"
    path           = "/v1/extract"
    rate_limit {
      bucket   = "ai_quota"
      per_hour = 60
      burst    = 5
      key      = "tenant"
    }
  }
}

binding "extract_mcp" {
  operation      = operation.extract
  protocol       = "mcp"
  delivery       = "call"
  authentication = std.authentication.inherit
  authorization  = var.authorization
  pipeline       = var.http_pipeline
  execution      = std.execution.direct
  mcp {
    name        = "extract"
    read_only   = false
    destructive = false
    idempotent  = false
    open_world  = false
    rate_limit {
      bucket   = "ai_quota"
      per_hour = 60
      burst    = 5
      key      = "tenant"
    }
  }
}

operation "public_hook" {
  input = record.empty_input
  handler { method = "PublicHook" }
  result "success" { type = record.ok_result }
  http {
    gateway        = var.gateway
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = var.http_pipeline
    method         = "POST"
    path           = "/v1/hook"
    rate_limit {
      bucket   = "webhook_global"
      per_hour = 1200
      key      = "global"
    }
  }
}
`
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

authentication "api_auth" {
  provider = std.provider.standard_auth
  scheme   = "session"
}

authorization "authz" {
  principal = string
  rule "allow" {
    allow = true
  }
}

pipeline "http" {}

module "ai_api" {
  source = "./ai_api"
  inputs = {
    gateway       = http_gateway.public
    api_auth      = authentication.api_auth
    authorization = authorization.authz
    http_pipeline = pipeline.http
  }
}
`
	root := writeM3Fixture(t, map[string]string{
		"app.scn":            appSCN,
		"ai_api/package.scn": pkgSCN,
	})
	res, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	if !res.Valid() {
		t.Fatalf("expected shared HTTP+MCP rate_limit bucket to compile, got %#v", res.Diagnostics)
	}

	// Conflicting shared bucket specs must fail compilation with SCN2115.
	conflicting := strings.Replace(pkgSCN, "burst    = 5\n      key      = \"tenant\"\n    }\n  }\n}\n\noperation \"public_hook\"", "burst    = 10\n      key      = \"tenant\"\n    }\n  }\n}\n\noperation \"public_hook\"", 1)
	badRoot := writeM3Fixture(t, map[string]string{
		"app.scn":            appSCN,
		"ai_api/package.scn": conflicting,
	})
	badRes, err := Compile(badRoot)
	if err != nil {
		t.Fatalf("Compile conflict error: %v", err)
	}
	foundConflict := false
	for _, d := range badRes.Diagnostics {
		if d.Code == "SCN2115" && strings.Contains(d.Message, "conflicts with") {
			foundConflict = true
		}
	}
	if !foundConflict {
		t.Fatalf("expected SCN2115 conflict diagnostic, got %#v", badRes.Diagnostics)
	}
}
