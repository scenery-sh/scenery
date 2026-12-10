package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/generate"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/rustbuild"
	"scenery.sh/internal/scn"
)

const newAppKind = "scenery.new.result"

type newAppOptions struct {
	name, dir, runtime, frontend string
	db, auth, json               bool
}

type newAppResult struct {
	cliPayloadIdentity
	App            string             `json:"app"`
	Dir            string             `json:"dir"`
	Runtime        string             `json:"runtime"`
	Frontend       string             `json:"frontend"`
	DB             bool               `json:"db"`
	Auth           bool               `json:"auth"`
	CreatedFiles   []string           `json:"created_files"`
	GeneratedRoots []string           `json:"generated_roots"`
	CheckOK        bool               `json:"check_ok"`
	Diagnostics    []graph.Diagnostic `json:"diagnostics"`
	Next           []string           `json:"next"`
}

func parseNewArgs(args []string) (newAppOptions, error) {
	opts := newAppOptions{runtime: "go", frontend: "none"}
	flags := newCLIFlagSet("new")
	flags.StringVar(&opts.dir, "dir", "", "")
	flags.StringVar(&opts.runtime, "runtime", opts.runtime, "")
	flags.StringVar(&opts.frontend, "frontend", opts.frontend, "")
	flags.BoolVar(&opts.db, "db", false, "")
	flags.BoolVar(&opts.auth, "auth", false, "")
	registerJSONOutput(flags, &opts.json)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return opts, err
	}
	if len(positionals) != 1 || !scn.IdentifierPattern.MatchString(positionals[0]) {
		return opts, usageErrorf("new requires one .scn application identifier (lowercase letters, digits, and underscores)")
	}
	opts.name = positionals[0]
	if !slices.Contains(scaffoldRuntimes, opts.runtime) {
		return opts, usageErrorf("--runtime must be go, rust, ts, js, or python")
	}
	if opts.frontend != "none" && opts.frontend != "vite" {
		return opts, usageErrorf("--frontend must be none or vite")
	}
	if cliFlagSet(flags, "dir") && opts.dir == "" {
		return opts, usageErrorf("--dir must not be empty")
	}
	return opts, validateScaffoldName("application", opts.name, opts.runtime)
}

// runNew scaffolds a complete application into an empty directory, pins its
// builtin providers, generates contracts, and checks it without network access.
// Any failure removes everything the command wrote.
func runNew(ctx context.Context, out io.Writer, args []string) error {
	opts, err := parseNewArgs(args)
	if err != nil {
		return err
	}
	target := firstNonEmpty(opts.dir, opts.name)
	root, rollback, err := prepareNewTarget(target)
	if err != nil {
		return err
	}
	result, err := scaffoldNewApp(ctx, root, opts)
	if err != nil {
		rollback()
	}
	if result == nil {
		return classifyNewTargetError(target, err)
	}
	if opts.json {
		if encodeErr := json.NewEncoder(out).Encode(newCLIEnvelope(result.CheckOK, result, result.Diagnostics)); encodeErr != nil {
			return encodeErr
		}
	} else {
		writeNewHuman(out, result, err)
	}
	if err != nil {
		return &silentCLIError{err: err, code: 3}
	}
	return nil
}

// scaffoldNewApp writes the application into root and verifies it.
func scaffoldNewApp(ctx context.Context, root string, opts newAppOptions) (*newAppResult, error) {
	frameworkVersion := runningFrameworkVersion()
	module, created, err := writeNewAppWithVersion(root, opts, frameworkVersion)
	if err != nil {
		return nil, err
	}
	result := &newAppResult{
		cliPayloadIdentity: newCLIPayloadIdentity(newAppKind), App: opts.name, Dir: root,
		Runtime: opts.runtime, Frontend: opts.frontend, DB: opts.db, Auth: opts.auth,
		CreatedFiles: created, GeneratedRoots: []string{}, Diagnostics: []graph.Diagnostic{},
		Next: newAppNextSteps(root, opts, module, frameworkVersion),
	}
	roots, diagnostics, err := verifyNewApp(ctx, root)
	result.Diagnostics = append(result.Diagnostics, diagnostics...)
	if err != nil {
		if len(result.Diagnostics) == 0 {
			result.Diagnostics = []graph.Diagnostic{{Code: "SCN8003", Severity: "error", Message: err.Error()}}
		}
		return result, err
	}
	result.GeneratedRoots = roots
	result.CheckOK = true
	return result, nil
}

// writeNewApp writes the authored files and pins every referenced builtin
// provider in app.lock.scn from this binary's descriptors. It returns the
// starter module name and the sorted created paths.
func writeNewApp(root string, opts newAppOptions) (string, []string, error) {
	return writeNewAppWithVersion(root, opts, runningFrameworkVersion())
}

