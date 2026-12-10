package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

type newAppFile struct{ path, content string }

type newAppPlan struct {
	module string
	files  []newAppFile
}

// planNewApp renders every authored file of a new application. Provider locks
// and generated contracts are produced afterwards from the written sources.
func planNewApp(opts newAppOptions, frameworkVersion string) newAppPlan {
	plan := newAppPlan{module: "hello"}
	if opts.name == plan.module {
		plan.module = "greeter"
	}
	add := func(path, content string) { plan.files = append(plan.files, newAppFile{path, content}) }
	add(".scenery.json", newAppConfig(opts, frameworkVersion))
	add("app.scn", newAppSource(opts, plan.module))
	add(".gitignore", newAppGitignore(opts, plan.module))
	add(plan.module+"/package.scn", newAppPackage(opts, plan.module))

	starter := moduleScaffold{addModuleResult: addModuleResult{Module: plan.module, Runtime: opts.runtime}, cargoDir: "."}
	switch opts.runtime {
	case "go":
		importPath := "example.com/" + opts.name
		add("go.mod", fmt.Sprintf("module %s\n\ngo %s\n\nrequire scenery.sh %s\n", importPath, newAppGoVersion(), newAppFrameworkModuleVersion(frameworkVersion)))
		starter.addGoFiles(importPath + "/" + plan.module)
	case "rust":
		add("Cargo.toml", fmt.Sprintf("[workspace]\nresolver = \"3\"\nmembers = [%q]\n", plan.module))
		starter.addRustFiles(plan.module)
	case "ts", "js":
		add("package.json", "{\n  \"private\": true,\n  \"type\": \"module\"\n}\n")
		starter.addJSFiles()
	case "python":
		starter.addPythonFiles()
	}
	for _, file := range starter.files {
		add(file.Path, string(file.Bytes))
	}
	if opts.frontend == "vite" {
		addViteFrontend(add, opts.name)
	}
	return plan
}

var releasedGoVersion = regexp.MustCompile(`^go(\d+\.\d+\.\d+)$`)

// newAppGoVersion pins the exact Go release this binary was built with, since
// Scenery rejects inexact go.mod versions; development builds fall back to the
// repository's toolchain.
func newAppGoVersion() string {
	if match := releasedGoVersion.FindStringSubmatch(runtime.Version()); match != nil {
		return match[1]
	}
	return "1.27.0"
}

// newAppFrameworkModuleVersion pins the scenery.sh release this producer was
// built from; unversioned, dirty, or VCS pseudo-version builds pin v0.0.0 for
// a linked local checkout.
func newAppFrameworkModuleVersion(version string) string {
	if version == "" || semver.Canonical(version) != version || module.IsPseudoVersion(version) {
		return "v0.0.0"
	}
	return version
}

// newAppConfig renders .scenery.json with fields in a stable, readable order.
// A canonical release producer pins itself as framework_version so the app runs
// on the prebuilt executable without preparing a framework source.
func newAppConfig(opts newAppOptions, frameworkVersion string) string {
	type auth struct {
		Enabled               bool `json:"enabled"`
		AutoBootstrapDatabase bool `json:"auto_bootstrap_database"`
	}
	type env struct {
		Default      bool `json:"default"`
		DevBootstrap bool `json:"dev_bootstrap,omitempty"`
	}
	config := struct {
		Name             string                       `json:"name"`
		FrameworkVersion string                       `json:"framework_version,omitempty"`
		Auth             *auth                        `json:"auth,omitempty"`
		Frontends        map[string]map[string]string `json:"frontends,omitempty"`
		Envs             map[string]env               `json:"envs"`
	}{Name: opts.name, Envs: map[string]env{"local": {Default: true, DevBootstrap: opts.auth}}}
	if version := newAppFrameworkModuleVersion(frameworkVersion); version != "v0.0.0" {
		config.FrameworkVersion = version
	}
	if opts.auth {
		config.Auth = &auth{Enabled: true, AutoBootstrapDatabase: true}
	}
	if opts.frontend == "vite" {
		config.Frontends = map[string]map[string]string{"web": {"root": "web", "adapter": "vite", "mode": "static"}}
	}
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		panic(err)
	}
	return string(encoded) + "\n"
}

