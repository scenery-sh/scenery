package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/compiler"
)

func TestSQLCAutoDiscoverSynthesizesConfigAndGeneratesWithoutSQLCYAML(t *testing.T) {
	root := t.TempDir()
	// Create a minimal valid Scenery app with two services (root + nested under solar/)
	// and NO sqlc.yaml on disk.
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(".scenery.json", `{
  "name": "demo",
  "envs": {"local": {"default": true, "port": 4920}},
  "database": {"migrations_auto_discover": true},
  "generators": {
    "sqlc": {
      "auto_discover": true,
      "project_migration_schemas": true,
      "engine": "postgresql",
      "go": {
        "emit_json_tags": true,
        "emit_interface": true,
        "overrides": [
          {
            "db_type": "uuid",
            "go_type": {"import": "github.com/jackc/pgx/v5/pgtype", "package": "pgxtype", "type": "UUID"}
          }
        ]
      },
      "packages": {
        "solar/tariffs": {"package": "tariffdb"}
      },
      "exclude": ["legacy"]
    }
  }
}`)

	writeFile("app.scn", `workspace {
  managed_generated_roots = [
    "audit/db/gen",
    "solar/tariffs/db/gen",
  ]
}
application "demo" {}
provider "postgres" { source = "registry.scenery.dev/core/postgres" }
data_source "audit_database" {
  provider = provider.postgres
  lifecycle = "managed"
  require_capabilities = ["sql.query/v1", "sql.transaction/v1"]
  config = { database = "audit" }
}
data_source "tariffs_database" {
  provider = provider.postgres
  lifecycle = "managed"
  require_capabilities = ["sql.query/v1", "sql.transaction/v1"]
  config = { database = "tariffs" }
}
module "audit" {
  source = "./audit"
  inputs = { database = data_source.audit_database }
}
module "tariffs" {
  source = "./solar/tariffs"
  inputs = { database = data_source.tariffs_database }
}
`)
	writeFile("audit/package.scn", `package "audit" {}
input "database" {
  type = resource_ref("data_source")
  phase = "deployment"
  requires = ["sql.query/v1", "sql.transaction/v1"]
}
service "audit" {
  runtime = "go"
  implementation { constructor = "NewService" }
  dependency "database" { instance = var.database }
}
record "ping_in" {}
operation "ping" {
  input = record.ping_in
  handler { method = "Ping" }
  result "ok" { type = json }
}
`)
	writeFile("solar/tariffs/package.scn", `package "tariffs" {}
input "database" {
  type = resource_ref("data_source")
  phase = "deployment"
  requires = ["sql.query/v1", "sql.transaction/v1"]
}
service "tariffs" {
  runtime = "go"
  implementation { constructor = "NewService" }
  dependency "database" { instance = var.database }
}
record "ping_in" {}
operation "ping" {
  input = record.ping_in
  handler { method = "Ping" }
  result "ok" { type = json }
}
`)
	// audit has migrations (projected schema.sql) + queries.sql.
	writeFile("audit/db/migrations/0001_init.sql", "CREATE TABLE audit_events (id uuid PRIMARY KEY);\n")
	writeFile("audit/db/queries.sql", "-- name: ListEvents :many\nSELECT id FROM audit_events;\n")
	// solar/tariffs has migrations + queries.sql with package override "tariffdb".
	writeFile("solar/tariffs/db/migrations/0001_init.sql", "CREATE TABLE tariffs (id uuid PRIMARY KEY);\n")
	writeFile("solar/tariffs/db/queries.sql", "-- name: ListTariffs :many\nSELECT id FROM tariffs;\n")
	// legacy is excluded and must not appear.
	writeFile("legacy/db/schema.sql", "CREATE TABLE old (id int);\n")
	writeFile("legacy/db/queries.sql", "-- name: Old :many\nSELECT id FROM old;\n")

	if err := runProviderLock(io.Discard, []string{"lock", "--app-root", root}); err != nil {
		t.Fatalf("provider lock: %v", err)
	}
	_, cfg, err := discoverConfiguredApp(root)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	contract, err := compiler.Compile(root)
	if err != nil {
		t.Fatalf("compile app: %v", err)
	}
	if !contract.Valid() {
		t.Fatalf("invalid contract: %+v", contract.Diagnostics)
	}
	plan, ok, err := buildSQLCGeneratorPlanWithRequirements(root, cfg, contract.SQLRequirements)
	if err != nil {
		t.Fatalf("buildSQLCGeneratorPlanWithRequirements failed: %v", err)
	}
	if !ok || plan == nil || !plan.SynthesizedConfig {
		t.Fatalf("expected synthesized sqlc plan, got ok=%v plan=%+v", ok, plan)
	}
	yamlText := string(plan.ConfigBytes)
	for _, want := range []string{
		"package: auditdb",
		"out: audit/db/gen",
		"package: tariffdb",
		"out: solar/tariffs/db/gen",
		"emit_json_tags: true",
		"emit_interface: true",
		"db_type: uuid",
		"type: UUID",
	} {
		if !strings.Contains(yamlText, want) {
			t.Fatalf("synthesized sqlc.yaml missing %q:\n%s", want, yamlText)
		}
	}
	if strings.Contains(yamlText, "legacy") {
		t.Fatalf("excluded directory leaked into synthesized sqlc.yaml:\n%s", yamlText)
	}
	if plan.MigrationSchemas["audit/db/schema.sql"] != "audit/db/migrations" {
		t.Fatalf("expected auto-discovered migration schema projection for audit, got %+v", plan.MigrationSchemas)
	}
	if plan.MigrationSchemas["solar/tariffs/db/schema.sql"] != "solar/tariffs/db/migrations" {
		t.Fatalf("expected auto-discovered migration schema projection for tariffs, got %+v", plan.MigrationSchemas)
	}

	if err := plan.captureInputs(root, contract); err != nil {
		t.Fatalf("captureInputs failed: %v", err)
	}

	// Execute lifecycle with a fake sqlc binary that verifies synthesized sqlc.yaml
	// and projected schemas exist inside the staging directory.
	var stagedConfig string
	hooks := lifecycleHooks{
		toolIdentity: func(string) (string, error) { return "sha256:fake", nil },
		runExec: func(_ context.Context, req lifecycleExecRequest) error {
			raw, err := os.ReadFile(filepath.Join(req.Dir, "sqlc.yaml"))
			if err != nil {
				return err
			}
			stagedConfig = string(raw)
			for _, schemaRel := range []string{"audit/db/schema.sql", "solar/tariffs/db/schema.sql"} {
				if _, err := os.Stat(filepath.Join(req.Dir, filepath.FromSlash(schemaRel))); err != nil {
					return err
				}
			}
			for _, outRel := range []string{"audit/db/gen/db.go", "solar/tariffs/db/gen/db.go"} {
				target := filepath.Join(req.Dir, filepath.FromSlash(outRel))
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(target, []byte("package generated\n"), 0o644); err != nil {
					return err
				}
			}
			return nil
		},
	}
	var out bytes.Buffer
	if err := runSQLCGeneratorWithHooks(context.Background(), &out, root, plan, true, hooks); err != nil {
		t.Fatalf("runSQLCGeneratorWithHooks failed: %v", err)
	}
	if stagedConfig != yamlText {
		t.Fatalf("staged sqlc.yaml mismatch")
	}
	if _, err := os.Stat(filepath.Join(root, "sqlc.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected no sqlc.yaml written to workspace root")
	}
	for _, genFile := range []string{"audit/db/gen/db.go", "solar/tariffs/db/gen/db.go"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(genFile))); err != nil {
			t.Fatalf("expected generated file %s: %v", genFile, err)
		}
	}
}