func writeNewAppWithVersion(root string, opts newAppOptions, frameworkVersion string) (string, []string, error) {
	plan := planNewApp(opts, frameworkVersion)
	created := []string{}
	for _, file := range plan.files {
		path := filepath.Join(root, filepath.FromSlash(file.path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", nil, err
		}
		if err := os.WriteFile(path, []byte(file.content), 0o644); err != nil {
			return "", nil, err
		}
		created = append(created, file.path)
	}
	lock, err := compiler.PlanBuiltinProviderLocks(root)
	if err != nil {
		return "", nil, err
	}
	if !bytes.Equal(lock.Before, lock.After) {
		if err := os.WriteFile(filepath.Join(root, scn.AppLockFilename), lock.After, 0o644); err != nil {
			return "", nil, err
		}
		created = append(created, scn.AppLockFilename)
	}
	slices.Sort(created)
	return plan.module, created, nil
}

// verifyNewApp compiles the scaffold and generates its contracts. It never runs
// native toolchains or resolves the Go framework module, so it works offline
// for every runtime; `scenery check` validates native implementations later.
func verifyNewApp(ctx context.Context, root string) ([]string, []graph.Diagnostic, error) {
	compilation, err := compiler.CompileContext(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	if !compilation.Valid() {
		return nil, compilation.Diagnostics, errors.New("scaffolded application did not compile")
	}
	if _, err := generate.GenerateSnapshotWithContext(ctx, compilation, "", false); err != nil {
		return nil, compilation.Diagnostics, err
	}
	roots, err := compiler.ManagedGeneratedRoots(compilation)
	if err != nil {
		return nil, compilation.Diagnostics, err
	}
	return slices.Sorted(slices.Values(roots)), compilation.Diagnostics, nil
}

// prepareNewTarget creates the target directory, or accepts an existing empty
// one, and returns a rollback that removes everything created afterwards.
func prepareNewTarget(dir string) (string, func(), error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(root)
	switch {
	case err == nil:
		if !info.IsDir() {
			return "", nil, preconditionErrorf("target %q exists and is not a directory", dir)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return "", nil, classifyNewTargetError(dir, err)
		}
		if len(entries) > 0 {
			return "", nil, preconditionErrorf("target directory %q is not empty", dir)
		}
		if root, err = filepath.EvalSymlinks(root); err != nil {
			return "", nil, classifyNewTargetError(dir, err)
		}
		return root, func() {
			entries, _ := os.ReadDir(root)
			for _, entry := range entries {
				_ = os.RemoveAll(filepath.Join(root, entry.Name()))
			}
		}, nil
	case errors.Is(err, os.ErrNotExist):
		// Remove the outermost directory this command creates on rollback.
		top := root
		for parent := filepath.Dir(top); parent != top; parent = filepath.Dir(top) {
			if _, statErr := os.Lstat(parent); !errors.Is(statErr, os.ErrNotExist) {
				break
			}
			top = parent
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			return "", nil, classifyNewTargetError(dir, err)
		}
		rollback := func() { _ = os.RemoveAll(top) }
		if root, err = filepath.EvalSymlinks(root); err != nil {
			rollback()
			return "", nil, classifyNewTargetError(dir, err)
		}
		return root, rollback, nil
	default:
		return "", nil, classifyNewTargetError(dir, err)
	}
}

func classifyNewTargetError(dir string, err error) error {
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("permission_denied: cannot prepare target %q: %w", dir, err)
	}
	if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, os.ErrExist) || errors.Is(err, syscall.ELOOP) {
		return preconditionErrorf("cannot prepare target %q: %v", dir, err)
	}
	return err
}

func newAppNextSteps(root string, opts newAppOptions, module, frameworkVersion string) []string {
	next := []string{}
	if wd, err := os.Getwd(); err == nil {
		if relative, err := filepath.Rel(wd, root); err == nil && relative != "." {
			if !filepath.IsLocal(relative) {
				relative = root
			}
			next = append(next, "cd "+relative)
		}
	}
	switch opts.runtime {
	case "go":
		if newAppFrameworkModuleVersion(frameworkVersion) == "v0.0.0" {
			next = append(next, "scenery framework use --source <scenery-checkout>", "go mod tidy")
		} else {
			// framework_version already selects this prebuilt executable.
			next = append(next, "go mod tidy")
		}
	case "rust":
		next = append(next, "cargo +"+rustbuild.HostToolchain+" generate-lockfile")
	}
	if opts.frontend == "vite" {
		next = append(next, "bun install --cwd web")
	}
	return append(next, "scenery check", "scenery up", "scenery call 'GET /api/"+module+"/ping' -o json", "scenery test")
}

func writeNewHuman(out io.Writer, result *newAppResult, err error) {
	if err != nil {
		_, _ = fmt.Fprintf(out, "Could not create %s (%s); removed the partial scaffold.\n", result.App, result.Runtime)
		for _, diagnostic := range result.Diagnostics {
			_, _ = fmt.Fprintf(out, "%s: %s\n", diagnostic.Code, diagnostic.Message)
		}
		return
	}
	_, _ = fmt.Fprintf(out, "Created %s (%s) in %s, check passed.\n\nNext:\n", result.App, result.Runtime, result.Dir)
	for _, step := range result.Next {
		_, _ = fmt.Fprintf(out, "  %s\n", step)
	}
}
