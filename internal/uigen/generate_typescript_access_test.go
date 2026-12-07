package uigen

import (
	"strings"
	"testing"
)

func TestRenderReactRoutesCarriesAccessMetadataAndMatcher(t *testing.T) {
	page := Resource{Address: "app/content_page/projects", Module: "app", Name: "projects", Kind: "scenery.content-page", Spec: map[string]any{
		"path": "/projects/{project_id}", "application_key": " MicroGRID ", "access_key": "projects.Read",
	}}
	source := renderReactRoutes(&Input{Manifest: &Manifest{}}, []reactRoutePage{{resource: page, component: "ProjectsPage", params: []reactRouteParam{{routeName: "project_id", propName: "project_id"}}}})
	for _, fragment := range []string{
		`export type SceneryAccessMetadata`,
		`applicationKey: " MicroGRID "`,
		`accessKey: "projects.Read"`,
		`export function matchSceneryRoute(`,
		`segment.startsWith("$")`,
		`path.split(/[?#]/, 1)`,
	} {
		if !strings.Contains(source, fragment) {
			t.Errorf("generated routes missing %q:\n%s", fragment, source)
		}
	}
}
