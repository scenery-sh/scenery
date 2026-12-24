package main

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/validation"
)

func validationFixtureRoot(t *testing.T, config string) string {
	t.Helper()
	root := canonicalTestDir(t)
	writeTestAppFile(t, root, ".scenery.json", config)
	writeTestAppFile(t, root, "go.mod", "module example.com/app\n\ngo 1.24\n")
	return root
}

func TestValidateDryRunDoesNotExecute(t *testing.T) {
	t.Parallel()

	root := validationFixtureRoot(t, `{
		"name": "demo",
		"validation": {
			"default": "quick",
			"profiles": {
				"quick": {"cost": "low", "steps": ["task:demo:touch"]}
			}
		}
	}`)

	var out bytes.Buffer
	if err := runSceneryValidate(context.Background(), &out, []string{"quick", "--app-root", root, "--dry-run", "-o", "json"}); err != nil {
		t.Fatalf("validate dry-run: %v", err)
	}
	if fileExists(filepath.Join(root, "SHOULD_NOT_EXIST")) {
		t.Fatalf("dry-run executed shell task")
	}
	var resp validationPlanResponse
	if err := decodeCLIJSON(out.Bytes(), &resp); err != nil {
		t.Fatalf("decodeCLIJSON: %v\n%s", err, out.String())
	}
	if !resp.OK || !resp.DryRun || resp.RunID == "" || len(resp.Steps) != 1 || resp.Steps[0].Name != "task:demo:touch" {
		t.Fatalf("resp = %+v", resp)
	}

	out.Reset()
	if err := runSceneryValidate(t.Context(), &out, []string{"quick", "--app-root", root, "--dry-run", "--write", "-o", "json"}); err != nil {
		t.Fatal(err)
	}
	var written validationPlanResponse
	if err := decodeCLIJSON(out.Bytes(), &written); err != nil {
		t.Fatal(err)
	}
	archive, err := readHarnessJSON[validationResultResponse](filepath.Join(root, ".scenery/harness/validation/latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if archive.Run.ID != written.RunID || !archive.Run.InputsStable || archive.Run.InputRevision == "" ||
		archive.Run.FinalInputRevision != archive.Run.InputRevision || archive.ExecutedSteps != 0 || len(archive.OmittedSteps) != 1 {
		t.Fatalf("archived preview lost its input identity or step coverage: %+v", archive)
	}
}

func TestValidateRunsCodeTaskAndWritesResult(t *testing.T) {
	t.Parallel()

	root := validationFixtureRoot(t, `{
		"name": "demo",
		"validation": {
			"default": "quick",
			"profiles": {
				"quick": {"cost": "low", "steps": ["task:demo:ok"]}
			}
		}
	}`)
	writeTestAppFile(t, root, "demo/tasks/ok.task.go", "//go:build ignore\n\npackage main\nimport \"fmt\"\nfunc main(){fmt.Print(\"hello\")}\n")

	runCommand := func(cmd *exec.Cmd) error {
		assertValidationGoTaskCommand(t, cmd, root, "./demo/tasks/ok.task.go")
		_, err := io.WriteString(cmd.Stdout, "hello")
		return err
	}
	var out bytes.Buffer
	if err := runSceneryValidateWithTaskCommandRunner(context.Background(), &out, []string{"--app-root", root, "-o", "json", "--write"}, runCommand); err != nil {
		t.Fatalf("validate: %v\n%s", err, out.String())
	}
	var resp validationResultResponse
	if err := decodeCLIJSON(out.Bytes(), &resp); err != nil {
		t.Fatalf("decodeCLIJSON: %v\n%s", err, out.String())
	}
	if !resp.OK || len(resp.Steps) != 1 || resp.Steps[0].Evidence.StdoutTail != "hello" {
		t.Fatalf("resp = %+v", resp)
	}
	if !fileExists(filepath.Join(root, ".scenery/harness/validation/latest.json")) {
		t.Fatalf("latest validation result was not written")
	}
}

func TestValidateProfileEnvFlowsToNestedTasks(t *testing.T) {
	t.Parallel()

	root := validationFixtureRoot(t, `{
		"name": "demo",
		"validation": {
			"default": "full",
			"profiles": {
				"full": {
					"env": {"PARENT_VALUE": "parent", "TASK_VALUE": "profile"},
					"steps": ["profile:quick"]
				},
				"quick": {"steps": ["task:demo:print-env"]}
			}
		}
	}`)
	writeTestAppFile(t, root, "demo/tasks/print-env.task.go", "//go:build ignore\n\npackage main\nimport (\"fmt\"; \"os\")\nfunc main(){fmt.Printf(\"%s/%s\", os.Getenv(\"PARENT_VALUE\"), os.Getenv(\"TASK_VALUE\"))}\n")

	runCommand := func(cmd *exec.Cmd) error {
		assertValidationGoTaskCommand(t, cmd, root, "./demo/tasks/print-env.task.go")
		_, err := io.WriteString(cmd.Stdout, envValueFromList(cmd.Env, "PARENT_VALUE")+"/"+envValueFromList(cmd.Env, "TASK_VALUE"))
		return err
	}
	var out bytes.Buffer
	if err := runSceneryValidateWithTaskCommandRunner(context.Background(), &out, []string{"--app-root", root, "-o", "json"}, runCommand); err != nil {
		t.Fatalf("validate: %v\n%s", err, out.String())
	}
	var resp validationResultResponse
	if err := decodeCLIJSON(out.Bytes(), &resp); err != nil {
		t.Fatalf("decodeCLIJSON: %v\n%s", err, out.String())
	}
	if got := resp.Steps[0].Evidence.StdoutTail; got != "parent/profile" {
		t.Fatalf("stdout tail = %q", got)
	}
	if strings.Join(resp.Selection.ResolvedProfiles, ",") != "full,quick" {
		t.Fatalf("resolved profiles = %+v", resp.Selection.ResolvedProfiles)
	}
}

func TestValidateChangedSelectsMatchingProfiles(t *testing.T) {
	t.Parallel()

	root := validationFixtureRoot(t, `{
		"name": "demo",
		"validation": {
			"default": "quick",
			"profiles": {
				"quick": {"cost": "low", "steps": ["task:demo:quick"]},
				"pulse": {"cost": "medium", "paths": ["apps/pulse/**"], "steps": ["task:demo:pulse"]}
			}
		}
	}`)

	oldCollect := validation.CollectChangedFiles
	validation.CollectChangedFiles = func(context.Context, string, string) ([]string, error) {
		return []string{"apps/pulse/src/App.tsx", "shaders/draw.wgsl"}, nil
	}
	t.Cleanup(func() { validation.CollectChangedFiles = oldCollect })

	var out bytes.Buffer
	if err := runSceneryValidate(context.Background(), &out, []string{"changed", "--app-root", root, "--base", "origin/main", "--dry-run", "-o", "json"}); err != nil {
		t.Fatalf("validate changed: %v\n%s", err, out.String())
	}
	var resp validationPlanResponse
	if err := decodeCLIJSON(out.Bytes(), &resp); err != nil {
		t.Fatalf("decodeCLIJSON: %v\n%s", err, out.String())
	}
	if strings.Join(resp.Selection.ResolvedProfiles, ",") != "quick,pulse" {
		t.Fatalf("resolved profiles = %+v", resp.Selection.ResolvedProfiles)
	}
	if len(resp.Selection.MatchedProfiles) != 1 || resp.Selection.MatchedProfiles[0].Profile != "pulse" {
		t.Fatalf("matches = %+v", resp.Selection.MatchedProfiles)
	}
	if len(resp.Selection.SuggestedProfiles) != 1 || resp.Selection.SuggestedProfiles[0].Name != "shaders" || resp.Selection.CoverageComplete {
		t.Fatalf("uncovered path did not get a suggestion: %+v", resp.Selection)
	}
	var payload any
	if err := decodeCLIJSON(out.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if diagnostics := validateHarnessJSONSchemaFile(filepath.Join(repoRootForTest(t), "docs", "schemas", "scenery.validation.plan.schema.json"), payload); len(diagnostics) != 0 {
		t.Fatalf("schema diagnostics = %v", diagnostics)
	}
}
func assertValidationGoTaskCommand(t *testing.T, cmd *exec.Cmd, root, taskPath string) {
	t.Helper()
	if filepath.Base(cmd.Path) != "go" || cmd.Dir != root || strings.Join(cmd.Args[1:], " ") != "run "+taskPath {
		t.Fatalf("validation task command = %+v, want go run %s from %s", cmd, taskPath, root)
	}
}

func TestValidateInputExclusionsAreExactAndSharedByAllProfiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		profile, path string
		stable        bool
	}{
		{"quick", "training/datasets/chunk.bin", true},
		{"quick", "training/.venv/lib/package.py", true},
		{"quick", "training/datasets-next/source.py", false},
		{"quick", "other/datasets/input.bin", false},
		{"quick", "training/train.py", false},
		{"full", "training/datasets/chunk.bin", false},
		{"full", "training/.venv/lib/package.py", true},
	} {
		t.Run(tc.profile+"/"+tc.path, func(t *testing.T) {
			root := validationFixtureRoot(t, `{"name":"demo","validation":{"profiles":{
 "quick":{"exclude_input_dirs":["training/.venv","training/datasets"],"commands":[{"command":"check"}]},
 "full":{"exclude_input_dirs":["training/.venv"],"steps":["profile:quick"]}
 }}}`)
			writeTestAppFile(t, root, tc.path, "before")
			var out bytes.Buffer
			err := runSceneryValidateWithTaskCommandRunner(t.Context(), &out, []string{tc.profile, "--app-root", root, "-o", "json"}, func(*exec.Cmd) error {
				writeTestAppFile(t, root, tc.path, "after")
				return nil
			})
			var result validationResultResponse
			if decodeErr := decodeCLIJSON(out.Bytes(), &result); decodeErr != nil {
				t.Fatalf("%v: %s", decodeErr, out.String())
			}
			if result.Run.InputsStable != tc.stable || result.OK != tc.stable || (err == nil) != tc.stable || result.ExecutedSteps != 1 {
				t.Fatalf("err=%v run=%+v", err, result.Run)
			}
			if !strings.Contains(result.Run.InputScope, "training/.venv") || strings.Contains(result.Run.InputScope, "training/datasets") != (tc.profile == "quick") {
				t.Fatal(result.Run.InputScope)
			}
		})
	}
}
