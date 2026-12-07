package generate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/tscheck"
)

func TestGeneratedDetailPageCompilesWithManagedTypeScriptChecker(t *testing.T) {
	binary := os.Getenv("SCENERY_TSC_BINARY")
	if binary == "" {
		t.Skip("SCENERY_TSC_BINARY is not set")
	}
	root := t.TempDir()
	copyTree(t, filepath.Join("..", "compiler", "testdata", "house"), root)
	appPath := filepath.Join(root, testAppFilename)
	appSource, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}
	appSource = []byte(strings.Replace(string(appSource), `  output_root = "clients/generated/public_api"
}`, `  output_root = "clients/generated/public_api"

  react {
    tsconfig = "tsconfig.json"
  }
}`, 1))
	if err := os.WriteFile(appPath, appSource, 0o644); err != nil {
		t.Fatal(err)
	}
	packagePath := filepath.Join(root, "house", testPackageFilename)
	packageSource, err := os.ReadFile(packagePath)
	if err != nil {
		t.Fatal(err)
	}
	packageSource = []byte(strings.Replace(string(packageSource), `path         = "/house/scenes/{scene_id}"`, `path         = "/house/scenes/{id}"`, 1))
	packageSource = []byte(strings.Replace(string(packageSource), `
  param "scene_id" {
    input = "id"
  }
`, "\n", 1))
	packageSource = []byte(strings.Replace(string(packageSource), `
  table "events" {
    label = "Events"
    page  = table_page.scene_events
    param = "scene_id"
    input = "scene_id"
  }
`, "\n", 1))
	if err := os.WriteFile(packagePath, packageSource, 0o644); err != nil {
		t.Fatal(err)
	}
	tsconfig := []byte(`{"compilerOptions":{"strict":true,"jsx":"react-jsx","module":"NodeNext","moduleResolution":"NodeNext","target":"ES2022","lib":["ES2022","DOM"],"skipLibCheck":true},"include":["clients/generated/public_api/react/**/*.ts","clients/generated/public_api/react/**/*.tsx","house/**/*.tsx"]}`)
	if err := os.WriteFile(filepath.Join(root, "tsconfig.json"), tsconfig, 0o644); err != nil {
		t.Fatal(err)
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	nodeModules := os.Getenv("SCENERY_REACT_NODE_MODULES")
	if nodeModules == "" {
		nodeModules = filepath.Join(repoRoot, "apps", "console", "node_modules")
	}
	if _, err := os.Stat(filepath.Join(nodeModules, "@tanstack", "react-router")); err != nil {
		t.Skip("SCENERY_REACT_NODE_MODULES does not provide @tanstack/react-router")
	}
	if err := os.Symlink(nodeModules, filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	result, err := compiler.Compile(root)
	if err != nil || !result.Valid() {
		t.Fatalf("compile detail fixture: %v diagnostics=%#v", err, result.Diagnostics)
	}
	var target Resource
	for _, resource := range result.Manifest.Resources {
		if resource.Address == "app/typescript_client/public_api" {
			target = resource
			break
		}
	}
	files, err := renderTypeScriptTarget(result, target)
	if err != nil {
		t.Fatal(err)
	}
	detailSource := generatedSourceWithSuffix(files, "/scene_detail.generated.tsx")
	for _, fragment := range []string{"export type SceneDetailParams", "readonly id: string", "id: params.id"} {
		if !strings.Contains(detailSource, fragment) {
			t.Fatalf("implicit-param detail output missing %q:\n%s", fragment, detailSource)
		}
	}
	if strings.Contains(detailSource, "DetailRelated") {
		t.Fatalf("detail output without related tables imports or renders DetailRelated:\n%s", detailSource)
	}
	staged := make([]tscheck.File, 0, len(files))
	for _, file := range files {
		if !file.Remove {
			staged = append(staged, tscheck.File{Path: file.Path, Bytes: file.Bytes})
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := tscheck.Check(ctx, binary, root, filepath.Join(root, "clients", "generated", "public_api"), "tsconfig.json", staged); err != nil {
		t.Fatal(err)
	}
}
