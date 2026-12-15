package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"scenery.sh/internal/appwalk"
	"scenery.sh/internal/build"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/harnessreport"
	"scenery.sh/internal/testsuite"
)

type harnessSelfOptions struct {
	Base        string
	RepoRoot    string
	JSON        bool
	Write       bool
	FixFixtures bool
	Mode        string
	Output      string
	FreshTests  bool
	Probes      []string
	Benchmark   string
}

func runSceneryHarnessSelf(ctx context.Context, stdout io.Writer, args []string) error {
	opts, err := parseHarnessSelfArgs(args)
	if err != nil {
		return err
	}
	if opts.Mode == "" {
		opts.Mode = harnessSelfModeDefault
	}

	repoRoot, err := discoverSceneryRepoRoot(opts.RepoRoot)
	if err != nil {
		return err
	}
	if opts.Base != "" {
		opts.Base, err = runHarnessGit(ctx, repoRoot, "rev-parse", "--verify", opts.Base+"^{commit}")
		if err != nil {
			return fmt.Errorf("resolve --base commit: %w", err)
		}
		opts.Base = strings.TrimSpace(opts.Base)
	}
	resp := harnessSelfResponse{
		PayloadIdentity: newCLIPayloadIdentity("scenery.harness.self"),
		Provenance:      harnessreport.CurrentProvenance(),
		OK:              true,
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339Nano),
		Mode:            opts.Mode,
		Repo: harnessSelfRepo{
			Root:       repoRoot,
			ModulePath: "scenery.sh",
			GoModPath:  filepath.Join(repoRoot, "go.mod"),
		},
		Knowledge: buildHarnessSelfKnowledge(repoRoot),
	}
	artifactCtx := newHarnessArtifactContext(repoRoot, opts.Write)
	restoreEnvironment, err := isolateVerification(repoRoot, artifactCtx.RunID, opts.Mode)
	if err != nil {
		return err
	}
	defer restoreEnvironment()
	// Repairs are inputs to verification. Never write fixtures between snapshots.
	var repaired []string
	if opts.FixFixtures {
		repaired, err = fixCommittedTypeScriptClientFixtures(repoRoot)
		if err != nil {
			return err
		}
	}
	inputRevision, err := harnessScopedInputRevision(ctx, repoRoot, opts.Base)
	if err != nil {
		return err
	}
	resp.Run = &harnessreport.ValidationRun{ID: artifactCtx.RunID, InputRevision: inputRevision}
	if opts.Write {
		resp.Run.ArchivePath = filepath.ToSlash(filepath.Join(".scenery", "harness", "runs", artifactCtx.RunID))
	}

	localSceneryPath := harnessLocalSceneryBinaryPath(repoRoot)
	var (
		sourceChecks                                                sync.WaitGroup
		knowledgeStep, changedAreaStep, architectureStep, gofmtStep harnessStep
		changedArea                                                 *harnessChangedAreaReport
		drift                                                       *harnessDriftReport
		driftSourceDuration                                         time.Duration
	)
	// Read-only source checks need neither the product binary nor each other,
	// so they run while it builds. Steps keep their fixed report order.
	sourceChecks.Go(func() { knowledgeStep = runHarnessKnowledgeStep(repoRoot) })
	sourceChecks.Go(func() { changedAreaStep, changedArea = runHarnessChangedAreaStep(ctx, repoRoot, opts.Base) })
	sourceChecks.Go(func() { architectureStep = runHarnessArchitectureStep(repoRoot) })
	sourceChecks.Go(func() { gofmtStep = runHarnessGofmtStep(ctx, repoRoot) })
	sourceChecks.Go(func() { drift, driftSourceDuration = runHarnessDriftSourceChecks(ctx, repoRoot) })
	resp.Steps = append(resp.Steps,
		runHarnessLocalSceneryBuildStep(ctx, repoRoot, localSceneryPath, artifactCtx),
		runHarnessSceneryBinaryStep(repoRoot, localSceneryPath),
	)

	// Checks of the built binary are independent of each other.
	var (
		binaryChecks              sync.WaitGroup
		toolchainStep, docSCNStep harnessStep
		toolchain                 *harnessToolchainReport
	)
	binaryChecks.Go(func() { toolchainStep, toolchain = runHarnessToolchainPreflightStep(ctx, repoRoot) })
	binaryChecks.Go(func() { docSCNStep = runHarnessDocSCNFormatStep(ctx, repoRoot, localSceneryPath) })
	sourceChecks.Wait()
	driftStep, drift := finishHarnessDriftStep(repoRoot, drift, driftSourceDuration)
	if opts.FixFixtures {
		driftStep.Summary["repaired_fixtures"] = repaired
	}
	binaryChecks.Wait()
	resp.Toolchain = toolchain
	resp.ChangedArea = changedArea
	resp.Drift = drift
	resp.Steps = append(resp.Steps,
		toolchainStep,
		knowledgeStep,
		changedAreaStep,
		architectureStep,
		gofmtStep,
		docSCNStep,
		driftStep,
	)

	switch opts.Mode {
	case harnessSelfModeQuick:
		resp.Steps = append(resp.Steps, runHarnessAffectedPackageTestsStep(ctx, repoRoot, changedArea, opts.FreshTests, artifactCtx))
	case harnessSelfModeDefault, harnessSelfModeRace, harnessSelfModeRelease:
		var (
			goChecks     sync.WaitGroup
			goTestStep   harnessStep
			testTiming   *harnessTestTimingReport
			goLintStep   harnessStep
			deadCodeStep harnessStep
		)
		goChecks.Go(func() {
			goTestStep, testTiming = runHarnessGoTestTimingStepForMode(ctx, repoRoot, opts.Mode, opts.FreshTests, artifactCtx)
		})
		goChecks.Go(func() {
			goLintStep = runHarnessGoLintStep(ctx, repoRoot, artifactCtx)
		})
		goChecks.Go(func() {
			deadCodeStep = runHarnessDeadCodeStep(ctx, repoRoot)
		})
		goChecks.Wait()
		resp.TestTiming = testTiming
		resp.Steps = append(resp.Steps, goTestStep, goLintStep, deadCodeStep)
		if opts.Mode == harnessSelfModeRace {
			resp.Steps = append(resp.Steps, runHarnessExecStep(ctx, repoRoot, "race shortlist", []string{"go", "test", "-race", "./internal/agent", "./internal/localproxy", "./runtime", "./cmd/scenery"}, artifactCtx))
		}
	case harnessSelfModeProbe, harnessSelfModeBenchmark:
		// Explicit external proof does not repeat the repository Go suite.
	default:
		return fmt.Errorf("unknown harness self mode %q", opts.Mode)
	}
	resp.Steps = append(resp.Steps, runJavascriptTestInventoryStep(ctx, repoRoot))
	if probes := selectedHarnessProbes(opts); len(probes) > 0 {
		ids := make([]string, 0, len(probes))
		for _, probe := range probes {
			runHarnessProbe(ctx, repoRoot, &resp, artifactCtx, probe)
			ids = append(ids, probe.id)
		}
		resp.Steps = append(resp.Steps, runHarnessBuildCacheSweepStep(ctx, repoRoot, ids))
	}
	if opts.Mode == harnessSelfModeRelease {
		resp.Steps = append(resp.Steps, runHarnessExecStep(ctx, repoRoot, "race full suite", []string{"go", "test", "-race", "./..."}, artifactCtx))
	}
	if opts.Mode == harnessSelfModeBenchmark {
		switch opts.Benchmark {
		case "edit-latency":
			resp.Steps = append(resp.Steps, runHarnessEditLatencyStep(ctx, repoRoot))
		case "worktree-cost":
			resp.Steps = append(resp.Steps, runHarnessWorktreeCostStep(ctx, repoRoot))
		}
	}
	if opts.Write {
		resp.Wrote = filepath.Join(repoRoot, filepath.FromSlash(resp.Run.ArchivePath), "self.json")
	}
	resp.Artifacts = buildHarnessSelfArtifacts(repoRoot, opts.Write, resp)
	annotateHarnessStepEffects(resp.Steps)
	annotateHarnessEvidence(resp.Steps, repoRoot)

	resp.Run.FinalInputRevision, err = harnessScopedInputRevision(ctx, repoRoot, opts.Base)
	if err != nil {
		return err
	}
	resp.Run.InputsStable = resp.Run.InputRevision == resp.Run.FinalInputRevision
	if !resp.Run.InputsStable {
		resp.Steps = append(resp.Steps, harnessStep{Name: "validation input identity", OK: false, Error: "repository inputs changed during validation; rerun affected checks against the final inputs"})
	}
	resp.Verification = buildVerificationCoverage(repoRoot, resp)
	schemaValidationStep, schemaValidation := runHarnessSchemaValidationStep(repoRoot, resp)
	resp.SchemaValidation = schemaValidation
	resp.Steps = append(resp.Steps, schemaValidationStep)
	resp.Steps = append(resp.Steps, verificationIsolationEvidence(repoRoot, artifactCtx))
	annotateHarnessStepEffects(resp.Steps)
	annotateHarnessEvidence(resp.Steps, repoRoot)
	for _, step := range resp.Steps {
		if !step.OK {
			resp.OK = false
		}
	}
	resp.NextActions = buildHarnessNextActions(resp.Steps)
	resp.Verification = buildVerificationCoverage(repoRoot, resp)

	if opts.Write {
		if err := publishHarnessRun(repoRoot, resp, buildHarnessAgentContext(repoRoot, resp)); err != nil {
			return err
		}
	}

	if opts.JSON {
		if opts.Output == harnessSelfOutputFull {
			if err := writeHarnessSelfJSON(stdout, resp); err != nil {
				return err
			}
		} else {
			if err := writeHarnessSelfSummaryJSON(stdout, buildHarnessSelfSummary(resp)); err != nil {
				return err
			}
		}
		if !resp.OK {
			return &silentCLIError{err: fmt.Errorf("repository verification found failing checks; inspect its diagnostics and artifacts"), code: 3}
		}
		return nil
	}

	if err := writeHarnessSelfText(stdout, resp); err != nil {
		return err
	}
	if !resp.OK {
		return &codedCLIError{err: fmt.Errorf("repository verification found failing checks; inspect its diagnostics and artifacts"), code: 3}
	}
	return nil
}

