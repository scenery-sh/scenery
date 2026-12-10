package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/atomicfile"
	"scenery.sh/internal/build"
	"scenery.sh/internal/envpolicy"
)

type frameworkOptions struct {
	Command string
	AppRoot string
	Source  string
	Output  string
	Check   bool
	Runtime bool
	JSON    bool
}

type frameworkResult struct {
	cliPayloadIdentity
	OK               bool   `json:"ok"`
	AppRoot          string `json:"app_root"`
	Mode             string `json:"mode"`
	FrameworkVersion string `json:"framework_version"`
	SourceRoot       string `json:"source_root,omitempty"`
	SourceOrigin     string `json:"source_origin,omitempty"`
	SourceDigest     string `json:"source_digest,omitempty"`
	SourceRevision   string `json:"source_revision,omitempty"`
	Executable       string `json:"executable"`
	ExecutableDigest string `json:"executable_digest"`
	SelectionPath    string `json:"selection_path"`
	ModuleChanged    bool   `json:"module_changed"`
	NextCommand      string `json:"next_command"`
}

func frameworkCommand(args []string) error {
	return runFrameworkCommand(context.Background(), os.Stdout, args)
}

func parseFrameworkArgs(args []string) (frameworkOptions, error) {
	opts := frameworkOptions{}
	flags := newCLIFlagSet("framework")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Source, "source", "", "")
	flags.StringVar(&opts.Output, "output", "", "")
	flags.BoolVar(&opts.Check, "check", false, "")
	flags.BoolVar(&opts.Runtime, "runtime", false, "")
	registerJSONOutput(flags, &opts.JSON)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return opts, err
	}
	if len(positionals) == 0 {
		return opts, usageErrorf("usage: scenery framework use|link|unlink|inspect|wrapper [<checkout>] [--source <checkout>] [--runtime] [--output <path>] [--check] [--app-root <path>] [-o json]")
	}
	opts.Command = positionals[0]
	switch opts.Command {
	case "use", "inspect", "unlink", "wrapper":
		if len(positionals) != 1 {
			return opts, usageErrorf("usage: scenery framework use|link|unlink|inspect|wrapper [<checkout>] [--source <checkout>] [--runtime] [--output <path>] [--check] [--app-root <path>] [-o json]")
		}
	case "link":
		if len(positionals) != 2 || strings.TrimSpace(positionals[1]) == "" {
			return opts, usageErrorf("usage: scenery framework link <checkout> [--app-root <path>] [-o json]")
		}
		if opts.Source != "" {
			return opts, usageErrorf("--source belongs only to scenery framework use")
		}
		opts.Source = positionals[1]
	default:
		return opts, usageErrorf("unknown framework subcommand %q; expected use, link, unlink, inspect, or wrapper", opts.Command)
	}
	if opts.Command != "use" && opts.Command != "link" && opts.Source != "" {
		return opts, usageErrorf("--source belongs only to scenery framework use")
	}
	if opts.Command != "inspect" && opts.Runtime {
		return opts, usageErrorf("--runtime belongs only to scenery framework inspect")
	}
	if opts.Command != "wrapper" && (opts.Output != "" || opts.Check) {
		return opts, usageErrorf("--output and --check belong only to scenery framework wrapper")
	}
	return opts, nil
}

