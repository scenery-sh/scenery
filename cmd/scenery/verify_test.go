package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/contractproof"
	"scenery.sh/internal/graph"
)

func initTempGitApp(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("add", ".")
	runGit("commit", "-m", "initial baseline")
	return dir
}

const cliVerifyAppSCN = `
application "verifyapp" {}

http_gateway "api" {
  exposure        = "internet"
  base_path       = "/v1"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

authentication "session" {
  provider = std.provider.standard_auth
  scheme   = "session"
}

authorization "tenant_member" {
  principal = std.type.authenticated_principal
  strategy  = "deny_unless_allowed"
  rule "signed_in" { allow = principal.uid != "" }
}

module "items" {
  source = "./items"
  inputs = {
    gateway = http_gateway.api
    auth    = authentication.session
    authz   = authorization.tenant_member
  }
}
`

const cliVerifyItemsSCN = `
package "items" {
  go_contract {
    import_path = "example.test/verifyapp/items"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "auth"    { type = resource_ref("authentication") }
input "authz"   { type = resource_ref("authorization") }

service "items" {
  runtime = "go"
  implementation { constructor = "NewService" }
}

record "create_item_input" {
  unknown_fields = "preserve"
  field "tenant_id" { type = string }
  field "key"       { type = string }
}

record "create_item_result" {
  field "id" { type = string }
}

operation "create_item" {
  service = service.items
  input   = record.create_item_input
  idempotency {
    mode = "keyed"
    key  = [input.tenant_id, input.key]
  }
  handler { method = "CreateItem" }
  result "ok" { type = record.create_item_result }
}

execution "create_item_direct" {
  operation = operation.create_item
  mode      = "direct"
  timeout   = "10s"
}

binding "create_item_http" {
  gateway        = var.gateway
  operation      = operation.create_item
  execution      = execution.create_item_direct
  protocol       = "http"
  delivery       = "call"
  authentication = var.auth
  authorization  = var.authz
  pipeline       = std.pipeline.empty

  http {
    method        = "POST"
    path          = "/tenants/{tenant_id}/items"
    tenant_param  = "tenant_id"
    codec_profile = std.codec.http_json_v1

    path_parameter "tenant_id" { to = operation.create_item.input.tenant_id }
    body {
      codec  = "json"
      to     = operation.create_item.input
      except = [operation.create_item.input.tenant_id]
    }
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

func TestCheckAgainstMainDetectsBreakingContractChange(t *testing.T) {
	dir := initTempGitApp(t, map[string]string{
		"app.scn":           cliVerifyAppSCN,
		"items/package.scn": cliVerifyItemsSCN,
	})

	// Clean additive change against main passes `scenery verify --against main -o json`.
	safePkg := strings.Replace(cliVerifyItemsSCN,
		`  field "key"       { type = string }`,
		"  field \"key\"       { type = string }\n  field \"label\"     { type = optional(string) }",
		1,
	)
	if err := os.WriteFile(filepath.Join(dir, "items", "package.scn"), []byte(safePkg), 0o600); err != nil {
		t.Fatal(err)
	}

	var passBuf bytes.Buffer
	if err := runSceneryVerify(context.Background(), &passBuf, []string{"--app-root", dir, "--against", "main", "-o", "json"}); err != nil {
		t.Fatalf("expected safe change to pass verify --against main, got err=%v\n%s", err, passBuf.String())
	}
	var passPayload verifyResultResponse
	if err := decodeCLIJSON(passBuf.Bytes(), &passPayload); err != nil {
		t.Fatalf("decode verify json: %v\n%s", err, passBuf.String())
	}
	if !passPayload.OK || passPayload.RollingUpgrade == nil || !passPayload.RollingUpgrade.OK {
		t.Fatalf("unexpected verify payload: %+v", passPayload)
	}
	repoRoot := repoRootForTest(t)
	var envelope struct {
		Data any `json:"data"`
	}
	if err := json.Unmarshal(passBuf.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if errs := validateHarnessJSONSchemaFile(filepath.Join(repoRoot, "docs", "schemas", "scenery.verify.result.schema.json"), envelope.Data); len(errs) > 0 {
		t.Fatalf("verify JSON failed schema validation: %v", errs)
	}

	// Now introduce a breaking OpenAPI change (add required field to request body).
	brokenPkg := strings.Replace(cliVerifyItemsSCN,
		`  field "key"       { type = string }`,
		"  field \"key\"       { type = string }\n  field \"mandatory\" { type = string }",
		1,
	)
	if err := os.WriteFile(filepath.Join(dir, "items", "package.scn"), []byte(brokenPkg), 0o600); err != nil {
		t.Fatal(err)
	}

	var failBuf bytes.Buffer
	err := runSceneryVerify(context.Background(), &failBuf, []string{"--app-root", dir, "--against", "main", "-o", "json"})
	if err == nil {
		t.Fatalf("expected breaking change to fail verify --against main, got ok:\n%s", failBuf.String())
	}
	if code := cliExitCode(err); code != 1 {
		t.Fatalf("exit code = %d, want 1 (err=%v)", code, err)
	}
	var failEnv struct {
		OK          bool               `json:"ok"`
		Diagnostics []graph.Diagnostic `json:"diagnostics"`
	}
	if unmarshalErr := json.Unmarshal(failBuf.Bytes(), &failEnv); unmarshalErr != nil {
		t.Fatalf("decode failure envelope: %v", unmarshalErr)
	}
	if failEnv.OK || len(failEnv.Diagnostics) == 0 || failEnv.Diagnostics[0].Code != contractproof.DiagnosticOpenAPIBreaking {
		t.Fatalf("unexpected failure envelope: %+v", failEnv)
	}

	// Verify `scenery check --against main` also fails with the rolling-upgrade diagnostic.
	var checkBuf bytes.Buffer
	checkErr := runContractCheckContext(context.Background(), &checkBuf, []string{"--app-root", dir, "--against", "main", "-o", "json"})
	if checkErr == nil {
		t.Fatalf("expected scenery check --against main to fail on breaking change:\n%s", checkBuf.String())
	}
	if !strings.Contains(checkBuf.String(), contractproof.DiagnosticOpenAPIBreaking) {
		t.Fatalf("expected %s in scenery check output:\n%s", contractproof.DiagnosticOpenAPIBreaking, checkBuf.String())
	}
}

type stubCLIFuzzEnv struct{}

type stubCLIFuzzBranch struct {
	name   string
	server *httptest.Server
	snap   func() map[string]int
}

func (b *stubCLIFuzzBranch) BaseURL() string    { return b.server.URL }
func (b *stubCLIFuzzBranch) BranchName() string { return b.name }
func (b *stubCLIFuzzBranch) BranchMS() int64    { return 5 }
func (b *stubCLIFuzzBranch) Close() error       { b.server.Close(); return nil }
func (b *stubCLIFuzzBranch) SnapshotState(_ context.Context) (map[string]int, error) {
	return b.snap(), nil
}

func (stubCLIFuzzEnv) AcquireBranch(_ context.Context, label string) (contractproof.FuzzBranch, error) {
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ok:") {
			http.Error(w, "unauth", http.StatusUnauthorized)
			return
		}
		tenant := strings.TrimPrefix(auth, "Bearer ok:")
		segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(segs) != 4 || segs[2] != tenant {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var body struct {
			Key string `json:"key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		id, exists := seen[tenant+":"+body.Key]
		if !exists {
			id = "item-" + body.Key
			seen[tenant+":"+body.Key] = id
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	}))
	return &stubCLIFuzzBranch{
		name:   "scenery_test_" + label,
		server: srv,
		snap: func() map[string]int {
			mu.Lock()
			defer mu.Unlock()
			return map[string]int{"items.items": len(seen)}
		},
	}, nil
}

