package uigen

import (
	"strings"
	"testing"
)

func TestRenderHeadlessReactClientAdapters(t *testing.T) {
	target := Resource{
		Address: "app/typescript_client/public_api",
		Module:  "app",
		Name:    "public_api",
		Kind:    "scenery.typescript-client",
		Spec:    map[string]any{"react": map[string]any{"tsconfig": "web/tsconfig.json"}},
	}
	files, err := Render(&Input{Manifest: &Manifest{}}, target, "web/generated", nil)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	byBase := map[string]string{}
	for _, f := range files {
		byBase[f.Path] = string(f.Bytes)
		if strings.Contains(string(f.Bytes), "scenery-ui") || strings.Contains(string(f.Bytes), "@scenery/ui") || strings.Contains(string(f.Bytes), "@stylexjs/stylex") {
			t.Fatalf("%s references deleted UI catalog:\n%s", f.Path, f.Bytes)
		}
	}
	routes := byBase["web/generated/react/routes.generated.ts"]
	for _, fragment := range []string{
		`export type SceneryAccessMetadata`,
		`export type SceneryRouteDescriptor`,
		`export function createGeneratedRoutes(_client?: PublicApiClient)`,
		`export function matchSceneryRoute(`,
		`segment.startsWith("$")`,
		`path.split(/[?#]/, 1)`,
	} {
		if !strings.Contains(routes, fragment) {
			t.Errorf("routes.generated.ts missing %q:\n%s", fragment, routes)
		}
	}
	for _, wantPath := range []string{
		"web/generated/react/access.generated.tsx",
		"web/generated/react/app.generated.tsx",
		"web/generated/react/sync.generated.tsx",
		"web/generated/react/index.ts",
	} {
		if byBase[wantPath] == "" {
			t.Errorf("missing expected React adapter file %s", wantPath)
		}
	}
}
