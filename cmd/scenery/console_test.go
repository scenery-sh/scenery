package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"scenery.sh/internal/graph"
	"scenery.sh/internal/machine"
)

func TestRunConsoleSetupOutputJSON(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, false, true, "demo", t.TempDir())

	console.SetupOutput("==> Atlas target: postgres://localhost/example", "stdout")

	envelope, err := machine.DecodeEvent[graph.Diagnostic](out.Bytes(), currentMachineSpecRevision())
	if err != nil {
		t.Fatalf("DecodeEvent: %v\n%s", err, out.String())
	}
	event, ok := envelope.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data = %#v", envelope.Data)
	}
	data, _ := event["data"].(map[string]any)
	if event["type"] != "setup.output" || data["line"] != "==> Atlas target: postgres://localhost/example" || data["stream"] != "stdout" {
		t.Fatalf("event = %+v", event)
	}
}

func TestSetupOutputWriterFlushesPartialLines(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, false, false, "demo", t.TempDir())
	writer := newSetupOutputWriter(console, "stdout", nil)

	if _, err := writer.Write([]byte("==> Atlas target: postgres://localhost/example")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	writer.Close()

	if got := out.String(); !strings.Contains(got, "  • Atlas target: postgres://localhost/example\n") {
		t.Fatalf("output = %q", got)
	}
}

func TestRunConsoleSetupOutputSuppressesSQLNoise(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, false, false, "demo", t.TempDir())

	console.SetupOutput(`NOTICE:  schema "std_auth" already exists, skipping`, "stderr")
	console.SetupOutput("NOTICE:  relation \"atlas_apply_cache\" already exists, skipping", "stderr")
	console.SetupOutput("CREATE SCHEMA", "stdout")
	console.SetupOutput("CREATE INDEX", "stdout")
	console.SetupOutput("COMMENT", "stdout")
	console.SetupOutput("==> Bootstrapping standard auth schema for local auth seeds", "stdout")
	console.SetupOutput("ERROR:  relation does not exist", "stderr")
	console.SetupOutput("applied 3 migrations", "stdout")

	got := out.String()
	for _, banned := range []string{"NOTICE", "CREATE SCHEMA", "CREATE INDEX", "COMMENT\n"} {
		if strings.Contains(got, banned) {
			t.Fatalf("setup output kept noise %q:\n%s", banned, got)
		}
	}
	for _, want := range []string{
		"  • Bootstrapping standard auth schema for local auth seeds\n",
		"ERROR:  relation does not exist",
		"applied 3 migrations",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("setup output missing %q:\n%s", want, got)
		}
	}
}

func TestRunConsoleSetupOutputVerboseKeepsSQLNoise(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, true, false, "demo", t.TempDir())

	console.SetupOutput("CREATE SCHEMA", "stdout")
	if !strings.Contains(out.String(), "CREATE SCHEMA") {
		t.Fatalf("verbose setup output dropped SQL line:\n%s", out.String())
	}
}

func TestRunConsoleAlreadyRunningJSON(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, false, true, "demo", t.TempDir())

	console.AlreadyRunning(74057, "running", runURLs{API: "https://app.localhost/api/"},
		`scenery logs --follow --app-root "/tmp/app"`, `scenery down --app-root "/tmp/app"`)

	envelope, err := machine.DecodeEvent[graph.Diagnostic](out.Bytes(), currentMachineSpecRevision())
	if err != nil {
		t.Fatalf("DecodeEvent: %v\n%s", err, out.String())
	}
	event, ok := envelope.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data = %#v", envelope.Data)
	}
	data, _ := event["data"].(map[string]any)
	if event["type"] != "run.already_running" || data["owner_pid"] != float64(74057) || data["status"] != "running" || data["api_url"] != "https://app.localhost/api/" {
		t.Fatalf("event = %+v", event)
	}
}

// A failed build names its operation, so its build.error joins the build.step
// records of the same build.
func TestRunConsoleRebuildFailedNamesItsOperation(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, false, true, "demo", t.TempDir())
	console.RebuildFailed(fmt.Errorf("prepare: %w", devBuildOperationError{operationID: "build-1-2", err: usageErrorf("stale clients")}))

	envelope, err := machine.DecodeEvent[graph.Diagnostic](out.Bytes(), currentMachineSpecRevision())
	if err != nil {
		t.Fatalf("DecodeEvent: %v\n%s", err, out.String())
	}
	event, _ := envelope.Data.(map[string]any)
	data, _ := event["data"].(map[string]any)
	diagnostic, _ := data["diagnostic"].(map[string]any)
	if event["type"] != "build.error" || data["operation_id"] != "build-1-2" || data["stage"] != "rebuild" || diagnostic["code"] != "SCN8001" || data["exit_code"] != float64(2) {
		t.Fatalf("event = %+v", event)
	}
}
