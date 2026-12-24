package validation

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"scenery.sh/internal/app"
)

func rustFixture(t *testing.T) Planner {
	t.Helper()
	root := filepath.Join(t.TempDir(), "app with spaces")
	for file, content := range map[string]string{
		"Cargo.toml":             "[workspace]\nresolver = \"2\"\nmembers = [\"engine\",\"other\"]\n",
		"engine/Cargo.toml":      "[package]\nname=\"engine\"\nversion=\"0.1.0\"\nedition=\"2021\"\n[features]\nextra=[]\n",
		"engine/src/lib.rs":      "mod util;\n#[cfg(feature=\"extra\")] mod optional;\n#[test] fn works(){ assert_eq!(util::value(),42); }\n",
		"engine/src/util.rs":     "pub fn value() -> u32 {42}\n",
		"engine/src/optional.rs": "compile_error!(\"not in this configuration\");\n",
		"other/Cargo.toml":       "[package]\nname=\"other\"\nversion=\"0.1.0\"\nedition=\"2021\"\n",
		"other/src/lib.rs":       "compile_error!(\"unrelated crate\");\n",
	} {
		name := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "cargo", "generate-lockfile", "--offline")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo: %v: %s", err, out)
	}
	p := coveragePlanner()
	p.AppRoot = root
	return p
}

func changedPlan(t *testing.T, p Planner, paths ...string) ResolvedPlan {
	t.Helper()
	previous := CollectChangedFiles
	defer func() { CollectChangedFiles = previous }()
	CollectChangedFiles = func(context.Context, string, string) ([]string, error) { return paths, nil }
	plan, err := p.Plan(t.Context(), PlanRequest{Changed: true, Base: "main"})
	if err != nil || len(plan.Diagnostics) > 0 {
		t.Fatalf("plan: %v, %v", err, plan.Diagnostics)
	}
	return plan
}

func TestRustChangedChecksAccountForActualCargoInputs(t *testing.T) {
	p := rustFixture(t)
	plan := changedPlan(t, p, "engine/Cargo.toml", "engine/src/lib.rs", "engine/src/util.rs", "engine/src/optional.rs")
	if len(plan.Steps) != 2 || plan.Steps[1].Profile != autoRustProfileName || !slices.Contains(plan.Steps[1].Command, "engine") {
		t.Fatal(plan.Steps)
	}
	for range 2 {
		result := ExecutePlan(t.Context(), plan, 1, func(ctx context.Context, step PlanStep, out, errOut io.Writer) error {
			if step.Profile != "auto:rust" {
				return nil
			}
			cmd := exec.CommandContext(ctx, step.Command[0], step.Command[1:]...)
			cmd.Dir, cmd.Stdout, cmd.Stderr = step.CWD, out, errOut
			return cmd.Run()
		}, nil)
		if len(result.Steps) != 2 || !result.Steps[1].OK {
			t.Fatalf("Cargo failed: %+v", result.Steps)
		}
		for _, item := range result.Selection.Coverage {
			if (item.Status == "checked") == strings.HasSuffix(item.Path, "optional.rs") {
				t.Fatalf("wrong coverage: %+v", item)
			}
		}
		if suggestions := result.Selection.SuggestedProfiles; len(suggestions) != 1 || !slices.Equal(suggestions[0].Paths, []string{"./engine/src/optional.rs"}) || !strings.Contains(suggestions[0].Guidance, "features") {
			t.Fatalf("missing targeted profile suggestion: %+v", suggestions)
		}
		if result.OK || result.Selection.CoverageComplete || !strings.Contains(result.NextActions[0], "optional.rs") {
			t.Fatalf("unexpected result: %+v", result.Selection)
		}
	}
	if plan.Selection.Coverage[3].Status != "planned" {
		t.Fatal("execution mutated the plan")
	}
}

func TestRustChangedChecksRespectOwnersAndWorkspaceBoundaries(t *testing.T) {
	p := rustFixture(t)
	p.Config.Validation.Profiles["owner"] = app.ValidationProfileConfig{Paths: []string{"engine/src/lib.rs"}, Steps: []string{"check"}}
	p.Config.Validation.Profiles["manual"] = app.ValidationProfileConfig{Manual: true, Description: "Extra features", Paths: []string{"engine/src/optional.rs"}, Steps: []string{"check"}}
	p.Config.Validation.Exemptions = append(p.Config.Validation.Exemptions, app.ValidationExemptionConfig{Paths: []string{"engine/src/util.rs"}, Reason: "Test exemption"})
	if err := os.Symlink(filepath.Join(p.AppRoot, "engine"), filepath.Join(p.AppRoot, "linked")); err != nil {
		t.Fatal(err)
	}
	plan := changedPlan(t, p, "engine/src/lib.rs", "engine/src/optional.rs", "engine/src/util.rs", "linked/src/lib.rs", "new/[brand].wgsl", "new/other.wgsl")
	if slices.Contains(plan.Profiles, autoRustProfileName) || plan.Selection.Coverage[2].Status != "exempt" || len(plan.Selection.SuggestedProfiles) != 2 {
		t.Fatal(plan.Selection)
	}
	suggestion := plan.Selection.SuggestedProfiles[1]
	if suggestion.Name != "new" || len(suggestion.Paths) != 2 || !globMatches(suggestion.Paths[0], "new/[brand].wgsl") || globMatches(suggestion.Paths[0], "new/a.wgsl") {
		t.Fatal(suggestion)
	}
	plan = changedPlan(t, p, "Cargo.lock", "Cargo.toml", "other/src/lib.rs")
	if len(plan.Steps) != 2 || !slices.Contains(plan.Steps[1].Command, "--workspace") {
		t.Fatal(plan.Steps)
	}
	if err := os.WriteFile(filepath.Join(p.AppRoot, "engine", "Cargo.lock"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	plan = changedPlan(t, p, "engine/Cargo.lock")
	if len(plan.Steps) != 1 || plan.Selection.Coverage[0].Status != "unverified" {
		t.Fatal(plan)
	}
	if err := os.Remove(filepath.Join(p.AppRoot, "Cargo.lock")); err != nil {
		t.Fatal(err)
	}
	plan = changedPlan(t, p, "engine/src/lib.rs", "other/src/lib.rs")
	if slices.Contains(plan.Profiles, autoRustProfileName) || len(plan.Selection.SuggestedProfiles) != 1 {
		t.Fatal(plan.Selection)
	}
	if _, err := os.Stat(filepath.Join(p.AppRoot, "Cargo.lock")); !os.IsNotExist(err) {
		t.Fatal("preview generated a lockfile")
	}
}