func runFrameworkCommand(ctx context.Context, stdout io.Writer, args []string) error {
	opts, err := parseFrameworkArgs(args)
	if err != nil {
		return err
	}
	// Framework selection and retained-runtime control must remain usable while
	// the desired app config is being edited, or while it uses a syntax that the
	// retained producer does not know yet. The marker identifies the canonical
	// root; candidate startup/build paths still perform the strict config decode.
	root, err := discoverFrameworkRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	if opts.Command == "wrapper" {
		return runFrameworkWrapper(stdout, root, opts)
	}
	if !opts.Runtime {
		pinned, pinErr := appcfg.ReadFrameworkVersion(root)
		if pinErr != nil {
			return &codedCLIError{err: pinErr, code: 3}
		}
		if pinned != "" {
			if opts.Command == "unlink" {
				if _, err := appcfg.RemoveFrameworkLink(root); err != nil {
					return &codedCLIError{err: err, code: 3}
				}
			}
			return reportPrebuiltFramework(ctx, stdout, opts, root, pinned)
		}
	}
	var selection build.FrameworkSelection
	changed := false
	switch opts.Command {
	case "use":
		selection, changed, err = useAppFramework(ctx, root, opts.Source, false)
		if err == nil && !build.OwnsFrameworkSelection(selection) {
			return delegateFrameworkCommand(ctx, stdout, selection.Executable, args)
		}
	case "link":
		var delegated bool
		selection, delegated, err = linkAppFramework(ctx, stdout, root, opts.Source, opts.JSON)
		if err != nil || delegated {
			if err != nil {
				return &codedCLIError{err: err, code: 3}
			}
			return nil
		}
	case "unlink":
		if _, err := appcfg.RemoveFrameworkLink(root); err != nil {
			return &codedCLIError{err: err, code: 3}
		}
		selection, changed, err = useAppFramework(ctx, root, "", false)
		if err == nil && !build.OwnsFrameworkSelection(selection) {
			return delegateFrameworkCommand(ctx, stdout, selection.Executable, frameworkUseDelegateArgs(root, opts.JSON))
		}
	case "inspect":
		if opts.Runtime {
			selection, err = build.ReadRuntimeFramework(root)
		} else {
			selection, err = build.ReadFrameworkSelection(root)
		}
	}
	if err == nil {
		if opts.Runtime {
			err = build.VerifyRuntimeFrameworkControl(selection)
		} else {
			err = build.VerifyFrameworkSelection(ctx, selection)
		}
	}
	if err != nil {
		return &codedCLIError{err: err, code: 3}
	}
	mode := "pinned"
	sourceOrigin := ""
	if selection.Version == "dev" {
		mode = "source"
	}
	if !opts.Runtime {
		if link, linked, linkErr := appcfg.ReadFrameworkLink(root); linkErr == nil && linked {
			mode = "linked"
			sourceOrigin = link.SourceOrigin
		}
	}
	if opts.Runtime {
		mode = "runtime"
		if selection.Source.Digest == "" {
			mode = "prebuilt"
		}
	}
	result := frameworkResult{
		cliPayloadIdentity: newCLIPayloadIdentity("scenery.framework"), OK: true, AppRoot: root, Mode: mode,
		FrameworkVersion: selection.Version, SourceRoot: selection.Source.Root, SourceOrigin: sourceOrigin,
		SourceDigest: selection.Source.Digest, SourceRevision: selection.SourceRevision,
		Executable: selection.Executable, ExecutableDigest: selection.ExecutableDigest,
		SelectionPath: build.FrameworkSelectionPath(root), ModuleChanged: changed,
		NextCommand: frameworkNextCommand(selection.Executable, "up", root),
	}
	if opts.Runtime {
		result.SelectionPath = build.RuntimeFrameworkPath(root)
		result.NextCommand = frameworkNextCommand(selection.Executable, "ps", root)
	}
	if opts.JSON {
		return writeCLIJSON(stdout, result)
	}
	if result.SourceOrigin != "" {
		_, err = fmt.Fprintf(stdout, "framework %s %s\norigin: %s\nsource: %s\nexecutable: %s\nnext: %s\n", mode, result.SourceDigest, result.SourceOrigin, result.SourceRoot, result.Executable, result.NextCommand)
		return err
	}
	_, err = fmt.Fprintf(stdout, "framework %s %s\nsource: %s\nexecutable: %s\nnext: %s\n", mode, result.SourceDigest, result.SourceRoot, result.Executable, result.NextCommand)
	return err
}

