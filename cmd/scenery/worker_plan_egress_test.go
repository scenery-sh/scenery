package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"scenery.sh/internal/compiler"
)

func TestWorkerPlanProjectsServiceEgressPolicy(t *testing.T) {
	dir := t.TempDir()
	appSCN := `
application "demo" {}
module "hooks" {
  source = "./hooks"
}
module "plain" {
  source = "./plain"
}
`
	hooksSCN := `
package "hooks" {
  go_contract { import_path = "example.com/demo/hooks" }
}
service "hooks" {
  runtime = "go"
  implementation { constructor = "NewService" }
  egress {
    allowed_hosts      = ["API.Example.com.", "*.hooks.example.com"]
    allow_http         = true
    max_response_bytes = 1048576
    max_redirects      = 0
    timeout            = "12s"
  }
}
record "ping_in" {}
record "ping_out" {}
operation "ping" {
  service = service.hooks
  input   = record.ping_in
  handler { method = "Ping" }
  result "ok" { type = record.ping_out }
}
`
	plainSCN := `
package "plain" {
  go_contract { import_path = "example.com/demo/plain" }
}
service "plain" {
  runtime = "go"
  implementation { constructor = "NewService" }
}
record "ping_in" {}
record "ping_out" {}
operation "ping" {
  service = service.plain
  input   = record.ping_in
  handler { method = "Ping" }
  result "ok" { type = record.ping_out }
}
`
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.scn"), []byte(appSCN), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks", "package.scn"), []byte(hooksSCN), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plain", "package.scn"), []byte(plainSCN), 0o600); err != nil {
		t.Fatal(err)
	}

	compiled, err := compiler.Compile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !compiled.Valid() {
		t.Fatalf("compile failed: %+v", compiled.Diagnostics)
	}
	workers, err := projectWorkerServices(compiled.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 2 {
		t.Fatalf("expected 2 workers, got %d", len(workers))
	}
	for _, w := range workers {
		switch w.Name {
		case "hooks":
			if w.Egress == nil {
				t.Fatal("expected egress plan on hooks service")
			}
			if !w.Egress.AllowHTTP {
				t.Fatal("expected AllowHTTP=true")
			}
			if w.Egress.MaxResponseBytes != 1048576 {
				t.Fatalf("MaxResponseBytes = %d, want 1048576", w.Egress.MaxResponseBytes)
			}
			if w.Egress.MaxRedirects == nil || *w.Egress.MaxRedirects != 0 {
				t.Fatalf("MaxRedirects = %v, want *0", w.Egress.MaxRedirects)
			}
			if w.Egress.TimeoutNanos != int64(12*time.Second) {
				t.Fatalf("TimeoutNanos = %d, want %d", w.Egress.TimeoutNanos, int64(12*time.Second))
			}
			if len(w.Egress.AllowedHosts) != 2 || w.Egress.AllowedHosts[0] != "api.example.com" || w.Egress.AllowedHosts[1] != "*.hooks.example.com" {
				t.Fatalf("AllowedHosts = %#v", w.Egress.AllowedHosts)
			}
		case "plain":
			if w.Egress != nil {
				t.Fatalf("expected nil egress plan on plain service, got %+v", w.Egress)
			}
		}
	}
}