func newAppSource(opts newAppOptions, module string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "application %q {}\n\nhttp_gateway \"public_api\" {\n  exposure  = \"internet\"\n  base_path = \"/api\"\n}\n", opts.name)
	if opts.db {
		b.WriteString("\ndata_source \"main\" {\n  provider = provider.postgres\n}\n")
	}
	if opts.auth {
		b.WriteString("\nauthentication \"session\" {\n  provider = std.provider.standard_auth\n  scheme   = \"session\"\n}\n")
	}
	fmt.Fprintf(&b, "\nmodule %q {\n  source = %q\n}\n", module, "./"+module)
	if opts.frontend == "vite" {
		fmt.Fprintf(&b, "\ntypescript_client \"public_api\" {\n  package     = %q\n  output_root = \"web/generated\"\n}\n", "@"+opts.name+"/client")
	}
	return b.String()
}

func newAppPackage(opts newAppOptions, module string) string {
	var dependency string
	if opts.db {
		dependency = "  dependency \"database\" { instance = data_source.main }\n\n"
	}
	authentication := "std.authentication.none"
	route := fmt.Sprintf("    method = \"GET\"\n    path   = \"/%s/ping\"\n", module)
	if opts.auth {
		// Operations require a session by default; the starter ping stays public.
		authentication = "authentication.session"
		route = fmt.Sprintf("    method         = \"GET\"\n    path           = \"/%s/ping\"\n    authentication = std.authentication.none\n", module)
	}
	return fmt.Sprintf(`package %[1]q {}

service %[1]q {
  runtime = %[2]q
%[3]s  http_defaults {
    gateway        = http_gateway.public_api
    authentication = %[4]s
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    timeout        = "10s"
  }
}

operation "ping" {
  input = std.type.unit
  result "ok" { type = string }

  http {
%[5]s  }
}

export "ping" { value = operation.ping }
`, module, opts.runtime, dependency, authentication, route)
}

func newAppGitignore(opts newAppOptions, module string) string {
	lines := []string{"/.scenery/", "/" + module + "/scenerycontract/"}
	switch opts.runtime {
	case "go":
		lines = append(lines, "/internal/scenerygen/")
	case "rust":
		lines = append(lines, "/target/")
	case "ts", "js":
		lines = append(lines, "node_modules/")
	case "python":
		lines = append(lines, "__pycache__/", ".venv/")
	}
	if opts.frontend == "vite" {
		lines = append(lines, "/web/generated/", "/web/dist/", "/web/node_modules/")
	}
	return strings.Join(append(lines, ".DS_Store"), "\n") + "\n"
}

func addViteFrontend(add func(path, content string), name string) {
	add("web/package.json", fmt.Sprintf(`{
  "name": %q,
  "private": true,
  "type": "module",
  "scripts": {
    "dev": "vite",
    "build": "vite build",
    "typecheck": "tsc --noEmit"
  },
  "devDependencies": {
    "typescript": "7.0.2",
    "vite": "7.3.8"
  }
}
`, name+"-web"))
	add("web/tsconfig.json", `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "types": ["vite/client"],
    "strict": true,
    "skipLibCheck": true
  },
  "include": ["src"]
}
`)
	add("web/index.html", fmt.Sprintf(`<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1.0" />
    <title>%s</title>
  </head>
  <body>
    <main id="app">Loading…</main>
    <script type="module" src="/src/main.ts"></script>
  </body>
</html>
`, name))
	add("web/src/main.ts", `import { PublicApiClient, url } from "../generated/index";

const client = new PublicApiClient({ baseUrl: url(window.location.origin) });
const output = document.querySelector<HTMLElement>("#app")!;

client.orThrow
  .ping({})
  .then((message) => {
    output.textContent = "API says: " + message;
  })
  .catch((error: unknown) => {
    output.textContent = "API call failed: " + String(error);
  });
`)
}
