package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"scenery.sh/internal/app"
	"scenery.sh/internal/postgresdb"
)

func TestDBListWithoutSQLDoesNotAllocateOrConnect(t *testing.T) {
	t.Setenv("SCENERY_AGENT_HOME", t.TempDir())
	t.Setenv("DATABASE_URL", "")
	root := t.TempDir()
	writeTestAppFile(t, root, ".scenery.json", `{"name":"no-sql"}`)
	previous := openPostgresDatabase
	openPostgresDatabase = func(context.Context, string) (*sql.DB, error) {
		t.Fatal("no-SQL listing attempted a database connection")
		return nil, nil
	}
	t.Cleanup(func() { openPostgresDatabase = previous })
	var output bytes.Buffer
	if err := runDBList(t.Context(), &output, []string{"--app-root", root, "-o", "json"}); err != nil {
		t.Fatal(err)
	}
	var response databaseListResponse
	if err := decodeCLIJSON(output.Bytes(), &response); err != nil || response.Database != nil {
		t.Fatalf("no-SQL listing = %s, error = %v", output.String(), err)
	}
	paths, err := commandWorktreePaths(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.Directory); !os.IsNotExist(err) {
		t.Fatalf("read-only listing allocated worktree state: %v", err)
	}
}
func TestDatabaseListRecordsIncludesPostgresSchemas(t *testing.T) {
	t.Parallel()

	record := databaseListRecordFromDatabase(context.Background(), postgresdb.Database{
		Database: "demo_abcd1234",
		URL:      "postgres://user:secret@localhost/app",
		Source:   postgresdb.SourceManaged,
		Schemas: []postgresdb.Service{
			{Name: "reports", Schema: "reports", URL: "postgres://user:secret@localhost/app?search_path=reports%2Cscenery"},
		},
	})
	if record.Name != "demo_abcd1234" || record.Source != "managed" || len(record.Schemas) != 1 || strings.Contains(record.URL, "secret") {
		t.Fatalf("postgres record = %+v", record)
	}
	if record.Schemas[0].Service != "reports" || record.Schemas[0].Schema != "reports" || strings.Contains(record.Schemas[0].URL, "secret") {
		t.Fatalf("postgres schema record = %+v", record.Schemas[0])
	}
}

func TestResolveDatabaseURLForConfigUsesAppDatabaseURL(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cfg := app.Config{
		Name: "demo",
		ID:   "demo",
	}
	dsn := "postgres://user:secret@localhost/demo"
	requirements := testSQLRequirements(t, "main")
	env, _, err := managedDatabaseEnv(context.Background(), root, cfg, requirements, []string{appDatabaseURLEnv + "=" + dsn})
	if err != nil {
		t.Fatal(err)
	}
	got, err := resolveDatabaseURLForConfigFromEnv(requirements, env)
	if err != nil {
		t.Fatalf("resolveDatabaseURLForConfig returned error: %v", err)
	}
	if !strings.Contains(got, "search_path=main%2Cscenery") {
		t.Fatalf("database URL = %q, want main search_path derived from %q", got, dsn)
	}
}

func TestResolveDatabaseURLForConfigDefaultsToDBService(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cfg := app.Config{
		Name: "demo",
	}
	dsn := "postgres://user:secret@localhost/demo"
	requirements := testSQLRequirements(t, "db", "search")
	env, _, err := managedDatabaseEnv(context.Background(), root, cfg, requirements, []string{"DATABASE_URL=" + dsn})
	if err != nil {
		t.Fatal(err)
	}
	got, err := resolveDatabaseURLForConfigFromEnv(requirements, env)
	if err != nil {
		t.Fatalf("resolveDatabaseURLForConfig returned error: %v", err)
	}
	if !strings.Contains(got, "search_path=db%2Cscenery") {
		t.Fatalf("database URL = %q, want db search_path derived from %q", got, dsn)
	}
}
