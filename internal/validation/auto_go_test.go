package validation

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"scenery.sh/internal/app"
)

func TestAutoGoChangedValidationDiscoversPackagesAndRespectsBoundaries(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go.mod":                           "module example.test/app\n\ngo 1.27\n",
		"maps/service.go":                  "package maps\n",
		"maps/db/migrations/0001_init.sql": "CREATE TABLE maps (id TEXT);\n",
		"solar/projects/handler.go":        "package projects\n",
		"solar/projects/package.scn":       "package \"projects\" {}\n",
		"nestedmod/go.mod":                 "module example.test/nested\n\ngo 1.27\n",
		"nestedmod/tool.go":                "package nestedmod\n",
		"apps/web/package.json":            "{}\n",
		"house/native/roof.cpp":            "// native\n",
		"house/service.go":                 "package house\n",
		"override/handler.go":              "package override\n",
		"feature/sub/sub.go":               "package sub\n",
		"feature/unmatched_tag.go":         "//go:build scenery_nonexistent_build_tag\n\npackage feature\n",
	}
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	planner := Planner{
		AppRoot: root,
		Config: app.Config{Validation: app.ValidationConfig{
			Default: "quick",
			Profiles: map[string]app.ValidationProfileConfig{
				"quick":    {Steps: []string{"check"}},
				"override": {Paths: []string{"override/**"}, Steps: []string{"check"}},
				"native":   {Description: "Native C++ lane", Manual: true, Paths: []string{"house/native/**"}, Steps: []string{"check"}},
			},
		}},
	}

	previous := CollectChangedFiles
	defer func() { CollectChangedFiles = previous }()

	// Case 1: Go + Go-adjacent SQL/SCN files get auto go test steps; explicit profile still wins.
	CollectChangedFiles = func(context.Context, string, string) ([]string, error) {
		return []string{
			"maps/db/migrations/0001_init.sql",
			"solar/projects/package.scn",
			"override/handler.go",
		}, nil
	}
	plan, err := planner.Plan(context.Background(), PlanRequest{Changed: true, Base: "main"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var gotCommands [][]string
	for _, step := range plan.Steps {
		if step.Profile == autoGoProfileName {
			gotCommands = append(gotCommands, step.Command)
		}
	}
	wantCommands := [][]string{
		{"go", "test", "./maps"},
		{"go", "test", "./solar/projects"},
	}
	if len(gotCommands) != len(wantCommands) {
		t.Fatalf("auto go commands = %v, want %v", gotCommands, wantCommands)
	}
	for i := range wantCommands {
		if !slices.Equal(gotCommands[i], wantCommands[i]) {
			t.Fatalf("auto go command[%d] = %v, want %v", i, gotCommands[i], wantCommands[i])
		}
	}
	result := ExecutePlan(context.Background(), plan, 1, func(context.Context, PlanStep, io.Writer, io.Writer) error { return nil }, nil)
	if !result.OK || !result.Selection.CoverageComplete {
		t.Fatalf("expected complete coverage after auto go steps, got %+v", result)
	}

	// Case 2: Nested go.mod, non-Go app files, manual lanes, and build-constrained Go files stay unverified.
	CollectChangedFiles = func(context.Context, string, string) ([]string, error) {
		return []string{"nestedmod/tool.go", "apps/web/package.json", "house/native/roof.cpp", "feature/unmatched_tag.go"}, nil
	}
	plan, err = planner.Plan(context.Background(), PlanRequest{Changed: true, Base: "main"})
	if err != nil {
		t.Fatalf("Plan case 2: %v", err)
	}
	for _, item := range plan.Selection.Coverage {
		if item.Status != "unverified" {
			t.Fatalf("path %s should remain unverified, got %+v", item.Path, item)
		}
	}
}
