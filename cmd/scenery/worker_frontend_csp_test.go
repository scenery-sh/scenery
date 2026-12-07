package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
)

func TestSelectWorkerFrontendProjectsDeclarativeCSP(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Resolve symlinks on macOS (/var -> /private/var) to match EvalSymlinks check.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	appSCN := `
application "demo" {}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/"
  cors            = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
  frontend_csp {
    report_only     = false
    nonce           = true
    default_src     = ["'self'"]
    script_src      = ["'self'"]
    connect_src     = ["'self'"]
    frame_ancestors = ["'none'"]
    dev {
      report_only = true
      connect_src = ["'self'", "ws:", "wss:"]
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(root, "app.scn"), []byte(appSCN), 0o600); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile(root)
	if err != nil {
		t.Fatal(err)
	}
	if !compiled.Valid() {
		t.Fatalf("unexpected compile diagnostics: %+v", compiled.Diagnostics)
	}

	cfg := app.Config{
		Name: "demo",
		Frontends: map[string]app.FrontendConfig{
			"web": {Root: "web", Adapter: "vite", Mode: "static"},
		},
	}
	frontend, err := selectWorkerFrontend(root, cfg, compiled)
	if err != nil {
		t.Fatalf("selectWorkerFrontend failed: %v", err)
	}
	if frontend == nil || frontend.CSP == nil {
		t.Fatalf("expected frontend with projected CSP, got %+v", frontend)
	}
	if !frontend.CSP.Prod.Nonce || frontend.CSP.Prod.ReportOnly {
		t.Fatalf("unexpected prod CSP flags: %+v", frontend.CSP.Prod)
	}
	if !slices.Equal(frontend.CSP.Prod.Directives["frame-ancestors"], []string{"'none'"}) {
		t.Fatalf("unexpected prod frame-ancestors: %v", frontend.CSP.Prod.Directives["frame-ancestors"])
	}
	if frontend.CSP.Dev == nil || !frontend.CSP.Dev.ReportOnly || !frontend.CSP.Dev.Nonce {
		t.Fatalf("unexpected dev CSP: %+v", frontend.CSP.Dev)
	}
	if !slices.Equal(frontend.CSP.Dev.Directives["connect-src"], []string{"'self'", "ws:", "wss:"}) {
		t.Fatalf("unexpected dev connect-src: %v", frontend.CSP.Dev.Directives["connect-src"])
	}

	raw, err := json.Marshal(frontend)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["csp"].(map[string]any); !ok {
		t.Fatalf("expected csp object in workerFrontend JSON, got %s", string(raw))
	}
}