func delegateFrameworkCommand(ctx context.Context, stdout io.Writer, executable string, args []string) error {
	// B must publish and emit B's exact protocol. A must not decode,
	// restamp or wrap that output with its own specification identity.
	command := exec.CommandContext(ctx, executable, append([]string{"framework"}, args...)...)
	command.Env = append(envpolicy.Environ(), "SCENERY_TELEMETRY_SUPPRESS=1")
	command.Stdout, command.Stderr, command.Stdin = stdout, os.Stderr, os.Stdin
	if err := command.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return &silentCLIError{err: err, code: exit.ExitCode()}
		}
		return err
	}
	return nil
}

func frameworkUseDelegateArgs(root string, jsonOutput bool) []string {
	args := []string{"use", "--app-root", root}
	if jsonOutput {
		args = append(args, "-o", "json")
	}
	return args
}

func linkAppFramework(ctx context.Context, stdout io.Writer, root, origin string, jsonOutput bool) (build.FrameworkSelection, bool, error) {
	canonicalOrigin, err := appcfg.ValidateFrameworkLinkOrigin(origin)
	if err != nil {
		return build.FrameworkSelection{}, false, err
	}
	revision := frameworkSourceGitRevision(ctx, root, canonicalOrigin)
	selection, err := build.PrepareFramework(ctx, root, canonicalOrigin, "dev", revision)
	if err != nil {
		return build.FrameworkSelection{}, false, err
	}
	previousLink, hadPrevious, _ := appcfg.ReadFrameworkLink(root)
	restoreLink := func() {
		if hadPrevious {
			_, _ = appcfg.WriteFrameworkLink(root, previousLink.SourceOrigin)
			return
		}
		_, _ = appcfg.RemoveFrameworkLink(root)
	}
	if _, err := appcfg.WriteFrameworkLink(root, canonicalOrigin); err != nil {
		return build.FrameworkSelection{}, false, err
	}
	if !build.OwnsFrameworkSelection(selection) {
		if err := delegateFrameworkCommand(ctx, stdout, selection.Executable, frameworkUseDelegateArgs(root, jsonOutput)); err != nil {
			restoreLink()
			return build.FrameworkSelection{}, true, err
		}
		return selection, true, nil
	}
	if err := build.WriteFrameworkSelection(selection); err != nil {
		restoreLink()
		return build.FrameworkSelection{}, false, err
	}
	if _, err := appcfg.SyncLinkedGoModFile(root, selection.Source.Root); err != nil {
		return build.FrameworkSelection{}, false, err
	}
	_, _ = build.PruneFrameworkState(root)
	return selection, false, nil
}

func runningFrameworkVersion() string {
	return buildVersionResponse().Version
}

func frameworkNextCommand(executable, command, root string) string {
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	return quote(executable) + " " + command + " --app-root " + quote(root)
}

func reportPrebuiltFramework(ctx context.Context, stdout io.Writer, opts frameworkOptions, root, pinned string) error {
	if opts.Source != "" || opts.Command == "link" {
		return &codedCLIError{err: fmt.Errorf("framework_version selects a prebuilt executable; remove the pin to select a local source snapshot or link"), code: 3}
	}
	if opts.Command == "use" && pinned != runningFrameworkVersion() {
		release, err := build.EnsurePrebuiltRelease(ctx, pinned, build.PrebuiltReleaseOptions{})
		if err != nil {
			return &codedCLIError{err: err, code: 3}
		}
		result := frameworkResult{
			cliPayloadIdentity: newCLIPayloadIdentity("scenery.framework"), OK: true, AppRoot: root,
			Mode: "prebuilt", FrameworkVersion: pinned, Executable: release.Executable, ExecutableDigest: release.ExecutableDigest,
			SelectionPath: appcfg.ConfigPath(root), NextCommand: frameworkNextCommand(release.Executable, "up", root),
		}
		if opts.JSON {
			return writeCLIJSON(stdout, result)
		}
		_, err = fmt.Fprintf(stdout, "framework prebuilt %s\nexecutable: %s\nnext: %s\n", pinned, release.Executable, result.NextCommand)
		return err
	}
	if err := build.VerifyPrebuiltFramework(root, pinned, runningFrameworkVersion()); err != nil {
		return &codedCLIError{err: err, code: 3}
	}
	path, digest, err := build.CurrentFrameworkExecutable()
	if err != nil {
		return err
	}
	result := frameworkResult{
		cliPayloadIdentity: newCLIPayloadIdentity("scenery.framework"), OK: true, AppRoot: root,
		Mode: "prebuilt", FrameworkVersion: pinned, Executable: path, ExecutableDigest: digest,
		SelectionPath: appcfg.ConfigPath(root), NextCommand: frameworkNextCommand(path, "up", root),
	}
	if opts.JSON {
		return writeCLIJSON(stdout, result)
	}
	_, err = fmt.Fprintf(stdout, "framework prebuilt %s\nexecutable: %s\nnext: %s\n", pinned, path, result.NextCommand)
	return err
}

