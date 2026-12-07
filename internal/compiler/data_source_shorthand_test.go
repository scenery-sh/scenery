package compiler

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDataSourceShorthandAndModuleDefaultsDatabaseProvider(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("app.scn", `application "demo" {}

provider "postgres" {
  source = "registry.scenery.dev/core/postgres"
}

provider "storage" {
  source = "registry.scenery.dev/core/storage"
}

# Shorthand data_source blocks omit lifecycle, require_capabilities, and postgres database name.
data_source "shared_database" {
  provider = provider.postgres
}

data_source "app_storage" {
  provider = provider.storage
  config   = { bucket = "app" }
}

module_defaults {
  database_provider = provider.postgres
}

# Automatically gets managed data_source.orders_database (config.database = "orders").
module "orders" {
  source = "./orders"
}

# Explicit database input overrides module_defaults.database_provider and can also
# consume the auto-synthesized data_source.orders_database.
module "reports" {
  source = "./reports"
  inputs = {
    database        = data_source.shared_database
    orders_database = data_source.orders_database
    storage         = data_source.app_storage
  }
}
`)

	write("orders/package.scn", `package "orders" {}
input "database" {
  type     = resource_ref("data_source")
  phase    = "deployment"
  requires = ["sql.query/v1", "sql.transaction/v1"]
}
service "orders" {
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

	write("reports/package.scn", `package "reports" {}
input "database" {
  type     = resource_ref("data_source")
  phase    = "deployment"
  requires = ["sql.query/v1", "sql.transaction/v1"]
}
input "orders_database" {
  type     = resource_ref("data_source")
  phase    = "deployment"
  requires = ["sql.query/v1", "sql.transaction/v1"]
}
input "storage" {
  type     = resource_ref("data_source")
  phase    = "deployment"
  requires = ["object.read/v1", "object.write/v1", "object.delete/v1"]
}
service "reports" {
  runtime = "go"
  implementation { constructor = "NewService" }
  dependency "database" { instance = var.database }
  dependency "orders_database" { instance = var.orders_database }
  dependency "storage" { instance = var.storage }
}
record "ping_in" {}
operation "ping" {
  input = record.ping_in
  handler { method = "Ping" }
  result "ok" { type = json }
}
`)

	lockPlan, err := PlanBuiltinProviderLocks(root)
	if err != nil {
		t.Fatalf("PlanProviderLock: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.lock.scn"), lockPlan.After, 0o644); err != nil {
		t.Fatalf("write app.lock.scn: %v", err)
	}
	res, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !res.Valid() {
		t.Fatalf("expected valid contract, got diagnostics: %+v", res.Diagnostics)
	}

	byAddr := resourcesByAddress(res.Manifest)
	sharedDS, ok := byAddr["app/data_source/shared_database"]
	if !ok {
		t.Fatalf("missing app/data_source/shared_database")
	}
	if sharedDS.Spec["lifecycle"] != "managed" {
		t.Fatalf("expected shorthand lifecycle=managed, got %v", sharedDS.Spec["lifecycle"])
	}
	if cfg, _ := sharedDS.Spec["config"].(map[string]any); cfg["database"] != "shared" {
		t.Fatalf("expected inferred database=shared, got %+v", cfg)
	}

	ordersDS, ok := byAddr["app/data_source/orders_database"]
	if !ok {
		t.Fatalf("expected auto-synthesized app/data_source/orders_database")
	}
	if ordersDS.Origin.Kind != "expanded" {
		t.Fatalf("expected expanded origin on synthesized data_source, got %+v", ordersDS.Origin)
	}
	if cfg, _ := ordersDS.Spec["config"].(map[string]any); cfg["database"] != "orders" {
		t.Fatalf("expected auto-synthesized database=orders, got %+v", cfg)
	}

	if _, ok := res.SQLRequirements.Binding("orders"); !ok {
		t.Fatalf("expected orders SQL binding in requirements: %+v", res.SQLRequirements)
	}
	if _, ok := res.SQLRequirements.Binding("shared"); !ok {
		t.Fatalf("expected shared SQL binding in requirements: %+v", res.SQLRequirements)
	}
}
