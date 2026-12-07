package main

import (
	"os"
	"path/filepath"
	"testing"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
)

func TestDiscoverDBMigrationPlansAutoDiscover(t *testing.T) {
	root := t.TempDir()
	migDir := filepath.Join(root, "orders", "db", "migrations")
	if err := os.MkdirAll(migDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(migDir, "0001_init.sql"), []byte("CREATE TABLE items (id text PRIMARY KEY);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	verifyPath := filepath.Join(root, "orders", "db", "initial-verification.sql")
	if err := os.WriteFile(verifyPath, []byte("SELECT 1 FROM items LIMIT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := appcfg.Config{
		Database: appcfg.DatabaseConfig{
			MigrationsAutoDiscover: true,
		},
	}
	reqs := compiler.SQLRequirements{
		{Name: "orders", Schema: "orders"},
		{Name: "scenery", Schema: "scenery"},
		{Name: "no_migs", Schema: "no_migs"},
	}
	plans, err := discoverDBMigrationPlans(root, cfg, reqs)
	if err != nil {
		t.Fatalf("discoverDBMigrationPlans failed: %v", err)
	}
	if len(plans) != 1 {
		t.Fatalf("expected 1 auto-discovered plan, got %d", len(plans))
	}
	if plans[0].Service != "orders" || len(plans[0].Migrations) != 1 || plans[0].InitialVerification == nil {
		t.Fatalf("unexpected plan: %+v", plans[0])
	}

	// Nested modules (e.g. solar/designs) resolve via ConsumerDirs before root fallback.
	nestedMigDir := filepath.Join(root, "solar", "designs", "db", "migrations")
	if err := os.MkdirAll(nestedMigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedMigDir, "0001_designs.sql"), []byte("CREATE TABLE runs (id text PRIMARY KEY);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedVerify := filepath.Join(root, "solar", "designs", "db", "initial-verification.sql")
	if err := os.WriteFile(nestedVerify, []byte("SELECT 1 FROM runs LIMIT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedReqs := compiler.SQLRequirements{
		{Name: "orders", Schema: "orders"},
		{Name: "designs", Schema: "designs", ConsumerDirs: []string{"solar/designs"}},
	}
	nestedPlans, err := discoverDBMigrationPlans(root, cfg, nestedReqs)
	if err != nil {
		t.Fatalf("nested discoverDBMigrationPlans failed: %v", err)
	}
	if len(nestedPlans) != 2 {
		t.Fatalf("expected 2 auto-discovered plans (root + nested), got %d: %+v", len(nestedPlans), nestedPlans)
	}
	foundNested := false
	for _, p := range nestedPlans {
		if p.Service == "designs" && len(p.Migrations) == 1 && p.InitialVerification != nil {
			foundNested = true
		}
	}
	if !foundNested {
		t.Fatalf("expected nested solar/designs migration plan with initial verification, got %+v", nestedPlans)
	}

	// Mixing migrations_auto_discover with database.apply.command must be rejected.
	conflict := []byte(`{"name":"demo","envs":{"local":{"default":true,"port":4920}},"database":{"migrations_auto_discover":true,"apply":{"command":"echo migrate"}}}`)
	if _, err := appcfg.ParseConfig(t.TempDir(), conflict); err == nil {
		t.Fatal("expected error when combining migrations_auto_discover with database.apply.command")
	}
}
