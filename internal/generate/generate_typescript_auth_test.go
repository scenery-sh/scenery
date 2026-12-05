package generate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/compiler"
)

func TestTypeScriptBrowserAuthIsBrandNeutralAndExported(t *testing.T) {
	source := renderTSBrowserAuth()
	if strings.Contains(strings.ToLower(source), "scenery") {
		t.Fatal("generated auth.ts exposes framework branding")
	}
	for _, required := range []string{
		"export function createBrowserAuth(",
		"export function createStandardAuthClient(",
		"export class StandardAuthError",
		"export function createReauthorizingFetch(",
		"export function extractJwtLifetimeMs(",
		"operatorRefreshToken",
		"navigator",
		"BroadcastChannel",
		"onPrincipalChange",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("generated auth.ts missing %q", required)
		}
	}
}

func TestExactJSONAndInt32CompileAndGenerateAcrossGoAndTypeScript(t *testing.T) {
	root := t.TempDir()
	writeMinimalGenerationFixture(t, root)
	appPath := filepath.Join(root, testAppFilename)
	appBytes, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}
	updatedApp := strings.Replace(string(appBytes),
		"module \"house\" {\n  source = \"./house\"\n}",
		"module \"house\" {\n  source = \"./house\"\n  inputs = {\n    public_api = http_gateway.public_api\n  }\n}",
		1,
	)
	if err := os.WriteFile(appPath, []byte(updatedApp), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgSCN := `package "house" {
  go_contract {
    import_path = "example.test/nativeapp/house/scenerycontract"
  }
}

input "public_api" {
  type = resource_ref("http_gateway")
}

record "payload" {
  field "count" { type = int32 }
  field "plain" { type = json }
  field "exact" { type = exact_json }
}

service "house" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.public_api
    exposure       = "internet"
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.none
  }
}

operation "echo" {
  input = record.payload
  handler { method = "Echo" }
  result "ok" { type = record.payload }
  http {
    method = "POST"
    path = "/items/echo"
    body {
      codec = "json"
      to = operation.echo.input
    }
  }
}

export "echo" {
  value = operation.echo
}
`
	if err := os.WriteFile(filepath.Join(root, "house", "package.scn"), []byte(pkgSCN), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile(root)
	if err != nil || compiled == nil || !compiled.Valid() {
		t.Fatalf("compile failed: %v diagnostics=%#v", err, diagnosticsOf(compiled))
	}
	tsFiles, err := renderTypeScriptClientFiles(compiled, "public_api")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]string{}
	for _, file := range tsFiles {
		byName[filepath.Base(file.Path)] = string(file.Bytes)
	}
	typesTS := byName["types.ts"]
	for _, want := range []string{
		"readonly count: number;",
		"readonly plain: JsonValue;",
		"readonly exact: ExactJsonValue;",
	} {
		if !strings.Contains(typesTS, want) {
			t.Fatalf("types.ts missing %q:\n%s", want, typesTS)
		}
	}
	if !strings.Contains(byName["index.ts"], `export { createBrowserAuth, createReauthorizingFetch, extractJwtLifetimeMs } from "./auth.js";`) {
		t.Fatalf("index.ts does not re-export browser auth helpers from auth.js:\n%s", byName["index.ts"])
	}
	if strings.Contains(strings.ToLower(byName["auth.ts"]), "scenery") {
		t.Fatal("rendered auth.ts contains framework branding")
	}
	serviceFile := ""
	for _, file := range tsFiles {
		if strings.HasSuffix(filepath.ToSlash(file.Path), "/services/house.ts") {
			serviceFile = string(file.Bytes)
			break
		}
	}
	if serviceFile == "" {
		t.Fatal("missing per-service client file services/house.ts")
	}
	if strings.Contains(strings.ToLower(serviceFile), "scenery") {
		t.Fatal("rendered services/house.ts contains framework branding")
	}
	if strings.Contains(serviceFile, "./client.js") || strings.Contains(serviceFile, "../client.js") {
		t.Fatal("per-service client must not import monolithic client.js")
	}
	for _, want := range []string{
		"export class HouseClient",
		"export function createHouseClient(",
		"async echo(",
	} {
		if !strings.Contains(serviceFile, want) {
			t.Fatalf("services/house.ts missing %q:\n%s", want, serviceFile)
		}
	}
}
