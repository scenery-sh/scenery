package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"scenery.sh/internal/app"
	"scenery.sh/internal/appconfig"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/deploygen"
)

// deployRequest is one validated `scenery build --compose|--k8s` invocation.
type deployRequest struct {
	options deploygen.Options
	output  string
}

// k8sNamespacePattern is a Kubernetes DNS label.
var k8sNamespacePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// deployImagePattern is an OCI image reference that may also pin a digest,
// as manifests usually reference pushed images by digest.
var deployImagePattern = regexp.MustCompile(strings.TrimSuffix(ociImagePattern.String(), "$") + `(?:@sha256:[a-f0-9]{64})?$`)

// deployImageMaxLength allows a 255-byte reference plus an @sha256 digest.
const deployImageMaxLength = 255 + len("@sha256:") + 64

// deployOnlyFlags configure manifest generation and need --compose or --k8s.
var deployOnlyFlags = []string{"image", "namespace", "replicas", "split-roles"}

// parseDeployRequest validates the manifest flags. It returns nil when
// neither --compose nor --k8s is set.
func parseDeployRequest(flags *flag.FlagSet, compose, k8s bool, image, namespace string, replicas int, splitRoles bool, output string) (*deployRequest, error) {
	if !compose && !k8s {
		for _, name := range deployOnlyFlags {
			if cliFlagSet(flags, name) {
				return nil, fmt.Errorf("--%s requires --compose or --k8s", name)
			}
		}
		return nil, nil
	}
	format := deploygen.FormatCompose
	if k8s {
		format = deploygen.FormatK8s
	}
	if compose && k8s {
		return nil, fmt.Errorf("--compose cannot be combined with --k8s")
	}
	for _, name := range []string{"oci", "desktop", "development", "target", "env", "platform", "oci-context"} {
		if cliFlagSet(flags, name) {
			return nil, fmt.Errorf("--%s cannot be combined with --%s", format, name)
		}
	}
	if cliFlagSet(flags, "image") && (len(image) > deployImageMaxLength || !deployImagePattern.MatchString(image)) {
		return nil, fmt.Errorf("--image %q is not an image reference such as registry.example.com/team/app:1.0", image)
	}
	if cliFlagSet(flags, "namespace") {
		if !k8s {
			return nil, fmt.Errorf("--namespace requires --k8s")
		}
		if !k8sNamespacePattern.MatchString(namespace) {
			return nil, fmt.Errorf("--namespace %q is not a Kubernetes DNS label", namespace)
		}
	}
	if replicas < 1 {
		return nil, fmt.Errorf("--replicas must be at least 1")
	}
	if cliFlagSet(flags, "output") && output == "" {
		return nil, fmt.Errorf("--output requires a directory")
	}
	return &deployRequest{output: output, options: deploygen.Options{Format: format, Image: image, Namespace: namespace,
		Replicas: replicas, SplitRoles: splitRoles, PostgresImage: postgresServerImage}}, nil
}

// buildDeployCommand renders the deployment manifests of a compiled
// application into the output directory. It needs no Docker or toolchain.
func buildDeployCommand(out io.Writer, compiled *compiler.Result, appRoot string, cfg app.Config, request deployRequest, jsonOutput bool) error {
	options := configFrameworkOptions(cfg)
	options.SQL = len(compiled.SQLRequirements) > 0
	catalog, err := appconfig.BuildCatalog(compiled.Manifest, options)
	if err != nil {
		return preconditionErrorf("build configuration catalog: %v", err)
	}
	plan, err := deploygen.NewPlan(compiled, cfg, catalog, request.options)
	if err != nil {
		return &codedCLIError{err: err, code: 2}
	}
	files, err := deploygen.Render(plan)
	if err != nil {
		return err
	}
	output := request.output
	if output == "" {
		output = filepath.Join(appRoot, "dist", "deploy", plan.Format)
	}
	if output, err = filepath.Abs(output); err != nil {
		return err
	}
	if err := publishDeployFiles(output, plan.Format, files); err != nil {
		return err
	}
	if jsonOutput {
		paths := make([]string, len(files))
		for i, file := range files {
			paths[i] = file.Path
		}
		deploy := map[string]any{"format": plan.Format, "image": plan.Image, "replicas": plan.Replicas, "split_roles": plan.SplitRoles, "files": paths}
		if plan.Namespace != "" {
			deploy["namespace"] = plan.Namespace
		}
		return writeCLIJSON(out, withCLIPayloadIdentity("scenery.build.result", map[string]any{"output_path": output, "deploy": deploy}))
	}
	_, err = fmt.Fprintln(out, output)
	return err
}