const (
	harnessSelfModeDefault   = "default"
	harnessSelfModeQuick     = "quick"
	harnessSelfModeRace      = "race"
	harnessSelfModeRelease   = "release"
	harnessSelfModeProbe     = "probe"
	harnessSelfModeBenchmark = "benchmark"
	harnessSelfOutputSummary = "summary"
	harnessSelfOutputFull    = "full"
)

func harnessSelfGoTestCommand() []string {
	return harnessSelfGoTestCommandWithCacheMode(false)
}

func harnessSelfGoTestCommandWithCacheMode(freshTests bool) []string {
	if freshTests {
		return []string{"go", "run", "./scripts/testsuite", "-p", fmt.Sprint(testsuite.DefaultPackageParallelism), "-run", ".*"}
	}
	// Full lanes run go vet ./... separately, including all implicit test checks.
	return []string{"go", "test", "-json", "-vet=off", "./..."}
}

func harnessSelfGoTestEnv() []string {
	// Tests needing state must select their own disposable home. A stable,
	// unavailable fallback keeps isolation without invalidating Go's result cache
	// with the enclosing verifier's randomly named home on every invocation.
	env := []string{"GOWORK=off", "SCENERY_AGENT_HOME=" + os.DevNull}
	if normalizedTMPDIR, changed := normalizeDarwinTMPDIR(); changed {
		env = append(env, "TMPDIR="+normalizedTMPDIR)
	}
	return env
}