// useAppFramework prepares the framework the app selects. preserveModule
// refuses a selection that would rewrite go.mod: a running runtime preparing
// its handoff never edits authored files.
func useAppFramework(ctx context.Context, root, sourceOverride string, preserveModule bool) (build.FrameworkSelection, bool, error) {
	var selection build.FrameworkSelection
	modulePath := filepath.Join(root, "go.mod")
	moduleInfo, err := os.Lstat(modulePath)
	if err != nil {
		return selection, false, err
	}
	if !moduleInfo.Mode().IsRegular() {
		return selection, false, fmt.Errorf("application go.mod must be a regular non-symlink file")
	}
	before, err := os.ReadFile(modulePath)
	if err != nil {
		return selection, false, err
	}
	module, err := modfile.Parse("go.mod", before, nil)
	if err != nil {
		return selection, false, err
	}
	source, version := sourceOverride, "dev"
	local := sourceOverride != ""
	linked := false
	if sourceOverride == "" {
		if link, isLinked, linkErr := appcfg.ReadFrameworkLink(root); linkErr != nil {
			return selection, false, linkErr
		} else if isLinked {
			source, version, local, linked = link.SourceOrigin, "dev", true, true
		} else {
			source, version, err = build.ResolveFrameworkModule(ctx, root, true)
			if err != nil {
				return selection, false, err
			}
			for _, replacement := range module.Replace {
				if replacement.Old.Path == "scenery.sh" && replacement.New.Version == "" && (replacement.Old.Version == "" || replacement.Old.Version == version) {
					local = true
				}
			}
		}
	}
	revision := ""
	if local {
		version = "dev"
		revision = frameworkSourceGitRevision(ctx, root, source)
	}
	selection, err = build.PrepareFramework(ctx, root, source, version, revision)
	if err != nil {
		return selection, false, err
	}
	after := before
	if local && !linked {
		after, err = selectFrameworkSnapshotModule(before, root, selection.Source.Root)
		if err != nil {
			return selection, false, err
		}
	}
	if preserveModule && !bytes.Equal(before, after) {
		return selection, false, fmt.Errorf("the app's local scenery.sh replacement is not an app-local framework snapshot; run scenery framework use, then restart scenery up")
	}
	current, err := os.ReadFile(modulePath)
	if err != nil || !bytes.Equal(current, before) {
		return selection, false, fmt.Errorf("application go.mod changed while preparing the framework; retry without overwriting that edit")
	}
	if !build.OwnsFrameworkSelection(selection) {
		return selection, false, nil
	}
	// A torn selection is fail-closed: runtime verification compares the receipt,
	// authored module and actual source. No runtime is started by this command.
	if err := build.WriteFrameworkSelection(selection); err != nil {
		return selection, false, err
	}
	if linked {
		if _, err := appcfg.SyncLinkedGoModFile(root, selection.Source.Root); err != nil {
			return selection, false, err
		}
	}
	changed := !bytes.Equal(before, after)
	if changed {
		if err := atomicfile.Write(modulePath, after, moduleInfo.Mode().Perm(), atomicfile.Options{SyncFile: true, SyncDir: true}); err != nil {
			return selection, false, err
		}
	}
	_, _ = build.PruneFrameworkState(root)
	return selection, changed, nil
}

