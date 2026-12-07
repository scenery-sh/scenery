package compiler

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServiceEgressValidation(t *testing.T) {
	t.Parallel()

	compileWith := func(t *testing.T, egressBlock string) *Result {
		t.Helper()
		dir := t.TempDir()
		appSCN := `
application "demo" {}
module "hooks" {
  source = "./hooks"
}
`
		pkgSCN := `
package "hooks" {}
service "hooks" {
  runtime = "go"
  implementation { constructor = "NewService" }
  ` + egressBlock + `
}
`
		if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "app.scn"), []byte(appSCN), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "hooks", "package.scn"), []byte(pkgSCN), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := Compile(dir)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	t.Run("empty egress block grants capability with defaults", func(t *testing.T) {
		res := compileWith(t, `egress {}`)
		if !res.Valid() {
			t.Fatalf("expected valid egress block, got diagnostics: %+v", res.Diagnostics)
		}
	})

	t.Run("full valid egress block", func(t *testing.T) {
		res := compileWith(t, `egress {
  allowed_hosts      = ["api.stripe.com", "*.hooks.example.com"]
  allow_http         = false
  max_response_bytes = 2097152
  max_redirects      = 0
  timeout            = "10s"
}`)
		if !res.Valid() {
			t.Fatalf("expected valid egress block, got diagnostics: %+v", res.Diagnostics)
		}
	})

	t.Run("rejects invalid host patterns", func(t *testing.T) {
		cases := []string{
			`egress { allowed_hosts = ["*"] }`,
			`egress { allowed_hosts = ["*.com"] }`,
			`egress { allowed_hosts = ["intranet"] }`,
			`egress { allowed_hosts = ["api.example.com.."] }`,
			`egress { allowed_hosts = ["https://api.example.com"] }`,
			`egress { allowed_hosts = ["api.example.com/path"] }`,
			`egress { allowed_hosts = ["api.example.com:8080"] }`,
		}
		for _, block := range cases {
			res := compileWith(t, block)
			if !hasDiagnostic(res.Diagnostics, "SCN2013") {
				t.Fatalf("expected SCN2013 for %s, got: %+v", block, res.Diagnostics)
			}
		}
	})

	t.Run("rejects out-of-range limits and timeout", func(t *testing.T) {
		cases := []string{
			`egress { max_response_bytes = 0 }`,
			`egress { max_response_bytes = 33554432 }`,
			`egress { max_redirects = 11 }`,
			`egress { timeout = "120s" }`,
		}
		for _, block := range cases {
			res := compileWith(t, block)
			if !hasDiagnostic(res.Diagnostics, "SCN2013") && !hasDiagnostic(res.Diagnostics, "SCN1020") {
				t.Fatalf("expected egress diagnostic for %s, got: %+v", block, res.Diagnostics)
			}
		}
	})
}
