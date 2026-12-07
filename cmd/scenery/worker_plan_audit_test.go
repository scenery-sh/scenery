package main

import (
	"os"
	"path/filepath"
	"testing"

	"scenery.sh/internal/compiler"
)

func TestOperationAuditFlagCompilesAndProjectsIntoWorkerPlan(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"app.scn": `
workspace {
  implementation_root "application" {
    path             = "."
    revision_include = ["**/*.go", "go.mod", "go.sum"]
  }

  managed_generated_roots = [
    "projects/scenerycontract",
    "internal/scenerygen",
  ]
}

go_module "application" {
  root        = "."
  import_path = "example.test/demo"
}

go_toolchain "application" {
  version     = "1.27.0"
  experiments = []
}

go_target "development" {
  role      = "development"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
  cgo       = "disabled"
}

go_target "artifact" {
  role      = "artifact"
  platform  = "host"
  toolchain = go_toolchain.application
  module    = go_module.application
  packages  = ["./..."]
  cgo       = "disabled"
}

application "demo" {
}

module "projects" {
  source = "./projects"
}
`,
		"projects/package.scn": `
package "projects" {
  go_contract {
    import_path = "example.test/demo/projects"
  }
}

service "projects" {
  runtime = "go"

  implementation {
    constructor = "New"
  }
}

record "delete_input" {
  field "id" {
    type = string
  }
}

operation "delete_project" {
  service = service.projects
  input   = record.delete_input
  audit   = true

  handler {
    method = "DeleteProject"
  }

  result "ok" {
    type = std.type.unit
  }
}

operation "list_projects" {
  service = service.projects
  input   = std.type.unit

  handler {
    method = "ListProjects"
  }

  result "ok" {
    type = std.type.unit
  }
}
`,
	}
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	compiled, err := compiler.Compile(root)
	if err != nil {
		t.Fatal(err)
	}
	if !compiled.Valid() {
		t.Fatalf("expected valid compilation with operation audit = true, got diagnostics: %+v", compiled.Diagnostics)
	}
	workers, err := projectWorkerServices(compiled.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 {
		t.Fatalf("workers = %d, want 1", len(workers))
	}
	deletePlan, ok := workers[0].Operations["projects/operation/delete_project"]
	if !ok {
		t.Fatalf("missing delete_project in worker plan: %+v", workers[0].Operations)
	}
	if !deletePlan.Audit {
		t.Fatalf("expected delete_project.Audit = true, got false")
	}
	listPlan, ok := workers[0].Operations["projects/operation/list_projects"]
	if !ok {
		t.Fatalf("missing list_projects in worker plan")
	}
	if listPlan.Audit {
		t.Fatalf("expected list_projects.Audit = false, got true")
	}

	// Non-boolean audit in .scn is rejected by compilation diagnostics.
	badRoot := t.TempDir()
	files["projects/package.scn"] = `
package "projects" {
  go_contract {
    import_path = "example.test/demo/projects"
  }
}

service "projects" {
  runtime = "go"

  implementation {
    constructor = "New"
  }
}

operation "bad_audit" {
  service = service.projects
  input   = std.type.unit
  audit   = "yes"

  handler {
    method = "BadAudit"
  }

  result "ok" {
    type = std.type.unit
  }
}
`
	for rel, content := range files {
		full := filepath.Join(badRoot, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	badCompiled, err := compiler.Compile(badRoot)
	if err != nil {
		t.Fatal(err)
	}
	if badCompiled.Valid() {
		t.Fatal("expected diagnostic for non-boolean audit attribute in .scn")
	}
}
