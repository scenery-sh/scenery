package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildDeployFlagValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args []string
		want string
	}{
		{args: []string{"--compose", "--k8s"}, want: "--compose cannot be combined with --k8s"},
		{args: []string{"--compose", "--oci", "app:1"}, want: "--compose cannot be combined with --oci"},
		{args: []string{"--k8s", "--desktop"}, want: "--k8s cannot be combined with --desktop"},
		{args: []string{"--k8s", "--platform", "linux/amd64"}, want: "--k8s cannot be combined with --platform"},
		{args: []string{"--compose", "--development"}, want: "--compose cannot be combined with --development"},
		{args: []string{"--compose", "--target", "linux"}, want: "--compose cannot be combined with --target"},
		{args: []string{"--compose", "--image", "App:1"}, want: "--image \"App:1\" is not an image reference"},
		{args: []string{"--compose", "--image", "app@sha256:abc"}, want: "is not an image reference"},
		{args: []string{"--compose", "--image", "app:1@sha256:" + strings.Repeat("A", 64)}, want: "is not an image reference"},
		{args: []string{"--k8s", "--namespace", "Prod_1"}, want: "is not a Kubernetes DNS label"},
		{args: []string{"--compose", "--namespace", "prod"}, want: "--namespace requires --k8s"},
		{args: []string{"--k8s", "--replicas", "0"}, want: "--replicas must be at least 1"},
		{args: []string{"--split-roles"}, want: "--split-roles requires --compose or --k8s"},
		{args: []string{"--image", "app:1"}, want: "--image requires --compose or --k8s"},
		{args: []string{"--replicas", "2"}, want: "--replicas requires --compose or --k8s"},
	}
	for _, test := range tests {
		err := buildCommand(io.Discard, test.args)
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") || !strings.Contains(err.Error(), test.want) {
			t.Errorf("buildCommand(%q) error = %v, want invalid_request containing %q", test.args, err, test.want)
		}
	}
}

