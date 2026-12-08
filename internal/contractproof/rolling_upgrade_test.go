package contractproof

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/compiler"
)

func compileSCNFixture(t *testing.T, files map[string]string) RollingUpgradeSnapshot {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if lockPlan, lockErr := compiler.PlanBuiltinProviderLocks(root); lockErr == nil && len(lockPlan.After) > 0 {
		if err := os.WriteFile(filepath.Join(root, "app.lock.scn"), lockPlan.After, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := compiler.CompileUnvalidatedContext(context.Background(), root)
	if err != nil {
		t.Fatalf("compile fixture: %v", err)
	}
	if !res.Valid() || res.Manifest == nil {
		t.Fatalf("fixture did not compile cleanly: %+v", res.Diagnostics)
	}
	return RollingUpgradeSnapshot{
		Ref:                "fixture",
		Manifest:           res.Manifest,
		FrameworkResources: res.FrameworkResources,
		HTTPRevisions:      res.HTTPSurfaceRevisions,
		OpenAPIRevisions:   res.OpenAPIRevisions,
	}
}

const baseAppSCN = `
application "ordersapp" {}

http_gateway "api" {
  exposure        = "internet"
  base_path       = "/v1"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

provider "durable" {
  source = "registry.scenery.dev/core/durable"
}

execution_engine "pg" {
  provider             = provider.durable
  lifecycle            = "managed"
  require_capabilities = ["execution.durable/v1"]
}

module "orders" {
  source = "./orders"
  inputs = {
    gateway = http_gateway.api
    engine  = execution_engine.pg
  }
}
`

const baseOrdersPackageSCN = `
package "orders" {
  go_contract {
    import_path = "example.test/ordersapp/orders"
  }
}

input "gateway" {
  type = resource_ref("http_gateway")
}

input "engine" {
  type     = resource_ref("execution_engine")
  phase    = "deployment"
  requires = ["execution.durable/v1"]
}

service "orders" {
  runtime = "go"
  implementation {
    constructor = "NewService"
  }
}

enum "order_status" {
  value "pending" {}
  value "paid" {}
}

record "create_order_input" {
  unknown_fields = "preserve"
  field "request_id" {
    type = string
  }
  field "amount" {
    type = int64
    minimum = 1
  }
  field "status" {
    type = enum.order_status
  }
}

record "create_order_result" {
  field "order_id" {
    type = string
  }
  field "status" {
    type = enum.order_status
  }
}

operation "create_order" {
  service = service.orders
  input   = record.create_order_input
  idempotency {
    mode = "keyed"
    key  = [input.request_id]
  }
  handler {
    method = "CreateOrder"
  }
  result "created" {
    type = record.create_order_result
  }
}

execution "create_order_durable" {
  operation     = operation.create_order
  mode          = "durable"
  engine        = var.engine
  external_name = "orders.create"
  revision      = 1
  timeout       = "30s"
  lease         = "10s"
  attempts      = 3
  retry {
    strategy = "exponential"
    initial  = "1s"
    maximum  = "10s"
    factor   = 2
  }
  retention {
    success = "24h"
    failure = "72h"
  }
  deduplication {
    retention = "24h"
    conflict  = "return_existing"
  }
}

binding "create_order_http" {
  gateway        = var.gateway
  operation      = operation.create_order
  execution      = execution.create_order_durable
  protocol       = "http"
  delivery       = "enqueue"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty

  http {
    method        = "POST"
    path          = "/orders"
    codec_profile = std.codec.http_json_v1

    body {
      codec = "json"
      to    = operation.create_order.input
    }

    response "enqueued" {
      when   = dispatch.enqueued
      status = 202
      body {
        codec = "json"
        from  = dispatch.receipt
      }
    }
  }
}
`

func TestVerifyRollingUpgradeSafeAdditiveChange(t *testing.T) {
	t.Parallel()
	base := compileSCNFixture(t, map[string]string{
		"app.scn":            baseAppSCN,
		"orders/package.scn": baseOrdersPackageSCN,
	})
	// Add an optional field to a record with unknown_fields = "preserve": safe for both
	// durable jobs and OpenAPI.
	updatedPkg := strings.Replace(baseOrdersPackageSCN,
		`  field "status" {`,
		"  field \"note\" {\n    type = optional(string)\n  }\n  field \"status\" {",
		1,
	)
	curr := compileSCNFixture(t, map[string]string{
		"app.scn":            baseAppSCN,
		"orders/package.scn": updatedPkg,
	})

	report, err := VerifyRollingUpgrade(base, curr)
	if err != nil {
		t.Fatalf("VerifyRollingUpgrade: %v", err)
	}
	if !report.OK {
		t.Fatalf("expected safe additive change to pass, got findings: %+v", report.Findings)
	}
	if report.Summary.DurableExecutionsChecked != 1 || report.Summary.OpenAPIGatewaysChecked != 1 || report.Summary.OpenAPIOperationsChecked != 1 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
}

func TestVerifyRollingUpgradeCatchesDurablePayloadAndRevisionBreaks(t *testing.T) {
	t.Parallel()
	base := compileSCNFixture(t, map[string]string{
		"app.scn":            baseAppSCN,
		"orders/package.scn": baseOrdersPackageSCN,
	})

	// 1. Adding a required field breaks in-flight durable job decoding & OpenAPI request schema.
	// 2. Bumping durable revision breaks ReconcileTasks on active jobs.
	brokenPkg := strings.Replace(baseOrdersPackageSCN,
		`  field "status" {`,
		"  field \"currency\" {\n    type = string\n  }\n  field \"status\" {",
		1,
	)
	brokenPkg = strings.Replace(brokenPkg, `revision      = 1`, `revision      = 2`, 1)
	curr := compileSCNFixture(t, map[string]string{
		"app.scn":            baseAppSCN,
		"orders/package.scn": brokenPkg,
	})

	report, err := VerifyRollingUpgrade(base, curr)
	if err != nil {
		t.Fatalf("VerifyRollingUpgrade: %v", err)
	}
	if report.OK {
		t.Fatalf("expected breaking durable + OpenAPI change to fail")
	}
	rules := map[string]bool{}
	for _, f := range report.Findings {
		rules[f.Rule] = true
	}
	for _, want := range []string{"durable_revision_mismatch", "durable_payload_incompatible", "openapi_request_schema_breaking"} {
		if !rules[want] {
			t.Errorf("missing expected rule %q in findings: %+v", want, report.Findings)
		}
	}
}

func TestVerifyRollingUpgradeCatchesOpenAPIRemovedEndpointAndResponseRegression(t *testing.T) {
	t.Parallel()
	directBase := `
package "orders" {
  go_contract {
    import_path = "example.test/ordersapp/orders"
  }
}
input "gateway" { type = resource_ref("http_gateway") }
input "engine" {
  type     = resource_ref("execution_engine")
  phase    = "deployment"
  requires = ["execution.durable/v1"]
}
service "orders" {
  runtime = "go"
  implementation { constructor = "NewService" }
}
enum "order_status" {
  value "pending" {}
  value "paid" {}
}
record "get_order_input" {
  field "id" { type = string }
}
record "get_order_result" {
  field "id" { type = string }
  field "status" { type = enum.order_status }
}
operation "get_order" {
  service = service.orders
  input   = record.get_order_input
  handler { method = "GetOrder" }
  result "ok" { type = record.get_order_result }
}
execution "get_order_direct" {
  operation = operation.get_order
  mode      = "direct"
  timeout   = "10s"
}
binding "get_order_http" {
  gateway        = var.gateway
  operation      = operation.get_order
  execution      = execution.get_order_direct
  protocol       = "http"
  delivery       = "call"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "GET"
    path          = "/orders/{id}"
    codec_profile = std.codec.http_json_v1
    path_parameter "id" { to = operation.get_order.input.id }
    response "ok" {
      when   = result.ok
      status = 200
      body {
        codec = "json"
        from  = result.ok
      }
    }
  }
}
`
	_ = directBase
	base := compileSCNFixture(t, map[string]string{
		"app.scn":            baseAppSCN,
		"orders/package.scn": directBase,
	})

	// Break response: make required response field optional and add new enum value to closed response enum.
	broken := strings.Replace(directBase,
		`  field "id" { type = string }
  field "status" { type = enum.order_status }`,
		`  field "id" { type = optional(string) }
  field "status" { type = enum.order_status }`,
		1,
	)
	broken = strings.Replace(broken,
		`  value "paid" {}`,
		"  value \"paid\" {}\n  value \"refunded\" {}",
		1,
	)
	curr := compileSCNFixture(t, map[string]string{
		"app.scn":            baseAppSCN,
		"orders/package.scn": broken,
	})

	report, err := VerifyRollingUpgrade(base, curr)
	if err != nil {
		t.Fatalf("VerifyRollingUpgrade: %v", err)
	}
	if report.OK {
		t.Fatalf("expected OpenAPI response regression to fail")
	}
	if report.Summary.Errors < 2 {
		t.Fatalf("expected at least 2 OpenAPI response errors, got %+v", report.Findings)
	}
}

func TestCheckSQLMigrationsRollingUpgrade(t *testing.T) {
	t.Parallel()
	shipped := MigrationFile{
		Service:  "orders",
		Schema:   "orders",
		Revision: 1,
		Path:     "orders/db/migrations/0001_init.sql",
		Checksum: "sha256:aaa",
		SQL:      `CREATE TABLE orders (id text PRIMARY KEY, total bigint NOT NULL);`,
	}

	t.Run("safe expand migration and comment masking", func(t *testing.T) {
		safeNew := MigrationFile{
			Service:  "orders",
			Schema:   "orders",
			Revision: 2,
			Path:     "orders/db/migrations/0002_expand.sql",
			Checksum: "sha256:bbb",
			SQL: `
				-- DROP TABLE orders; (comment must be ignored)
				CREATE TABLE order_events (id text PRIMARY KEY);
				ALTER TABLE order_events ADD COLUMN note text NOT NULL;
				CREATE INDEX idx_order_events_note ON order_events (note);
				ALTER TABLE orders ADD COLUMN memo text;
				ALTER TABLE orders ADD COLUMN currency text NOT NULL DEFAULT 'USD';
				INSERT INTO order_events (id) VALUES ('DROP TABLE orders; TRUNCATE orders;');
			`,
		}
		checked, findings, err := checkSQLMigrationsRollingUpgrade([]MigrationFile{shipped}, []MigrationFile{shipped, safeNew})
		if err != nil {
			t.Fatalf("checkSQLMigrationsRollingUpgrade: %v", err)
		}
		if checked != 2 {
			t.Fatalf("checked = %d, want 2", checked)
		}
		if len(findings) != 0 {
			t.Fatalf("expected zero findings for safe migration, got: %+v", findings)
		}
	})

	t.Run("detects history mutation and destructive rolling-upgrade DDL", func(t *testing.T) {
		mutated := shipped
		mutated.Checksum = "sha256:mutated"
		unsafeNew := MigrationFile{
			Service:  "orders",
			Schema:   "orders",
			Revision: 2,
			Path:     "orders/db/migrations/0002_unsafe.sql",
			Checksum: "sha256:ccc",
			SQL: `
				DROP TABLE legacy_orders;
				TRUNCATE orders;
				ALTER TABLE orders DROP COLUMN total;
				ALTER TABLE orders RENAME COLUMN id TO order_id;
				ALTER TABLE orders ALTER COLUMN total TYPE numeric;
				ALTER TABLE orders ADD COLUMN sku text NOT NULL;
				ALTER TABLE orders ALTER COLUMN memo SET NOT NULL;
				CREATE INDEX idx_orders_total ON orders (total);
			`,
		}
		_, findings, err := checkSQLMigrationsRollingUpgrade([]MigrationFile{shipped}, []MigrationFile{mutated, unsafeNew})
		if err != nil {
			t.Fatalf("checkSQLMigrationsRollingUpgrade: %v", err)
		}
		rules := map[string]string{}
		for _, f := range findings {
			rules[f.Rule] = f.Severity
		}
		expectedErrors := []string{
			"sql_migration_mutated",
			"sql_unsafe_drop_table",
			"sql_unsafe_truncate",
			"sql_unsafe_drop_column",
			"sql_unsafe_rename",
			"sql_unsafe_column_type_change",
			"sql_unsafe_add_not_null_column",
			"sql_unsafe_set_not_null",
		}
		for _, r := range expectedErrors {
			if rules[r] != "error" {
				t.Errorf("expected error rule %q, got %q (all: %+v)", r, rules[r], rules)
			}
		}
		if rules["sql_index_lock_risk"] != "warning" {
			t.Errorf("expected warning rule sql_index_lock_risk, got %q", rules["sql_index_lock_risk"])
		}
	})

	t.Run("detects deleted shipped migration", func(t *testing.T) {
		_, findings, err := checkSQLMigrationsRollingUpgrade([]MigrationFile{shipped}, nil)
		if err != nil {
			t.Fatalf("checkSQLMigrationsRollingUpgrade: %v", err)
		}
		if len(findings) != 1 || findings[0].Rule != "sql_migration_deleted" {
			t.Fatalf("findings = %+v, want sql_migration_deleted", findings)
		}
	})
}
