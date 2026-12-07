package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestHelpJSONKeepsFullManifestAndSelectsNestedCommands(t *testing.T) {
	output := captureStdout(t, func() error {
		return helpCommand([]string{"-o=json"})
	})
	var manifest helpManifest
	if err := decodeCLIJSON([]byte(output), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Commands) != len(helpCommands) {
		t.Fatalf("commands = %d, want %d", len(manifest.Commands), len(helpCommands))
	}

	output = captureStdout(t, func() error {
		return helpCommand([]string{"inspect", "harness", "timing", "-o", "json"})
	})
	if err := decodeCLIJSON([]byte(output), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Commands) != 1 || manifest.Commands[0].Command != "inspect harness" {
		t.Fatalf("nested scoped commands = %#v", manifest.Commands)
	}
	if _, ok := findHelpCommand([]string{"build", "unknown"}); ok {
		t.Fatal("build accepted an unknown help subtopic")
	}
}

func TestUnknownScopedHelpIsAnInvalidRequestEnvelope(t *testing.T) {
	t.Parallel()

	err := helpCommand([]string{"build", "unknown", "-o", "json"})
	if err == nil || cliExitCode(err) != 2 {
		t.Fatalf("help error = %v, exit = %d", err, cliExitCode(err))
	}
	var output strings.Builder
	rendered := renderMachineError(&output, []string{"help", "build", "unknown", "-o", "json"}, err)
	if rendered == nil || cliExitCode(rendered) != 2 {
		t.Fatalf("rendered error = %v, exit = %d", rendered, cliExitCode(rendered))
	}
	var envelope struct {
		OK          bool `json:"ok"`
		Diagnostics []struct {
			Code string `json:"code"`
		} `json:"diagnostics"`
	}
	if decodeErr := json.Unmarshal([]byte(output.String()), &envelope); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if envelope.OK || len(envelope.Diagnostics) != 1 || envelope.Diagnostics[0].Code != "SCN8001" {
		t.Fatalf("error envelope = %#v", envelope)
	}
}

func TestBuildRequiredFlagCombinationsAreEnforced(t *testing.T) {
	t.Parallel()

	tests := []struct {
		args []string
		want string
	}{
		{args: []string{"--env", "production"}, want: "--env is only supported with --desktop"},
		{args: []string{"--desktop", "--output", "dist"}, want: "--desktop cannot be combined with --output"},
		{args: []string{"--platform", "linux/arm64"}, want: "--platform requires --oci"},
		{args: []string{"--oci-context", "image"}, want: "--oci-context requires --oci"},
		{args: []string{"--oci", "app:1", "--output", "dist"}, want: "--oci cannot be combined with --output"},
		{args: []string{"--oci", "app:1", "--desktop"}, want: "--oci cannot be combined with --desktop"},
		{args: []string{"--oci", "app:1", "--development"}, want: "--oci cannot be combined with --development"},
		{args: []string{"--oci", "App:1"}, want: "is not an image reference"},
		{args: []string{"--oci", "app:1", "--platform", "linux/s390x"}, want: "use linux/amd64 or linux/arm64"},
		{args: []string{"--oci", "app:1", "--platform", "darwin/arm64"}, want: "use linux/amd64 or linux/arm64"},
		{args: []string{"--oci", "app:1", "--oci-context="}, want: "--oci-context requires a directory"},
	}
	for _, test := range tests {
		err := buildCommand(io.Discard, test.args)
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") || !strings.Contains(err.Error(), test.want) {
			t.Errorf("buildCommand(%#v) error = %v, want invalid_request containing %q", test.args, err, test.want)
		}
	}
}
