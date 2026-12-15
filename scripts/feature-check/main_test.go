package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"scenery.sh/internal/graph"
	"scenery.sh/internal/machine"
	"scenery.sh/internal/spec"

	"scenery.sh/internal/harnessreport"
)

func TestCombinedSelectionAndEvidence(t *testing.T) {
	t.Parallel()
	if selectedMode([]harnessreport.ChangedFile{{Path: "docs/agent-guide.md"}}, false) != "quick" || selectedMode([]harnessreport.ChangedFile{{Path: "internal/feature/model.go"}}, false) != "default" {
		t.Fatal("combined candidate classification lost")
	}
	if selectedMode([]harnessreport.ChangedFile{{Path: "internal/feature/model.go"}}, true) != "quick" {
		t.Fatal("development must retain focused feedback")
	}
	plan := []string{"go test ./...", "go vet ./..."}
	run := &harnessreport.ValidationRun{ID: "one", InputsStable: true, InputRevision: "a", FinalInputRevision: "a"}
	full := fullContext{Run: run, Commands: plan}
	summary := contextSummary{Run: run, Checks: []harnessreport.AgentCheck{
		{Command: plan[0], Status: "covered", EvidenceStep: "go tests"},
		{Command: plan[1], Status: "remaining"},
	}}
	commands, err := remainingCommands(summary, full)
	if err != nil || !reflect.DeepEqual(commands, plan[1:]) {
		t.Fatalf("remaining checks: %v %v", commands, err)
	}
	for _, invalid := range [][]harnessreport.AgentCheck{
		nil, summary.Checks[:1],
		{summary.Checks[0], {Command: "other", Status: "remaining"}},
		{summary.Checks[0], {Command: plan[1], Status: "covered"}},
		{summary.Checks[0], {Command: plan[1], Status: "unknown"}},
		{summary.Checks[0], {Command: plan[1], Status: "conditional"}},
	} {
		if _, err := remainingCommands(contextSummary{Run: run, Checks: invalid}, full); err == nil {
			t.Fatalf("accepted invalid or incomplete checks: %+v", invalid)
		}
	}
	other := *run
	other.ID = "two"
	full.Run = &other
	if _, err := remainingCommands(summary, full); err == nil {
		t.Fatal("accepted plan from a different run")
	}
	full.Run = run
	run.FinalInputRevision = "b"
	if _, err := remainingCommands(summary, full); err == nil {
		t.Fatal("accepted changed inputs")
	}
	if _, err := commandArgs("echo x; touch y"); err == nil {
		t.Fatal("shell syntax accepted")
	}
}

func TestVerifierResultUsesCurrentEnvelopeAndSummary(t *testing.T) {
	t.Parallel()
	report := harnessreport.SelfSummaryResponse{PayloadIdentity: machine.NewPayloadIdentity("scenery.harness.self.summary"), OK: true, Run: &harnessreport.ValidationRun{ID: "run", ArchivePath: ".scenery/harness/runs/run"}}
	envelope := machine.NewEnvelope[graph.Diagnostic](string(spec.CurrentRevision()), machine.Producer{Version: "dev", Toolchain: machine.Toolchain{GoVersion: "go1.27.0"}}, true, report, nil)
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeVerifierSummary(encoded)
	if err != nil || decoded.Run == nil || decoded.Run.ID != "run" {
		t.Fatalf("current verifier result: %+v %v", decoded, err)
	}
	report.OK = false
	envelope = machine.NewEnvelope[graph.Diagnostic](string(spec.CurrentRevision()), machine.Producer{Version: "dev", Toolchain: machine.Toolchain{GoVersion: "go1.27.0"}}, false, report, nil)
	encoded, err = json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = decodeVerifierSummary(encoded)
	if err != nil || decoded.OK || decoded.Run == nil || decoded.Run.ArchivePath != ".scenery/harness/runs/run" {
		t.Fatalf("failed verifier lost its immutable evidence: %+v %v", decoded, err)
	}
	envelope.SpecRevision = "sha256:wrong"
	encoded, _ = json.Marshal(envelope)
	if _, err := decodeVerifierSummary(encoded); err == nil {
		t.Fatal("mismatched producer specification accepted")
	}
}
