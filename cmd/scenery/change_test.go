package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/contractchange"
)

const changeTestItemsSCN = `package "items" {
  go_contract { import_path = "example.test/changeapp/items" }
}
input "gateway" { type = resource_ref("http_gateway") }
record "get_item_input" {
  field "item_id" { type = string }
}
record "item" {
  field "id"    { type = string }
  field "label" { type = string }
}
service "items" {
  runtime = "go"
  implementation { constructor = "NewService" }
}
operation "get_item" {
  service = service.items
  input   = record.get_item_input
  handler { method = "GetItem" }
  result "ok" { type = record.item }
}
execution "get_item_direct" {
  operation = operation.get_item
  mode      = "direct"
  timeout   = "5s"
}
binding "get_item_http" {
  gateway        = var.gateway
  operation      = operation.get_item
  execution      = execution.get_item_direct
  protocol       = "http"
  delivery       = "call"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "GET"
    path          = "/items/{item_id}"
    codec_profile = std.codec.http_json_v1
    path_parameter "item_id" { to = operation.get_item.input.item_id }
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
export "get_item" { value = operation.get_item }
`

const changeTestFixturePath = "fixtures/get_item.scenery-fixture.json"

// newChangeTestApp commits a baseline where item.id is a string, then moves
// item.id to int32 in the working tree.
func newChangeTestApp(t *testing.T, fixtureID string) string {
	t.Helper()
	dir := initTempGitApp(t, map[string]string{
		".scenery.json": `{"name": "changeapp", "frontends": {"web": {"root": "web"}}, "envs": {"local": {"default": true}}}`,
		".gitignore":    ".scenery/\n",
		"go.mod":        "module example.test/changeapp\n\ngo 1.27.0\n",
		"app.scn": `application "changeapp" {}
workspace {
  managed_generated_roots = ["web/generated"]
}
go_module "application" {
  root        = "."
  import_path = "example.test/changeapp"
}
go_toolchain "application" { version = "1.27.0" }
go_target "development" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
  cgo       = "disabled"
}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/api"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}
module "items" {
  source = "./items"
  inputs = { gateway = http_gateway.public_api }
}
typescript_client "public_api" {
  gateways    = [http_gateway.public_api]
  package     = "@example/change-client"
  module      = "esm"
  runtime     = "fetch"
  output_root = "web/generated"
}
`,
		"items/package.scn": changeTestItemsSCN,
		"items/service.go": `package items

import "context"

type Service struct{}

func NewService(ctx context.Context, in any) (*Service, error) { return &Service{}, nil }

func (s *Service) GetItem(ctx context.Context, in any) (any, error) {
	return nil, nil
}
`,
		"web/src/ItemView.tsx": `import type { Item } from "../generated/index";
export async function load(api: any): Promise<Item> {
  return api.getItem({ itemId: "i1" });
}
`,
		changeTestFixturePath: changeTestFixture(fixtureID),
	})
	retyped := strings.Replace(changeTestItemsSCN, `field "id"    { type = string }`, `field "id"    { type = int32 }`, 1)
	if err := os.WriteFile(filepath.Join(dir, "items", "package.scn"), []byte(retyped), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func changeTestFixture(id string) string {
	return "{\n  \"scenery_fixture\": { \"binding\": \"items/binding/get_item_http\", \"response\": \"ok\" },\n  \"body\": {\n    \"id\":    " + id + ",\n    \"label\": \"Answer \\\"42\\\"\"\n  }\n}\n"
}

type changeTestEnvelope struct {
	OK   bool         `json:"ok"`
	Data changeReport `json:"data"`
}

func runChangeForTest(t *testing.T, args ...string) (changeTestEnvelope, error) {
	t.Helper()
	var out bytes.Buffer
	err := runSceneryChange(context.Background(), &out, append(args, "-o", "json"))
	var env changeTestEnvelope
	if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
		t.Fatalf("decode change JSON: %v (err=%v)\n%s", decodeErr, err, out.String())
	}
	var raw struct {
		Data any `json:"data"`
	}
	if decodeErr := json.Unmarshal(out.Bytes(), &raw); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	schema := filepath.Join(repoRootForTest(t), "docs", "schemas", "scenery.change.result.schema.json")
	if errs := validateHarnessJSONSchemaFile(schema, raw.Data); len(errs) > 0 {
		t.Fatalf("change JSON failed schema validation: %v\n%s", errs, out.String())
	}
	return env, err
}

func readChangeTestFile(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestChangePreviewThenFixMigratesBoundFixtureAndRegenerates(t *testing.T) {
	dir := newChangeTestApp(t, `"42"`)

	preview, err := runChangeForTest(t, "--app-root", dir, "--against", "main")
	if err != nil || !preview.OK || preview.Data.Mode != "preview" || preview.Data.Applied {
		t.Fatalf("preview err=%v env=%+v", err, preview)
	}
	if len(preview.Data.Changes) != 1 {
		t.Fatalf("changes = %+v", preview.Data.Changes)
	}
	change := preview.Data.Changes[0]
	if change.Kind != contractchange.KindFieldTypeChanged || change.Resource != "items/record/item" || change.Member != "id" ||
		change.Before != "string" || change.After != "int32" || len(change.Operations) != 1 || change.Operations[0].Path != "result.ok.id" {
		t.Fatalf("change = %+v", change)
	}
	var opImpact *changeImpact
	for i := range preview.Data.Impacts {
		if preview.Data.Impacts[i].Subject == "items/operation/get_item" {
			opImpact = &preview.Data.Impacts[i]
		}
	}
	if opImpact == nil || opImpact.Handler == nil || opImpact.Handler.Location != "items/service.go:9" {
		t.Fatalf("operation impact = %+v", opImpact)
	}
	foundCaller := false
	for _, caller := range opImpact.Callers {
		foundCaller = foundCaller || (caller.Kind == "frontend" && caller.Location == "web/src/ItemView.tsx:3")
	}
	if !foundCaller {
		t.Fatalf("frontend caller missing: %+v", opImpact.Callers)
	}
	if preview.Data.RollingUpgrade == nil || preview.Data.RollingUpgrade.OK {
		t.Fatalf("string -> int32 response change must be reported as a rolling-upgrade risk: %+v", preview.Data.RollingUpgrade)
	}
	kinds := map[string]int{}
	for _, action := range preview.Data.Actions {
		if action.Status != contractchange.StatusPlanned {
			t.Fatalf("preview action not planned: %+v", action)
		}
		kinds[action.Kind]++
	}
	if kinds[contractchange.ActionFixtureRetype] != 1 || kinds[contractchange.ActionRegenerate] == 0 || len(preview.Data.Refusals) != 0 {
		t.Fatalf("actions=%+v refusals=%+v", preview.Data.Actions, preview.Data.Refusals)
	}
	// Preview never writes.
	if got := readChangeTestFile(t, dir, changeTestFixturePath); got != changeTestFixture(`"42"`) {
		t.Fatalf("preview rewrote fixture:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "web", "generated")); !os.IsNotExist(err) {
		t.Fatalf("preview generated files: %v", err)
	}

	fixed, err := runChangeForTest(t, "--app-root", dir, "--against", "main", "--fix")
	if err != nil || !fixed.OK || !fixed.Data.Applied {
		t.Fatalf("fix err=%v env=%+v", err, fixed)
	}
	if got := readChangeTestFile(t, dir, changeTestFixturePath); got != changeTestFixture(`42`) {
		t.Fatalf("fixture after fix:\n%s", got)
	}
	if types := readChangeTestFile(t, dir, "web/generated/types.ts"); !strings.Contains(types, "readonly id: number;") {
		t.Fatalf("generated types not refreshed:\n%s", types)
	}
	// The user-authored TS consumer is reported, never rewritten.
	if got := readChangeTestFile(t, dir, "web/src/ItemView.tsx"); !strings.Contains(got, `api.getItem({ itemId: "i1" })`) {
		t.Fatalf("frontend source was modified:\n%s", got)
	}

	again, err := runChangeForTest(t, "--app-root", dir, "--against", "main")
	if err != nil || len(again.Data.Actions) != 0 || len(again.Data.Refusals) != 0 || len(again.Data.Changes) != 1 {
		t.Fatalf("second run should be a no-op with the change still reported: err=%v %+v", err, again.Data)
	}
}

func TestChangeFixRefusesOverflowAndWritesNothing(t *testing.T) {
	dir := newChangeTestApp(t, `"2147483648"`)
	env, err := runChangeForTest(t, "--app-root", dir, "--against", "main", "--fix")
	if err == nil || cliExitCode(err) != 3 || env.OK || env.Data.Applied {
		t.Fatalf("expected refusal exit 3, err=%v env=%+v", err, env)
	}
	if len(env.Data.Refusals) != 1 || env.Data.Refusals[0].Rule != "overflow" || env.Data.Refusals[0].Pointer != "/body/id" {
		t.Fatalf("refusals = %+v", env.Data.Refusals)
	}
	if got := readChangeTestFile(t, dir, changeTestFixturePath); got != changeTestFixture(`"2147483648"`) {
		t.Fatalf("refused fixture was rewritten:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "web", "generated")); !os.IsNotExist(err) {
		t.Fatalf("refused run regenerated managed files: %v", err)
	}
}

func TestChangeFixRefusesWorkspaceChangedAfterPlanning(t *testing.T) {
	dir := newChangeTestApp(t, `"42"`)
	current, err := compileForContractCheck(context.Background(), dir)
	if err != nil || !current.Valid() {
		t.Fatalf("compile: %v", err)
	}
	report, err := planContractChange(context.Background(), dir, current, "main")
	if err != nil {
		t.Fatal(err)
	}
	// A concurrent contract edit lands between planning and applying.
	edited := strings.Replace(readChangeTestFile(t, dir, "items/package.scn"), `field "label" { type = string }`, `field "label" { type = optional(string) }`, 1)
	if err := os.WriteFile(filepath.Join(dir, "items", "package.scn"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	err = applyContractChange(context.Background(), dir, current, &report)
	if err == nil || !strings.HasPrefix(err.Error(), "revision_conflict:") {
		t.Fatalf("err = %v, want revision_conflict", err)
	}
	if got := readChangeTestFile(t, dir, changeTestFixturePath); got != changeTestFixture(`"42"`) {
		t.Fatalf("fixture written despite conflict:\n%s", got)
	}
}

func TestChangeRequiresAgainst(t *testing.T) {
	err := runSceneryChange(context.Background(), &bytes.Buffer{}, []string{"--fix"})
	if cliExitCode(err) != 2 {
		t.Fatalf("err = %v (exit %d), want usage error", err, cliExitCode(err))
	}
}
