package compiler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDurableConcurrencyPerKeyLimitValidation(t *testing.T) {
	compileWith := func(t *testing.T, concurrencyBlock string) *Result {
		t.Helper()
		dir := t.TempDir()
		appSCN := `
application "demo" {}
provider "durable" { source = "registry.scenery.dev/core/durable" }
execution_engine "tasks" {
  provider = provider.durable
  lifecycle = "managed"
  require_capabilities = ["execution.durable/v1"]
}
module "jobs" {
  source = "./jobs"
  inputs = { engine = execution_engine.tasks }
}
`
		pkgSCN := `
package "jobs" {}
input "engine" {
  type = resource_ref("execution_engine")
  phase = "deployment"
  requires = ["execution.durable/v1"]
}
service "jobs" {
  runtime = "go"
  implementation { constructor = "NewService" }
}
record "run_input" {
  field "tenant_key" { type = string }
}
record "run_result" {}
operation "run" {
  service = service.jobs
  input = record.run_input
  handler { method = "Run" }
  result "ok" { type = record.run_result }
}
execution "run_durable" {
  operation = operation.run
  mode = "durable"
  engine = var.engine
  revision = 1
  timeout = "60s"
  lease = "30s"
  attempts = 2
  retry {
    strategy = "exponential"
    initial = "5s"
    factor = 2
    maximum = "60s"
  }
  retention {
    success = "1w"
    failure = "1w"
  }
  ` + concurrencyBlock + `
}
`
		if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "app.scn"), []byte(appSCN), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "jobs", "package.scn"), []byte(pkgSCN), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := Compile(dir)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	okRes := compileWith(t, "concurrency {\n  key = input.tenant_key\n  limit = 4\n  per_key_limit = 1\n}")
	for _, d := range okRes.Diagnostics {
		if d.Severity == "error" && (strings.HasPrefix(d.Code, "SCN1") || d.Code == "SCN2209") {
			t.Fatalf("unexpected compile error: %+v", d)
		}
	}

	badExceeds := compileWith(t, "concurrency {\n  key = input.tenant_key\n  limit = 2\n  per_key_limit = 4\n}")
	if !hasDiagnostic(badExceeds.Diagnostics, "SCN2209") {
		t.Fatalf("expected SCN2209 when per_key_limit > limit, got: %+v", badExceeds.Diagnostics)
	}

	badZero := compileWith(t, "concurrency {\n  key = input.tenant_key\n  limit = 2\n  per_key_limit = 0\n}")
	if !hasDiagnostic(badZero.Diagnostics, "SCN2209") {
		t.Fatalf("expected SCN2209 when per_key_limit <= 0, got: %+v", badZero.Diagnostics)
	}
}