func parseHarnessSelfArgs(args []string) (harnessSelfOptions, error) {
	opts := harnessSelfOptions{Mode: harnessSelfModeDefault, Output: harnessSelfOutputFull}
	flags := flag.NewFlagSet("verify", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&opts.RepoRoot, "repo-root", "", "")
	flags.StringVar(&opts.Base, "base", "", "include committed base..HEAD changes in the changed-area scope")
	flags.Func("o", "human or json", func(value string) error {
		switch value {
		case "human":
			opts.JSON = false
		case "json":
			opts.JSON = true
		default:
			return fmt.Errorf("unsupported output %q: use human or json", value)
		}
		return nil
	})
	flags.BoolFunc("summary", "", func(string) error { opts.Output = harnessSelfOutputSummary; return nil })
	flags.BoolVar(&opts.Write, "write", false, "")
	flags.BoolVar(&opts.FixFixtures, "fix-fixtures", false, "regenerate stale committed TypeScript client fixtures before verification")
	flags.BoolVar(&opts.FreshTests, "fresh-tests", false, "")
	setMode := func(mode string) func(string) error {
		return func(string) error {
			if opts.Mode != harnessSelfModeDefault {
				return fmt.Errorf("only one harness self mode may be selected")
			}
			opts.Mode = mode
			return nil
		}
	}
	flags.BoolFunc("quick", "", setMode(harnessSelfModeQuick))
	flags.BoolFunc("race", "", setMode(harnessSelfModeRace))
	flags.BoolFunc("release", "", setMode(harnessSelfModeRelease))
	flags.Func("probe", "external probe ID (repeatable)", func(id string) error {
		if opts.Mode != harnessSelfModeProbe {
			if err := setMode(harnessSelfModeProbe)(""); err != nil {
				return err
			}
		}
		for _, selected := range opts.Probes {
			if selected == id {
				return fmt.Errorf("duplicate probe %q", id)
			}
		}
		for _, probe := range harnessProbeCatalog() {
			if probe.id == id {
				opts.Probes = append(opts.Probes, id)
				return nil
			}
		}
		return fmt.Errorf("unknown probe %q; available: %s", id, strings.Join(harnessProbeIDs(), ", "))
	})
	flags.Func("benchmark", "explicit resource benchmark", func(id string) error {
		if err := setMode(harnessSelfModeBenchmark)(""); err != nil {
			return err
		}
		if id != "worktree-cost" && id != "edit-latency" {
			return fmt.Errorf("unknown benchmark %q; available: edit-latency, worktree-cost", id)
		}
		opts.Benchmark = id
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return harnessSelfOptions{}, err
	}
	if flags.NArg() != 0 {
		return harnessSelfOptions{}, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if opts.FreshTests && (opts.Mode == harnessSelfModeProbe || opts.Mode == harnessSelfModeBenchmark) {
		return harnessSelfOptions{}, fmt.Errorf("--fresh-tests cannot be combined with --probe or --benchmark")
	}
	return opts, nil
}

// typescriptToolingRootRel holds the TypeScript compiler and type
// dependencies for generated clients and the ui/ catalog.
const typescriptToolingRootRel = "tools/typescript"

// harnessTypeScriptLaneNames are the self-harness lanes that need bun and the
// installed tools/typescript dependency tree.
var harnessTypeScriptLaneNames = []string{
	"Scenery runtime identity checks",
	"Scenery TypeScript client conformance",
	"Scenery TypeScript client typecheck",
	"Scenery UI catalog typecheck",
}

// runHarnessTypeScriptDepsStep provisions the tools/typescript dependency tree
// so a fresh worktree passes the tsc-dependent lanes without a manual
// preflight. `bun install --frozen-lockfile` honors bun.lock, fails on drift
// instead of rewriting it, and is a fast no-op when node_modules is already
// current. When bun is missing or the install fails, the dependent lanes are
// skipped and the returned step carries the one actionable diagnostic instead
// of letting every lane fail on exec errors.
func runHarnessTypeScriptDepsStep(ctx context.Context, toolingRoot string, artifactCtx harnessArtifactContext) (harnessStep, bool) {
	command := []string{"bun", "install", "--frozen-lockfile"}
	if _, err := exec.LookPath("bun"); err != nil {
		step := harnessStep{
			Name:    "typescript dependencies",
			Command: command,
			Error:   "bun was not found in PATH; skipped lanes: " + strings.Join(harnessTypeScriptLaneNames, ", "),
			Summary: map[string]any{
				"typescript_deps": "unavailable",
				"skipped_lanes":   harnessTypeScriptLaneNames,
			},
			Diagnostics: []checkDiagnostic{{
				Stage:           "typescript dependencies",
				Severity:        "error",
				Message:         "bun is not in PATH, so the TypeScript client and UI catalog lanes were skipped and not measured",
				SuggestedAction: "Install bun (https://bun.sh), then rerun `go run ./scripts/verify --summary --write`.",
			}},
		}
		return step, false
	}
	step := runHarnessExecStep(ctx, toolingRoot, "typescript dependencies", command, artifactCtx)
	if !step.OK {
		step.Diagnostics = append(step.Diagnostics, checkDiagnostic{
			Stage:           "typescript dependencies",
			Severity:        "error",
			Message:         "bun install --frozen-lockfile failed in tools/typescript, so the TypeScript client and UI catalog lanes were skipped and not measured",
			SuggestedAction: "Fix tools/typescript dependency state (bun.lock must match package.json), then rerun `go run ./scripts/verify --summary --write`.",
		})
		if step.Summary == nil {
			step.Summary = map[string]any{}
		}
		step.Summary["skipped_lanes"] = harnessTypeScriptLaneNames
	}
	return step, step.OK
}

func runHarnessExecStep(ctx context.Context, dir, name string, command []string, artifactCtxs ...harnessArtifactContext) harnessStep {
	started := time.Now()
	evidence := newHarnessEvidence(command, dir, started)
	step := harnessStep{
		Name:       name,
		Command:    command,
		DurationMS: 0,
		Evidence:   &evidence,
	}
	if len(command) == 0 {
		step.OK = false
		step.Error = "missing command"
		code := 1
		finalizeHarnessEvidence(step.Evidence, time.Since(started), step.OK, "", "", &code, nil)
		return step
	}
	path, err := exec.LookPath(command[0])
	if err != nil {
		step.OK = false
		step.DurationMS = time.Since(started).Milliseconds()
		step.Error = fmt.Sprintf("%s not found in PATH", command[0])
		step.Diagnostics = []checkDiagnostic{{
			Stage:           name,
			Severity:        "error",
			Message:         step.Error,
			SuggestedAction: installSuggestion(command[0]),
		}}
		finalizeHarnessEvidence(step.Evidence, time.Since(started), step.OK, "", step.Error, exitCodeFromError(err), nil)
		return step
	}

	cmd := commandTreeContext(ctx, path, command[1:]...)
	cmd.Dir = dir
	if command[0] == "go" || command[0] == "golangci-lint" {
		cmd.Env = envWithOverrides(envpolicy.Environ(), "GOWORK=off")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	step.DurationMS = time.Since(started).Milliseconds()
	stdoutBytes := stdout.Bytes()
	stderrBytes := stderr.Bytes()
	artifacts, artifactDiagnostics := writeHarnessOutputEvidenceArtifacts(optionalHarnessArtifactContext(artifactCtxs), name, sanitizeHarnessArtifactName(name)+".stdout.log", "", stdoutBytes, stderrBytes)
	step.Summary = map[string]any{
		"cwd":          dir,
		"output_bytes": len(stdoutBytes) + len(stderrBytes),
	}
	step.Diagnostics = append(step.Diagnostics, artifactDiagnostics...)
	if err != nil {
		step.OK = false
		step.Error = strings.TrimSpace(err.Error())
		step.OutputTail = tailString(firstNonEmpty(stderr.String(), stdout.String()), 8192)
		step.Diagnostics = append(step.Diagnostics, checkDiagnostic{
			Stage:           name,
			Severity:        "error",
			Message:         firstNonEmpty(strings.TrimSpace(step.OutputTail), step.Error),
			SuggestedAction: rerunSuggestion(command, dir),
		})
		finalizeHarnessEvidence(step.Evidence, time.Since(started), step.OK, stdout.String(), stderr.String(), exitCodeFromError(err), artifacts)
		return step
	}
	step.OK = true
	finalizeHarnessEvidence(step.Evidence, time.Since(started), step.OK, stdout.String(), stderr.String(), exitCodeFromError(err), artifacts)
	return step
}

func harnessLocalSceneryBinaryPath(repoRoot string) string {
	return filepath.Join(repoRoot, ".scenery", "harness", "bin", "scenery")
}

func runHarnessLocalSceneryBuildStep(ctx context.Context, repoRoot, binaryPath string, artifactCtxs ...harnessArtifactContext) harnessStep {
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0o755); err != nil {
		started := time.Now()
		step := harnessStep{
			Name:       "build scenery binary",
			Command:    []string{"go", "build", "-o", binaryPath, "./cmd/scenery"},
			DurationMS: time.Since(started).Milliseconds(),
			Error:      err.Error(),
			Summary: map[string]any{
				"binary_path": binaryPath,
			},
		}
		step.Diagnostics = []checkDiagnostic{{
			Stage:           step.Name,
			Severity:        "error",
			Message:         err.Error(),
			SuggestedAction: "Ensure `.scenery/harness/bin` is writable, then rerun self-harness.",
		}}
		return step
	}
	source, err := build.FrameworkSourceManifest(repoRoot)
	if err != nil {
		return harnessStep{Name: "build scenery binary", Error: err.Error()}
	}
	linkerFlags, err := build.FrameworkProducerLinkerFlags(source.Digest, source.Root)
	if err != nil {
		return harnessStep{Name: "build scenery binary", Error: err.Error()}
	}
	step := runHarnessExecStep(ctx, repoRoot, "build scenery binary", []string{"go", "build", "-ldflags=" + linkerFlags, "-o", binaryPath, "./cmd/scenery"}, artifactCtxs...)
	if step.Summary == nil {
		step.Summary = map[string]any{}
	}
	step.Summary["binary_path"] = binaryPath
	step.Summary["framework_source_digest"] = source.Digest
	if step.OK {
		after, err := build.FrameworkSourceManifest(repoRoot)
		if err != nil || after.Digest != source.Digest {
			step.OK = false
			step.Error = "Scenery source changed during the local CLI build; rerun verification"
		}
	}
	return step
}

func runHarnessSceneryBinaryStep(repoRoot, binaryPath string) harnessStep {
	started := time.Now()
	step := harnessStep{
		Name:       "local scenery binary fresh",
		Command:    []string{"go", "build", "-o", binaryPath, "./cmd/scenery"},
		DurationMS: 0,
	}
	binaryInfo, err := os.Stat(binaryPath)
	if err != nil {
		step.OK = false
		step.DurationMS = time.Since(started).Milliseconds()
		step.Error = err.Error()
		step.Diagnostics = []checkDiagnostic{{
			Stage:           step.Name,
			Severity:        "error",
			Message:         "local scenery binary was not built",
			SuggestedAction: "Rerun `go run ./scripts/verify --summary --write`; it builds a worktree-local binary under `.scenery/harness/bin/`.",
		}}
		return step
	}
	latest, ok, err := latestHarnessSourceModTime(repoRoot)
	if err != nil {
		step.OK = false
		step.DurationMS = time.Since(started).Milliseconds()
		step.Error = err.Error()
		return step
	}
	step.Summary = map[string]any{
		"binary_path":        binaryPath,
		"binary_mod_time":    binaryInfo.ModTime().UTC().Format(time.RFC3339Nano),
		"latest_source_time": latest.UTC().Format(time.RFC3339Nano),
	}
	if ok && binaryInfo.ModTime().Before(latest) {
		step.OK = false
		step.Diagnostics = []checkDiagnostic{{
			Stage:           step.Name,
			Severity:        "error",
			Message:         "local scenery binary is older than repo sources",
			SuggestedAction: "Rerun `go run ./scripts/verify --summary --write` to rebuild `.scenery/harness/bin/scenery`.",
		}}
	} else {
		step.OK = true
	}
	step.DurationMS = time.Since(started).Milliseconds()
	return step
}

func latestHarnessSourceModTime(repoRoot string) (time.Time, bool, error) {
	paths := []string{
		"go.mod",
		"go.sum",
		"auth",
		"cmd",
		"cron",
		"data",
		"docs/agent-guide.md",
		"docs/agent_guide.go",
		"errs",
		"internal",
		"middleware",
		"runtime",
		"sdk/js",
		"sdk/python",
		"sdk/rust",
		"ui",
	}
	var latest time.Time
	found := false
	for _, rel := range paths {
		modTime, ok, err := latestHarnessBinaryInputModTime(filepath.Join(repoRoot, rel))
		if err != nil {
			return time.Time{}, false, err
		}
		if ok && (!found || modTime.After(latest)) {
			latest = modTime
			found = true
		}
	}
	return latest, found, nil
}

func latestHarnessBinaryInputModTime(path string) (time.Time, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	if !info.IsDir() {
		if !harnessBinaryInputFile(path) {
			return time.Time{}, false, nil
		}
		return info.ModTime(), true, nil
	}
	var latest time.Time
	found := false
	err = filepath.WalkDir(path, func(walkPath string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			if harnessBinaryInputSkipDirForWalk(path, walkPath) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !harnessBinaryInputFile(walkPath) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !found || info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		found = true
		return nil
	})
	if err != nil {
		return time.Time{}, false, err
	}
	return latest, found, nil
}

// harnessBinaryInputSkipDir keeps the binary-freshness-specific "coverage"
// skip on top of the shared appwalk policy. It stays name-based because
// harnessBinaryFreshnessCoversRel applies it to path segments.
func harnessBinaryInputSkipDir(name string) bool {
	return name == "coverage" || appwalk.SkipDirName(name)
}

func harnessBinaryInputSkipDirForWalk(root, path string) bool {
	return harnessBinaryInputSkipDir(filepath.Base(path)) || appwalk.SkipDir(root, path)
}

func harnessBinaryInputFile(path string) bool {
	base := filepath.Base(path)
	if base == "" || base == ".DS_Store" || strings.HasPrefix(base, ".env") || strings.HasPrefix(base, ".") {
		return false
	}
	if strings.HasSuffix(base, "_test.go") {
		return false
	}
	return true
}

func buildHarnessSelfKnowledge(repoRoot string) harnessKnowledge {
	entrypoints := []string{
		"README.md",
		"AGENTS.md",
		"docs/agent-guide.md",
		"docs/environment.registry.json",
	}
	schemas := []string{
		"docs/schemas/scenery.config.schema.json",
		"docs/schemas/scenery.build.desktop.schema.json",
		"docs/schemas/scenery.build.latest.schema.json",
		"docs/schemas/scenery.environment.registry.schema.json",
		"docs/schemas/scenery.harness.artifact.schema.json",
		"docs/schemas/scenery.harness.self.schema.json",
		"docs/schemas/scenery.harness.toolchain.schema.json",
		"docs/schemas/scenery.harness.self.summary.schema.json",
		"docs/schemas/scenery.harness.changed_area.schema.json",
		"docs/schemas/scenery.harness.drift.schema.json",
		"docs/schemas/scenery.harness.test_timing.schema.json",
		"docs/schemas/scenery.harness.fixture_matrix.schema.json",
		"docs/schemas/scenery.harness.schema_validation.schema.json",
		"docs/schemas/scenery.agent_context.schema.json",
		"docs/schemas/scenery.agent_context.summary.schema.json",
		"docs/schemas/scenery.help.schema.json",
		"docs/schemas/scenery.harness.result.schema.json",
		"docs/schemas/scenery.dev-runtime.status.schema.json",
		"docs/schemas/scenery.dev-runtime.wait.schema.json",
		"docs/schemas/scenery.cli.schema.json",
		"docs/schemas/scenery.inspect.build.schema.json",
		"docs/schemas/scenery.inspect.harness.schema.json",
		"docs/schemas/scenery.inspect.metrics.schema.json",
		"docs/schemas/scenery.inspect.routes.schema.json",
		"docs/schemas/scenery.inspect.traces.schema.json",
		"docs/schemas/scenery.inspect.ui.schema.json",
		"docs/schemas/scenery.task.inspect.schema.json",
		"docs/schemas/scenery.task.list.schema.json",
		"docs/schemas/scenery.validation.plan.schema.json",
		"docs/schemas/scenery.validation.result.schema.json",
		"docs/schemas/scenery.dev.event.schema.json",
		"docs/schemas/scenery.logs.query.schema.json",
		"docs/schemas/scenery.metrics.query.schema.json",
		"docs/schemas/scenery.telemetry.schema.json",
		"docs/schemas/scenery.db.list.schema.json",
		"docs/schemas/scenery.db.query.result.schema.json",
		"docs/schemas/scenery.durable.run.result.schema.json",
		"docs/schemas/scenery.add.module.result.schema.json",
		"docs/schemas/scenery.snapshot.load.schema.json",
		"docs/schemas/scenery.snapshot.manifest.schema.json",
		"docs/schemas/scenery.snapshot.save.schema.json",
		"docs/schemas/scenery.snapshot.verify.schema.json",
		"docs/schemas/scenery.run.event.schema.json",
		"docs/schemas/scenery.version.schema.json",
	}
	return harnessKnowledge{
		Entrypoints: harnessKnowledgeFiles(repoRoot, entrypoints),
		Schemas:     harnessKnowledgeFiles(repoRoot, schemas),
	}
}

func buildHarnessSelfArtifacts(repoRoot string, selfWillExist bool, resp harnessSelfResponse) []harnessArtifact {
	artifacts := []harnessArtifact{
		newHarnessArtifact("self-harness", ".scenery/harness/self-latest.json", "scenery.harness.self", false),
		newHarnessArtifact("self-summary", ".scenery/harness/self-summary-latest.json", harnessSelfSummaryKind, false),
		newHarnessArtifact("toolchain", ".scenery/harness/toolchain-latest.json", harnessToolchainKind, false),
		newHarnessArtifact("changed-area", ".scenery/harness/changed-area-latest.json", harnessChangedAreaKind, false),
		newHarnessArtifact("drift", ".scenery/harness/drift-latest.json", harnessDriftKind, false),
		newHarnessArtifact("test-timing", ".scenery/harness/test-timing-latest.json", harnessTestTimingKind, false),
		newHarnessArtifact("fixture-matrix", ".scenery/harness/fixture-matrix-latest.json", harnessFixtureMatrixKind, false),
		newHarnessArtifact("schema-validation", ".scenery/harness/schema-validation-latest.json", harnessSchemaValidationKind, false),
		newHarnessArtifact("agent-context", ".scenery/harness/agent-context.json", harnessAgentContextKind, false),
		newHarnessArtifact("agent-context-summary", ".scenery/harness/agent-context-summary.json", harnessAgentContextSummaryKind, false),
	}
	if resp.Run != nil && resp.Run.ArchivePath != "" {
		names := map[string]string{"self-harness": "self.json", "self-summary": "summary.json", "agent-context": "agent-context.json", "agent-context-summary": "agent-context-summary.json"}
		for i := range artifacts {
			if name := names[artifacts[i].Name]; name != "" {
				artifacts[i].Path = resp.Run.ArchivePath + "/" + name
			}
		}
	}

	reportWillExist := map[string]bool{
		"self-harness":          selfWillExist,
		"self-summary":          selfWillExist,
		"toolchain":             selfWillExist && resp.Toolchain != nil,
		"changed-area":          selfWillExist && resp.ChangedArea != nil,
		"drift":                 selfWillExist && resp.Drift != nil,
		"test-timing":           selfWillExist && resp.TestTiming != nil,
		"fixture-matrix":        selfWillExist && resp.FixtureMatrix != nil,
		"schema-validation":     selfWillExist,
		"agent-context":         selfWillExist,
		"agent-context-summary": selfWillExist,
	}
	for i := range artifacts {
		if reportWillExist[artifacts[i].Name] {
			artifacts[i].Exists = true
			continue
		}
		_, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(artifacts[i].Path)))
		artifacts[i].Exists = err == nil
	}
	return artifacts
}

