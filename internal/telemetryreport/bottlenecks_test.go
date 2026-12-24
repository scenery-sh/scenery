package telemetryreport

import (
	"path/filepath"
	"testing"
	"time"

	"scenery.sh/internal/devtelemetry"
)

func TestRuntimeIssuesAcrossRotationAndWindow(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	fault := func(id string, at time.Time, count int) devtelemetry.Event {
		return devtelemetry.Event{Kind: "runtime_fault", Generation: 2, At: at, App: &devtelemetry.App{ID: "shop", Name: "Shop"},
			RuntimeFault: &devtelemetry.RuntimeFault{Component: "engine", Target: "pay", ErrorClass: "timeout", EpisodeID: id, Count: count, FirstAt: base, LastAt: at}}
	}
	last := base.Add(2 * time.Minute)
	recovery := fault("first", last, 0)
	recovery.Kind, recovery.At = "runtime_recovered", last.Add(time.Second)
	other := fault("first", last, 400)
	other.App.ID, other.App.Name = "other", "Other"
	next := fault("first", last, 3)
	next.Generation = 3
	invalid := recovery
	invalid.Kind = "runtime_fault"
	legacy := devtelemetry.Event{Kind: "runtime_fault", Generation: 2, At: last, App: next.App,
		RuntimeFault: &devtelemetry.RuntimeFault{Component: "engine", Target: "pay", ErrorClass: "timeout"}}
	root := t.TempDir()
	active := filepath.Join(root, "telemetry.jsonl")
	writeLines(t, active, recovery, other, next, legacy, invalid, fault("parallel", last, 2))
	writeLines(t, filepath.Join(root, "telemetry-archive", "cli-old", "telemetry.jsonl"),
		fault("first", base, 1), fault("first", base.Add(time.Minute), 20), fault("first", last, 9))
	report, err := Build(Options{CLITelemetryPath: active, Apps: []string{"shop"}, Since: base.Add(time.Second), Until: last.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	cli := report.CLI
	if report.Sources.CLIInvalid != 1 || len(cli.RuntimeFaults) != 1 || cli.RuntimeFaults[0].Count != 35 || len(cli.RuntimeIssues) != 4 {
		t.Fatalf("lost or duplicated observations: invalid=%d counts=%+v issues=%+v", report.Sources.CLIInvalid, cli.RuntimeFaults, cli.RuntimeIssues)
	}
	lead := cli.RuntimeIssues[0]
	if lead.Count != 29 || !lead.FirstAt.Equal(base) || !lead.LastAt.Equal(last) || !lead.RecoveredAt.Equal(recovery.At) {
		t.Fatalf("episode: %+v", lead)
	}
	for _, issue := range cli.RuntimeIssues[1:] {
		if !issue.RecoveredAt.IsZero() {
			t.Fatalf("unrelated recovery %+v", issue)
		}
	}
}

func TestFailedCommandsRankOnlyDistinctTimedCompletions(t *testing.T) {
	now := time.Now().UTC()
	active := filepath.Join(t.TempDir(), "telemetry.jsonl")
	run := cliRecord{At: now, Command: "check", ExitCode: 1, DiagnosticCode: "SCN1234", DurationMS: 240, InvocationID: "one"}
	again, other, uptime, startup, pass := run, run, run, run, run
	again.InvocationID = "two"
	other.InvocationID, other.Command, other.DurationMS = "three", "build", 400
	uptime.InvocationID, uptime.Command, uptime.Mode, uptime.DurationMS = "daemon", "up", "long_running", 9000
	startup.Measurement, startup.DurationMS = "startup", 12000
	pass.InvocationID, pass.ExitCode = "pass", 0
	writeLines(t, active, run, run, again, other, uptime, startup, pass)
	report, err := Build(Options{CLITelemetryPath: active, Until: now})
	if err != nil {
		t.Fatal(err)
	}
	failures := report.CLI.FailedCommands
	if len(failures) != 2 || failures[0].Command != "check" || failures[0].Cause != "SCN1234" || failures[0].Count != 2 || failures[0].DurationMS != 480 || failures[1].DurationMS != 400 {
		t.Fatalf("failed commands: %+v", failures)
	}
}
