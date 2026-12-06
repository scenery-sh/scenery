package repoinfo

import (
	"strings"

	"scenery.sh/internal/harnessreport"
)

const (
	ValidationDocumentation      = "documentation-only"
	ValidationGoPackage          = "go-package"
	ValidationCLIJSONContract    = "cli-json-contract"
	ValidationCompilerGenerator  = "compiler-or-generator"
	ValidationUICatalog          = "ui-catalog"
	ValidationReleaseRuntime     = "release-sensitive-or-runtime"
	ValidationRepositoryFallback = "repository-fallback"

	ValidationQuickCommand = "go run ./scripts/verify --quick --summary --write"
	ValidationFullCommand  = "go run ./scripts/verify --summary --write"
	// ValidationCatalogTypecheckCommand typechecks the ui/ catalog with the
	// TypeScript tooling dependencies under tools/typescript.
	ValidationCatalogTypecheckCommand = "tools/typescript/node_modules/.bin/tsc -p internal/generate/testdata/tsconfig.catalog.json"
)

var FixtureRegenerationCommands = []string{
	"go run ./cmd/scenery generate --target typescript_client.public_api --app-root internal/compiler/testdata/native -o json",
	"go run ./cmd/scenery generate --target typescript_client.public_api --app-root internal/compiler/testdata/house -o json",
	"go run ./cmd/scenery generate --target typescript_client.public_api --app-root examples/webhook-inbox -o json",
	"go run ./cmd/scenery generate --target typescript_client.public_api --app-root testdata/apps/worktree-postgres -o json",
	"go run ./cmd/scenery generate --target typescript_client.public_api --app-root testdata/assistant -o json",
}

// addHarnessChangedAreaValidation turns path and contract matches into the
// minimum command union for the current change. The classes are deliberately
// mechanical: agents should not have to decide whether a change feels large.
func addHarnessChangedAreaValidation(report *harnessreport.ChangedAreaReport, commands, docs map[string]bool) []string {
	if len(report.ChangedFiles) == 0 {
		return []string{}
	}

	classes := map[string]bool{}
	if harnessDocumentationOnlyChange(report.ChangedFiles) {
		classes[ValidationDocumentation] = true
		commands[ValidationQuickCommand] = true
		return SortedStringSet(classes)
	}

	if len(report.AffectedPackages) > 0 {
		classes[ValidationGoPackage] = true
		commands["go test ./..."] = true
	}

	for _, file := range report.ChangedFiles {
		if harnessCLIJSONContractPath(file.Path, file.Category) {
			classes[ValidationCLIJSONContract] = true
		}
		if file.Category == "docs" {
			continue
		}
		if strings.HasPrefix(file.Path, "internal/compiler/") ||
			strings.HasPrefix(file.Path, "internal/generate/") ||
			harnessOptionalUIPath(file.Path) ||
			strings.HasPrefix(file.Path, "cmd/scenery/generate") {
			classes[ValidationCompilerGenerator] = true
		}
		if strings.HasPrefix(file.Path, "ui/") || strings.HasPrefix(file.Path, "tools/typescript/") {
			classes[ValidationUICatalog] = true
		}
		if strings.HasPrefix(file.Path, "testdata/apps/polyglot/") {
			commands["go run ./scripts/verify --probe polyglot-tests --summary --write"] = true
		}
		switch file.Path {
		case "internal/compiler/domain_events_validate.go", "internal/generate/generate_publishers.go", "cmd/scenery/worker_plan_events.go",
			"sdk/rust/scenery-kernel/src/events.rs", "scripts/verify/harness_self_domain_events.go":
			commands["go run ./scripts/verify --probe domain-events --summary --write"] = true
		}
		if harnessReleaseSensitivePath(file.Path, file.Category) {
			classes[ValidationReleaseRuntime] = true
		}
	}

	if classes[ValidationCLIJSONContract] {
		commands["go test ./cmd/scenery"] = true
		commands[ValidationQuickCommand] = true
	}
	if classes[ValidationCompilerGenerator] {
		for _, command := range FixtureRegenerationCommands {
			commands[command] = true
		}
		commands["go test ./..."] = true
	}
	if classes[ValidationUICatalog] {
		commands[ValidationCatalogTypecheckCommand] = true
		commands["go test ./internal/generate"] = true
		for _, command := range FixtureRegenerationCommands {
			commands[command] = true
		}
	}
	if classes[ValidationReleaseRuntime] {
		commands[ValidationFullCommand] = true
		delete(commands, ValidationQuickCommand)
	}
	if len(classes) == 0 {
		classes[ValidationRepositoryFallback] = true
		commands["go test ./..."] = true
	}
	return SortedStringSet(classes)
}

func harnessDocumentationOnlyChange(files []harnessreport.ChangedFile) bool {
	if len(files) == 0 {
		return false
	}
	for _, file := range files {
		if file.Category != "docs" {
			return false
		}
	}
	return true
}

func harnessCLIJSONContractPath(path, category string) bool {
	return category == "cli" ||
		category == "schema" ||
		strings.HasPrefix(path, "internal/machine/")
}

func harnessReleaseSensitivePath(path, category string) bool {
	switch category {
	case "runtime", "dependency", "script", "rust-kernel", "rust-sdk", "js-sdk", "python-sdk":
		return true
	}
	if harnessConnectionPath(path) {
		return true
	}
	for _, prefix := range []string{
		"cmd/scenery/agent",
		"cmd/scenery/build",
		"cmd/scenery/dashboard",
		"cmd/scenery/db_",
		"cmd/scenery/dev",
		"cmd/scenery/edge",
		"cmd/scenery/harness",
		"cmd/scenery/local",
		"cmd/scenery/observability",
		"cmd/scenery/postgres",
		"cmd/scenery/process",
		"cmd/scenery/snapshot",
		"cmd/scenery/storage",
		"cmd/scenery/system",
		"cmd/scenery/victoria",
		"cmd/scenery/watch",
		"cmd/scenery/worker",
		"internal/agent/",
		"internal/app/",
		"internal/authbridge/",
		"internal/build/",
		"internal/desktop/",
		"internal/devdash/",
		"internal/devmeta/",
		"internal/devreport/",
		"internal/doctor/",
		"internal/durable/",
		"internal/localproxy/",
		"internal/observability/",
		"internal/postgresdb/",
		"internal/runtimeapi/",
		"internal/sqlitedb/",
		"internal/storage/",
		"internal/storageconfig/",
		"internal/testsuite/",
		"internal/toolchain/",
		"internal/victoria/",
		"internal/watchignore/",
		"internal/wire/",
		"internal/workspacetx/",
	} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}