func frameworkSourceGitRevision(ctx context.Context, root, source string) string {
	// A private snapshot can sit inside the application's Git checkout.
	// Never report that enclosing application's HEAD as framework provenance.
	canonicalSource, _ := filepath.EvalSymlinks(source)
	canonicalSource, _ = filepath.Abs(canonicalSource)
	command := exec.CommandContext(ctx, "git", "-C", source, "rev-parse", "--show-toplevel")
	if output, err := command.Output(); err == nil && strings.TrimSpace(string(output)) == canonicalSource {
		command = exec.CommandContext(ctx, "git", "-C", source, "rev-parse", "HEAD")
		if output, err := command.Output(); err == nil {
			return strings.TrimSpace(string(output))
		}
	} else if retained, err := build.ReadFrameworkSelection(root); err == nil && retained.Source.Root == canonicalSource {
		return retained.SourceRevision
	}
	return ""
}

// applyLinkedFrameworkGoCommand injects -modfile=<.scenery/framework/go.mod>
// into Go commands targeting appRoot while a local Scenery checkout is linked.
func applyLinkedFrameworkGoCommand(appRoot, cwd string, command []string) []string {
	if len(command) < 2 || command[0] != "go" {
		return command
	}
	switch command[1] {
	case "test", "build", "run", "list", "vet", "generate":
	default:
		return command
	}
	for _, arg := range command[2:] {
		if arg == "-modfile" || strings.HasPrefix(arg, "-modfile=") {
			return command
		}
	}
	if cwd != "" && !pathUnder(appRoot, cwd) {
		return command
	}
	linkedRoot, linked, err := appcfg.LinkedFrameworkReplaceRoot(appRoot)
	if err != nil || !linked {
		return command
	}
	modFile, err := appcfg.SyncLinkedGoModFile(appRoot, linkedRoot)
	if err != nil {
		return command
	}
	updated := make([]string, 0, len(command)+1)
	updated = append(updated, command[0], command[1], "-modfile="+modFile)
	updated = append(updated, command[2:]...)
	return updated
}

// discoverFrameworkRoot locates the app root without decoding .scenery.json.
// Framework use/inspection is a bootstrap and retained-runtime control path;
// the desired configuration belongs to the candidate producer and may be
// temporarily malformed or written in a newer configuration language.
func discoverFrameworkRoot(appRootOption string) (string, error) {
	start, err := resolveAppRoot(appRootOption)
	if err != nil {
		return "", err
	}
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		marker := filepath.Join(dir, appcfg.PrimaryConfigFilename)
		info, err := os.Stat(marker)
		if err == nil {
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("%s must be a regular file", marker)
			}
			canonical, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return "", err
			}
			return canonical, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", appcfg.ErrRootNotFound
		}
		dir = parent
	}
}

func selectFrameworkSnapshotModule(data []byte, appRoot, snapshotRoot string) ([]byte, error) {
	module, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(appRoot, snapshotRoot)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("framework snapshot must be inside the selected app root")
	}
	hasRequirement := false
	for _, requirement := range module.Require {
		if requirement.Mod.Path == "scenery.sh" {
			hasRequirement = true
		}
	}
	if !hasRequirement {
		if err := module.AddRequire("scenery.sh", "v0.0.0"); err != nil {
			return nil, err
		}
	}
	for _, replacement := range append([]*modfile.Replace(nil), module.Replace...) {
		if replacement.Old.Path == "scenery.sh" {
			if err := module.DropReplace(replacement.Old.Path, replacement.Old.Version); err != nil {
				return nil, err
			}
		}
	}
	if err := module.AddReplace("scenery.sh", "", "./"+filepath.ToSlash(relative), ""); err != nil {
		return nil, err
	}
	return module.Format()
}