func writeHarnessSelfOracleArtifacts(repoRoot string, resp harnessSelfResponse, contextPack harnessAgentContext) error {
	harnessRoot := filepath.Join(repoRoot, ".scenery", "harness")
	if err := writeHarnessCompactJSONFile(filepath.Join(harnessRoot, "agent-context-summary.json"), buildHarnessAgentContextSummary(resp, contextPack)); err != nil {
		return err
	}
	if err := writeHarnessCompactJSONFile(filepath.Join(harnessRoot, "self-summary-latest.json"), buildHarnessSelfSummary(resp)); err != nil {
		return err
	}
	if resp.Toolchain != nil {
		if err := writeHarnessJSONFile(filepath.Join(harnessRoot, "toolchain-latest.json"), resp.Toolchain); err != nil {
			return err
		}
	}
	if resp.ChangedArea != nil {
		if err := writeHarnessJSONFile(filepath.Join(harnessRoot, "changed-area-latest.json"), resp.ChangedArea); err != nil {
			return err
		}
	}
	if resp.Drift != nil {
		if err := writeHarnessJSONFile(filepath.Join(harnessRoot, "drift-latest.json"), resp.Drift); err != nil {
			return err
		}
	}
	if resp.TestTiming != nil {
		if err := writeHarnessJSONFile(filepath.Join(harnessRoot, "test-timing-latest.json"), resp.TestTiming); err != nil {
			return err
		}
	}
	if resp.FixtureMatrix != nil {
		if err := writeHarnessJSONFile(filepath.Join(harnessRoot, "fixture-matrix-latest.json"), resp.FixtureMatrix); err != nil {
			return err
		}
	}
	if resp.SchemaValidation != nil {
		if err := writeHarnessJSONFile(filepath.Join(harnessRoot, "schema-validation-latest.json"), resp.SchemaValidation); err != nil {
			return err
		}
	}
	if err := writeHarnessJSONFile(filepath.Join(harnessRoot, "agent-context.json"), contextPack); err != nil {
		return err
	}
	return nil
}