// runBuildDeploy runs `scenery build` with -o json and returns the decoded
// result after validating it against the checked schema.
func runBuildDeploy(t *testing.T, args ...string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := buildCommand(&out, append(args, "-o", "json")); err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := decodeCLIJSON(out.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	schema := filepath.Join(repoRootForTest(t), "docs", "schemas", "scenery.build.result.schema.json")
	if diagnostics := validateHarnessJSONSchemaFile(schema, payload); len(diagnostics) != 0 {
		t.Fatalf("build result schema: %+v\n%s", diagnostics, out.Bytes())
	}
	return payload
}

func TestBuildDeployComposeWritesSchemaValidResult(t *testing.T) {
	t.Parallel()
	fixture := filepath.Join(repoRootForTest(t), "testdata", "apps", "basic")
	output := filepath.Join(t.TempDir(), "compose")
	payload := runBuildDeploy(t, "--app-root", fixture, "--compose", "--output", output)
	deploy, _ := payload["deploy"].(map[string]any)
	if payload["output_path"] != output || deploy["format"] != "compose" || deploy["image"] != "basicapp:latest" || deploy["replicas"] != float64(1) || deploy["split_roles"] != false {
		t.Fatalf("payload = %v", payload)
	}
	for _, name := range []string{".env.example", "config.snapshot.json", "docker-compose.yml"} {
		if _, err := os.Stat(filepath.Join(output, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBuildDeployK8sReplacesOnlyGeneratedOutput(t *testing.T) {
	t.Parallel()
	fixture := filepath.Join(repoRootForTest(t), "testdata", "apps", "ts-only")
	output := filepath.Join(t.TempDir(), "k8s")
	args := []string{"--app-root", fixture, "--k8s", "--split-roles", "--namespace", "prod", "--replicas", "3", "--output", output}
	payload := runBuildDeploy(t, args...)
	deploy, _ := payload["deploy"].(map[string]any)
	files, _ := deploy["files"].([]any)
	var names []string
	for _, file := range files {
		names = append(names, file.(string))
	}
	want := []string{"configmap.yaml", "deployment-ingress.yaml", "deployment-worker.yaml", "kustomization.yaml", "secret.example.yaml", "service.yaml"}
	if deploy["namespace"] != "prod" || deploy["replicas"] != float64(3) || deploy["split_roles"] != true || !slices.Equal(names, want) {
		t.Fatalf("deploy = %v", deploy)
	}
	first, err := os.ReadFile(filepath.Join(output, "deployment-worker.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// A rerun replaces the previous generation, even of another shape.
	runBuildDeploy(t, "--app-root", fixture, "--k8s", "--output", output)
	runBuildDeploy(t, args...)
	second, err := os.ReadFile(filepath.Join(output, "deployment-worker.yaml"))
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("rerun changed the worker deployment: %v", err)
	}
	if _, err := os.Stat(filepath.Join(output, "deployment.yaml")); !os.IsNotExist(err) {
		t.Fatalf("previous generation survived the rerun: %v", err)
	}
	// An unknown file, even next to a generated output, is never deleted.
	if err := os.WriteFile(filepath.Join(output, "secret.yaml"), []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = buildCommand(io.Discard, args)
	if err == nil || cliExitCode(err) != 3 || !strings.Contains(err.Error(), "contains secret.yaml") {
		t.Fatalf("unknown file error = %v (exit %d)", err, cliExitCode(err))
	}
	if data, _ := os.ReadFile(filepath.Join(output, "secret.yaml")); string(data) != "live" {
		t.Fatalf("unknown file was modified: %q", data)
	}
	// A directory Scenery did not generate is never replaced.
	foreign := filepath.Join(t.TempDir(), "manifests")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "kustomization.yaml"), []byte("resources: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = buildCommand(io.Discard, []string{"--app-root", fixture, "--k8s", "--output", foreign})
	if err == nil || cliExitCode(err) != 3 || !strings.Contains(err.Error(), "is not a generated `scenery build --k8s` directory") {
		t.Fatalf("foreign output error = %v (exit %d)", err, cliExitCode(err))
	}
	if data, _ := os.ReadFile(filepath.Join(foreign, "kustomization.yaml")); string(data) != "resources: []\n" {
		t.Fatalf("foreign kustomization was modified: %q", data)
	}
}

func TestBuildDeployComposeRerunKeepsOperatorEnv(t *testing.T) {
	t.Parallel()
	fixture := filepath.Join(repoRootForTest(t), "testdata", "apps", "basic")
	output := filepath.Join(t.TempDir(), "compose")
	args := []string{"--app-root", fixture, "--compose", "--image", "registry.example.com/team/app:1.4.0@sha256:" + strings.Repeat("a", 64), "--output", output}
	runBuildDeploy(t, args...)
	env := filepath.Join(output, ".env")
	if err := os.WriteFile(env, []byte("POSTGRES_PASSWORD=live\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(env, 0o640); err != nil {
		t.Fatal(err)
	}
	payload := runBuildDeploy(t, "--app-root", fixture, "--compose", "--image", "registry.example.com/team/app@sha256:"+strings.Repeat("b", 64), "--output", output)
	if deploy, _ := payload["deploy"].(map[string]any); deploy["image"] != "registry.example.com/team/app@sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("payload = %v", payload)
	}
	stat, err := os.Lstat(env)
	if data, _ := os.ReadFile(env); err != nil || string(data) != "POSTGRES_PASSWORD=live\n" || stat.Mode().Perm() != 0o640 {
		t.Fatalf(".env after rerun = %q, %v, %v", data, stat, err)
	}
	// A symlink or subdirectory fails closed without touching the output.
	for name, create := range map[string]func(string) error{
		"link":   func(path string) error { return os.Symlink(env, path) },
		"nested": func(path string) error { return os.Mkdir(path, 0o755) },
	} {
		path := filepath.Join(output, name)
		if err := create(path); err != nil {
			t.Fatal(err)
		}
		err := buildCommand(io.Discard, args)
		if err == nil || cliExitCode(err) != 3 || !strings.Contains(err.Error(), "contains "+name) {
			t.Fatalf("%s error = %v (exit %d)", name, err, cliExitCode(err))
		}
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s was removed: %v", name, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if data, _ := os.ReadFile(env); string(data) != "POSTGRES_PASSWORD=live\n" {
		t.Fatalf(".env was modified: %q", data)
	}
}
