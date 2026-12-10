package build

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestReleaseWorkflowBuildsPrebuiltPlatforms keeps the release matrix, the
// installer, and the Homebrew renderer aligned with prebuiltReleasePlatforms.
func TestReleaseWorkflowBuildsPrebuiltPlatforms(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []struct {
						Platform string `yaml:"platform"`
						Runner   string `yaml:"runner"`
					} `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatalf("release.yml does not parse: %v", err)
	}
	var platforms []string
	for _, entry := range workflow.Jobs["build"].Strategy.Matrix.Include {
		if entry.Runner == "" {
			t.Errorf("matrix platform %q has no runner", entry.Platform)
		}
		platforms = append(platforms, entry.Platform)
	}
	slices.Sort(platforms)
	if !slices.Equal(platforms, prebuiltReleasePlatforms) {
		t.Fatalf("release.yml matrix platforms = %v, want %v", platforms, prebuiltReleasePlatforms)
	}
	for _, script := range []string{"install.sh", "render-homebrew-formula.sh"} {
		body, err := os.ReadFile(filepath.Join(root, "scripts", script))
		if err != nil {
			t.Fatal(err)
		}
		for _, platform := range prebuiltReleasePlatforms {
			if !strings.Contains(string(body), platform) {
				t.Errorf("scripts/%s does not handle platform %s", script, platform)
			}
		}
	}
}
