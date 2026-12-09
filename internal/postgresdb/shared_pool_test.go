package postgresdb

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestSplitSearchPath(t *testing.T) {
	base, path, ok := SplitSearchPath("postgres://user:pass@localhost:5432/app?search_path=orders%2Cscenery&sslmode=disable")
	if !ok {
		t.Fatal("expected valid split")
	}
	if base != "postgres://user:pass@localhost:5432/app?sslmode=disable" {
		t.Fatalf("base = %q", base)
	}
	if path != "orders,scenery" {
		t.Fatalf("path = %q, want orders,scenery", path)
	}

	base2, path2, ok := SplitSearchPath("postgres://user:pass@localhost:5432/app?sslmode=disable&search_path=billing,scenery")
	if !ok || base2 != base || path2 != "billing,scenery" {
		t.Fatalf("expected canonical base match: ok=%v base2=%q path2=%q", ok, base2, path2)
	}

	baseNoPath, emptyPath, ok := SplitSearchPath("postgres://user:pass@localhost:5432/app?sslmode=disable")
	if !ok || baseNoPath != base || emptyPath != "" {
		t.Fatalf("expected empty search_path ok: ok=%v base=%q path=%q", ok, baseNoPath, emptyPath)
	}

	if _, _, ok := SplitSearchPath("postgres://user:pass@localhost:5432/app?search_path=bad;DROP"); ok {
		t.Fatal("expected unsafe search_path to reject multiplexing")
	}
	if _, _, ok := SplitSearchPath("mysql://localhost/app"); ok {
		t.Fatal("expected non-postgres URL to fail SplitSearchPath")
	}
}

func TestSharedPoolMultiplexesSchemasOnSingleConnection(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("SCENERY_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("SCENERY_TEST_DATABASE_URL not set; run via ./scripts/test-postgres.sh")
	}
	t.Setenv(MaxOpenConnsEnv, "1")
	t.Setenv(MaxIdleConnsEnv, "1")

	ctx := context.Background()
	baseURL, _, ok := SplitSearchPath(dsn)
	if !ok {
		t.Fatalf("invalid test DSN")
	}
	shared, err := OpenSharedPool(ctx, baseURL)
	if err != nil {
		t.Fatalf("OpenSharedPool: %v", err)
	}
	defer shared.Close()

	admin := shared.OpenSchemaDB("")
	defer func() { _ = admin.Close() }()
	for _, stmt := range []string{
		`CREATE SCHEMA IF NOT EXISTS scenery`,
		`CREATE SCHEMA IF NOT EXISTS sp_alpha`,
		`CREATE SCHEMA IF NOT EXISTS sp_beta`,
		`CREATE TABLE IF NOT EXISTS sp_alpha.items (name TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS sp_beta.items (name TEXT PRIMARY KEY)`,
		`TRUNCATE sp_alpha.items, sp_beta.items`,
		`INSERT INTO sp_alpha.items (name) VALUES ('from-alpha')`,
		`INSERT INTO sp_beta.items (name) VALUES ('from-beta')`,
	} {
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	alphaDB := shared.OpenSchemaDB("sp_alpha,scenery")
	defer func() { _ = alphaDB.Close() }()
	betaDB := shared.OpenSchemaDB("sp_beta,scenery")
	defer func() { _ = betaDB.Close() }()

	var pidAlpha, pidBeta int
	var gotAlpha, gotBeta string
	// Run identical unqualified SQL statements across both schemas on a max_conns=1 pool
	// to prove search_path switching and prepared-statement cache isolation.
	const query = `SELECT pg_backend_pid(), name FROM items LIMIT 1`
	if err := alphaDB.QueryRowContext(ctx, query).Scan(&pidAlpha, &gotAlpha); err != nil {
		t.Fatalf("alpha query: %v", err)
	}
	if err := betaDB.QueryRowContext(ctx, query).Scan(&pidBeta, &gotBeta); err != nil {
		t.Fatalf("beta query: %v", err)
	}
	if gotAlpha != "from-alpha" || gotBeta != "from-beta" {
		t.Fatalf("schema isolation failed: alpha=%q beta=%q", gotAlpha, gotBeta)
	}
	if pidAlpha != pidBeta {
		t.Fatalf("expected both schemas to multiplex on the same physical backend PID with max_conns=1, got %d vs %d", pidAlpha, pidBeta)
	}

	// Switch back to alpha again to confirm repeated round-trip switching works cleanly.
	var gotAlphaAgain string
	if err := alphaDB.QueryRowContext(ctx, query).Scan(&pidAlpha, &gotAlphaAgain); err != nil {
		t.Fatalf("second alpha query: %v", err)
	}
	if gotAlphaAgain != "from-alpha" {
		t.Fatalf("second alpha query = %q, want from-alpha", gotAlphaAgain)
	}
}