// publishDeployFiles writes the files into a sibling staging directory and
// swaps it into place. An existing destination is replaced only when it is
// empty or holds nothing but a previous generation of the same format;
// anything else fails closed so unrelated files are never clobbered. The
// operator's Compose interpolation file survives the swap.
func publishDeployFiles(destination, format string, files []deploygen.File) error {
	exists, err := deployDestinationReplaceable(destination, format)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(destination), "."+filepath.Base(destination)+".staging-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := os.Chmod(staging, 0o755); err != nil {
		return err
	}
	for _, file := range files {
		if err := os.WriteFile(filepath.Join(staging, file.Path), file.Data, 0o644); err != nil {
			return err
		}
	}
	if !exists {
		return os.Rename(staging, destination)
	}
	if format == deploygen.FormatCompose {
		if err := preserveOperatorFile(destination, staging, deploygen.OperatorEnvFile); err != nil {
			return err
		}
	}
	retired := staging + ".retired"
	if err := os.Rename(destination, retired); err != nil {
		return err
	}
	if err := os.Rename(staging, destination); err != nil {
		return errors.Join(err, os.Rename(retired, destination))
	}
	return os.RemoveAll(retired)
}

// preserveOperatorFile copies a regular file, with its permissions, from the
// previous generation into the staging directory when it exists.
func preserveOperatorFile(previous, staging, name string) error {
	source := filepath.Join(previous, name)
	stat, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	target := filepath.Join(staging, name)
	if err := os.WriteFile(target, data, stat.Mode().Perm()); err != nil {
		return err
	}
	// WriteFile applies the umask; restore the operator's exact mode.
	return os.Chmod(target, stat.Mode().Perm())
}

// deployDestinationReplaceable reports whether destination exists and
// refuses any existing directory that holds anything other than regular
// files of a previous generation of the format (plus the operator's Compose
// interpolation file) with the generated entry file.
func deployDestinationReplaceable(destination, format string) (bool, error) {
	info, err := os.Lstat(destination)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, preconditionErrorf("deployment output %s exists and is not a directory", destination)
	}
	entries, err := os.ReadDir(destination)
	if err != nil {
		return false, err
	}
	if len(entries) == 0 {
		return true, nil
	}
	known := deploygen.GeneratedFiles(format)
	if format == deploygen.FormatCompose {
		known = append(known, deploygen.OperatorEnvFile)
	}
	foreign := func(reason string) error {
		return preconditionErrorf("deployment output %s %s, so it is not a generated `scenery build --%s` directory; choose another --output", destination, reason, format)
	}
	for _, entry := range entries {
		stat, err := os.Lstat(filepath.Join(destination, entry.Name()))
		if err != nil {
			return false, err
		}
		if !slices.Contains(known, entry.Name()) || !stat.Mode().IsRegular() {
			return false, foreign(fmt.Sprintf("contains %s", entry.Name()))
		}
	}
	data, err := os.ReadFile(filepath.Join(destination, deploygen.EntryFile(format)))
	if err != nil || !strings.HasPrefix(string(data), deploygen.Marker(format)) {
		return false, foreign("lacks the generated " + deploygen.EntryFile(format))
	}
	return true, nil
}