func writeHarnessJSONFile(path string, payload any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func writeHarnessCompactJSONFile(path string, payload any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func writeHarnessSelfJSON(w io.Writer, payload harnessSelfResponse) error {
	return writeCLIJSON(w, payload)
}

func writeHarnessSelfSummaryJSON(w io.Writer, payload harnessSelfSummaryResponse) error {
	return writeCLIJSON(w, payload)
}

func writeHarnessSelfText(w io.Writer, resp harnessSelfResponse) error {
	summary := buildHarnessSelfSummary(resp)
	if _, err := fmt.Fprintf(w, "scenery: self harness %s (mode=%s; selected checks only)\n", summary.Status, resp.Mode); err != nil {
		return err
	}
	for _, step := range summary.Steps {
		if _, err := fmt.Fprintf(w, "  %s %-24s duration_ms=%d warnings=%d errors=%d\n", step.Status, step.Name, step.DurationMS, step.WarningCount, step.ErrorCount); err != nil {
			return err
		}
	}
	for _, attention := range summary.Attention {
		if _, err := fmt.Fprintf(w, "  %s: %s\n", attention.Severity, attention.Message); err != nil {
			return err
		}
		for _, entry := range attention.TopEntries {
			if _, err := fmt.Fprintf(w, "    %s\n", entry); err != nil {
				return err
			}
		}
		if attention.NextAction != "" {
			if _, err := fmt.Fprintf(w, "    %s\n", attention.NextAction); err != nil {
				return err
			}
		}
	}
	if resp.Mode != harnessSelfModeRelease {
		if _, err := fmt.Fprintln(w, "  Full release checks were not selected; this is not complete release proof."); err != nil {
			return err
		}
	}
	if resp.Wrote != "" {
		_, _ = fmt.Fprintf(w, "  wrote %s\n", resp.Wrote)
	}
	return nil
}

func installSuggestion(binary string) string {
	switch binary {
	case "bun":
		return "Install Bun or ensure it is available in PATH, then rerun `go run ./scripts/verify -o json`."
	case "go":
		return "Install Go or ensure it is available in PATH, then rerun `go run ./scripts/verify -o json`."
	default:
		return "Install `" + binary + "` or ensure it is available in PATH, then rerun `go run ./scripts/verify -o json`."
	}
}

func rerunSuggestion(command []string, dir string) string {
	return "Run `" + strings.Join(command, " ") + "` in `" + dir + "`, fix the failure, then rerun `go run ./scripts/verify -o json`."
}