func (stubCLIFuzzEnv) MintToken(_ context.Context, _, _, tenantID string) (string, bool, error) {
	return "Bearer ok:" + tenantID, true, nil
}

func TestSceneryVerifyFuzzCLISchemaAndOutput(t *testing.T) {
	dir := initTempGitApp(t, map[string]string{
		"app.scn":           cliVerifyAppSCN,
		"items/package.scn": cliVerifyItemsSCN,
	})

	prev := newVerifyFuzzEnv
	newVerifyFuzzEnv = func(_ context.Context, _ string, _ appcfg.Config, _ *compiler.Result, _ []string) (contractproof.FuzzEnvironment, func() error, error) {
		return stubCLIFuzzEnv{}, func() error { return nil }, nil
	}
	defer func() { newVerifyFuzzEnv = prev }()

	var out bytes.Buffer
	if err := runSceneryVerify(context.Background(), &out, []string{"--app-root", dir, "--fuzz", "--concurrency", "4", "-o", "json"}); err != nil {
		t.Fatalf("runSceneryVerify --fuzz failed: %v\n%s", err, out.String())
	}
	var payload verifyResultResponse
	if err := decodeCLIJSON(out.Bytes(), &payload); err != nil {
		t.Fatalf("decode verify fuzz JSON: %v\n%s", err, out.String())
	}
	if !payload.OK || payload.Fuzz == nil || !payload.Fuzz.OK {
		t.Fatalf("unexpected fuzz payload: %+v", payload)
	}
	if payload.Fuzz.Summary.AuthProbesExecuted != 3 || payload.Fuzz.Summary.IdempotentOpsTested != 1 {
		t.Fatalf("unexpected fuzz summary: %+v", payload.Fuzz.Summary)
	}
	repoRoot := repoRootForTest(t)
	var envelope struct {
		Data any `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if errs := validateHarnessJSONSchemaFile(filepath.Join(repoRoot, "docs", "schemas", "scenery.verify.result.schema.json"), envelope.Data); len(errs) > 0 {
		t.Fatalf("verify fuzz JSON failed schema validation: %v", errs)
	}
}

func TestSceneryVerifyAgainstMainCatchesUnsafeSQLMigrationAndUsageErrors(t *testing.T) {
	appSCN := `
application "sqlapp" {}

provider "pg" {
  source = "registry.scenery.dev/core/postgres"
}

data_source "items_db" {
  provider             = provider.pg
  lifecycle            = "managed"
  require_capabilities = ["sql.query/v1"]
  config = {
    database = "items"
  }
}

module "items" {
  source = "./items"
  inputs = {
    db = data_source.items_db
  }
}
`
	pkgSCN := `
package "items" {
  go_contract { import_path = "example.test/sqlapp/items" }
}

input "db" {
  type     = resource_ref("data_source")
  phase    = "deployment"
  requires = ["sql.query/v1"]
}

service "items" {
  runtime = "go"
  implementation { constructor = "NewService" }
  dependency "db" { instance = var.db }
}

operation "list_items" {
  service = service.items
  input   = std.type.unit
  handler { method = "ListItems" }
  result "ok" { type = std.type.unit }
}
`
	dir := t.TempDir()
	files := map[string]string{
		"app.scn":                           appSCN,
		"items/package.scn":                 pkgSCN,
		".scenery.json":                     `{"name":"sqlapp","envs":{"local":{"default":true}},"database":{"migrations_auto_discover":true}}`,
		"items/db/migrations/0001_init.sql": "CREATE TABLE items (id text PRIMARY KEY, name text NOT NULL);\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lockPlan, err := compiler.PlanBuiltinProviderLocks(dir)
	if err != nil {
		t.Fatalf("PlanBuiltinProviderLocks: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.lock.scn"), lockPlan.After, 0o600); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("add", ".")
	runGit("commit", "-m", "baseline")

	// Add an unsafe migration dropping a column on an existing table.
	unsafeSQL := "ALTER TABLE items DROP COLUMN name;\n"
	if err := os.WriteFile(filepath.Join(dir, "items/db/migrations/0002_drop_name.sql"), []byte(unsafeSQL), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	verifyErr := runSceneryVerify(context.Background(), &out, []string{"--app-root", dir, "--against", "main", "-o", "json"})
	if verifyErr == nil {
		t.Fatalf("expected unsafe SQL migration to fail verify --against main:\n%s", out.String())
	}
	if !strings.Contains(out.String(), contractproof.DiagnosticSQLMigration) || !strings.Contains(out.String(), "sql_unsafe_drop_column") {
		t.Fatalf("expected SCN6403/sql_unsafe_drop_column in output (err=%v):\n%s", verifyErr, out.String())
	}

	// Verify invalid CLI flags return exit code 2.
	for _, badArgs := range [][]string{
		{"--against", ""},
		{"--concurrency", "1"},
		{"unexpected-positional"},
	} {
		if err := runSceneryVerify(context.Background(), &bytes.Buffer{}, badArgs); cliExitCode(err) != 2 {
			t.Errorf("verify %v exit code = %d, want 2 (err=%v)", badArgs, cliExitCode(err), err)
		}
	}
}
