package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/harnessreport"
	inspectdata "scenery.sh/internal/inspect"
	"scenery.sh/internal/validation"
)

const (
	validationPlanKind   = "scenery.validation.plan"
	validationResultKind = "scenery.validation.result"
)

type validateOptions struct {
	Action  string
	Profile string
	AppRoot string
	JSON    bool
	Write   bool
	DryRun  bool
	Base    string
}

type validationProfileRecord struct {
	Name        string                           `json:"name"`
	Description string                           `json:"description,omitempty"`
	Cost        string                           `json:"cost,omitempty"`
	Manual      bool                             `json:"manual,omitempty"`
	Paths       []string                         `json:"paths"`
	Steps       []string                         `json:"steps"`
	Commands    []appcfg.ValidationCommandConfig `json:"commands,omitempty"`
	EnvKeys     []string                         `json:"env_keys,omitempty"`
	Artifacts   []string                         `json:"artifacts"`
	Default     bool                             `json:"default,omitempty"`
	StepCount   int                              `json:"step_count,omitempty"`

	ExcludeInputDirs []string `json:"exclude_input_dirs,omitempty"`
}

type validationPlanResponse struct {
	harnessreport.Provenance
	Profiles []validationProfileRecord `json:"profiles"`
	cliPayloadIdentity
	RunID       string                  `json:"run_id"`
	DryRun      bool                    `json:"dry_run"`
	Source      string                  `json:"source"`
	OK          bool                    `json:"ok"`
	App         inspectdata.AppRef      `json:"app"`
	Profile     string                  `json:"profile"`
	Selection   validation.Selection    `json:"selection"`
	Steps       []validation.PlanStep   `json:"steps"`
	Diagnostics []validation.Diagnostic `json:"diagnostics,omitempty"`
}

type validationResultResponse struct {
	harnessreport.Provenance
	cliPayloadIdentity
	Run           validationRunIdentity   `json:"run"`
	Plan          validationPlanResponse  `json:"plan"`
	DryRun        bool                    `json:"dry_run"`
	Outcome       string                  `json:"outcome"`
	ExecutedSteps int                     `json:"executed_steps"`
	SelectedSteps int                     `json:"selected_steps"`
	OmittedSteps  []validationOmission    `json:"omitted_steps"`
	UnknownStages []string                `json:"unknown_stages"`
	OK            bool                    `json:"ok"`
	GeneratedAt   string                  `json:"generated_at"`
	App           inspectdata.AppRef      `json:"app"`
	Profile       string                  `json:"profile"`
	Selection     validation.Selection    `json:"selection"`
	Steps         []validationResultStep  `json:"steps"`
	Artifacts     []validation.Artifact   `json:"artifacts,omitempty"`
	Diagnostics   []validation.Diagnostic `json:"diagnostics,omitempty"`
	NextActions   []string                `json:"next_actions,omitempty"`
	Wrote         string                  `json:"wrote,omitempty"`
}

type validationResultStep struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Kind        string           `json:"kind"`
	Profile     string           `json:"profile,omitempty"`
	OK          bool             `json:"ok"`
	DurationMS  int64            `json:"duration_ms"`
	Outcome     string           `json:"outcome"`
	ExecutionMS int64            `json:"execution_ms"`
	ArtifactMS  int64            `json:"artifact_ms"`
	Evidence    *harnessEvidence `json:"evidence,omitempty"`
	Error       string           `json:"error,omitempty"`
}

type validationArtifactContext struct {
	Root    string
	Enabled bool
	RunID   string
}

func newValidationPlanner(appRoot string, cfg appcfg.Config) validation.Planner {
	return validation.Planner{
		AppRoot: appRoot,
		Config:  cfg,
		App:     taskAppRef(appRoot, cfg),
		ValidateTaskTarget: func(target string) error {
			_, err := taskTargetKind(target)
			return err
		},
	}
}

func validateCommand(args []string) error {
	return runSceneryValidate(context.Background(), os.Stdout, args)
}

func runSceneryValidate(ctx context.Context, stdout io.Writer, args []string) error {
	return runSceneryValidateWithTaskCommandRunner(ctx, stdout, args, nil)
}

func runSceneryValidateWithTaskCommandRunner(ctx context.Context, stdout io.Writer, args []string, runCommand scriptCommandRunner) error {
	opts, err := parseValidateArgs(args)
	if err != nil {
		return err
	}
	appRoot, cfg, err := discoverConfiguredApp(opts.AppRoot)
	if err != nil {
		return err
	}
	switch opts.Action {
	case "run", "changed":
		planner := newValidationPlanner(appRoot, cfg)
		plan, err := planner.Plan(ctx, validation.PlanRequest{
			Profile: opts.Profile,
			Changed: opts.Action == "changed",
			Base:    opts.Base,
		})
		if err != nil {
			return err
		}
		if opts.DryRun {
			artifactCtx := newValidationArtifactContext(appRoot, opts.Write)
			var resp validationPlanResponse
			if !opts.Write {
				// A preview returns just the plan. Only archived runs need evidence of workspace bytes.
				resp = newValidationPlanResponse(appRoot, cfg, plan, opts, artifactCtx)
			} else {
				result := newValidationObservation(appRoot, cfg, plan, opts, artifactCtx)
				result.OK = len(plan.Diagnostics) == 0
				result.Outcome = "not_selected"
				result.GeneratedAt = time.Now().UTC().Format(time.RFC3339Nano)
				result.Steps = []validationResultStep{}
				result.Run.FinalInputRevision = result.Run.InputRevision
				result.Run.InputsStable = result.Run.InputRevision != ""
				if !result.Run.InputsStable {
					result.OK, result.Outcome = false, "incomplete"
				}
				for _, step := range plan.Steps {
					result.OmittedSteps = append(result.OmittedSteps, validationOmission{ID: step.ID, Outcome: "not_selected", Reason: "dry run"})
				}
				if err := writeValidationResult(appRoot, &result); err != nil {
					return err
				}
				resp = result.Plan
			}
			if opts.JSON {
				return writeInspectJSON(stdout, resp)
			}
			for _, step := range resp.Steps {
				_, _ = fmt.Fprintf(stdout, "%s\t%s\n", step.Kind, step.Name)
			}
			writeValidationCoverage(stdout, resp.Selection)
			return nil
		}
		result := executeValidationPlan(ctx, appRoot, cfg, plan, opts, runCommand)
		if opts.Write {
			if err := writeValidationResult(appRoot, &result); err != nil {
				return err
			}
		}
		if opts.JSON {
			if err := writeInspectJSON(stdout, result); err != nil {
				return err
			}
			if !result.OK {
				return &silentCLIError{err: fmt.Errorf("scenery validate failed")}
			}
			return nil
		}
		if err := writeValidationText(stdout, result); err != nil {
			return err
		}
		if !result.OK {
			return &codedCLIError{err: fmt.Errorf("scenery validate failed"), code: 1}
		}
		return nil
	default:
		return usageErrorf("unknown validate action %q", opts.Action)
	}
}

func parseValidateArgs(args []string) (validateOptions, error) {
	opts := validateOptions{Action: "run", Base: "origin/main"}
	flags := newCLIFlagSet("validate")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	registerJSONOutput(flags, &opts.JSON)
	flags.BoolVar(&opts.Write, "write", false, "")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "")
	flags.StringVar(&opts.Base, "base", opts.Base, "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return validateOptions{}, err
	}
	if len(positionals) > 0 {
		if positionals[0] == "changed" {
			opts.Action = positionals[0]
			positionals = positionals[1:]
		}
	}
	if opts.Action == "run" && len(positionals) > 0 {
		opts.Profile = positionals[0]
		positionals = positionals[1:]
	}
	if len(positionals) > 0 {
		return validateOptions{}, usageErrorf("unexpected argument %q", positionals[0])
	}
	if cliFlagSet(flags, "base") && opts.Action != "changed" {
		return validateOptions{}, usageErrorf("--base is only supported for validate changed")
	}
	opts.Base = strings.TrimSpace(opts.Base)
	if opts.Base == "" {
		return validateOptions{}, usageErrorf("--base must not be empty")
	}
	return opts, nil
}

func validationProfileRecords(cfg appcfg.Config) []validationProfileRecord {
	names := make([]string, 0, len(cfg.Validation.Profiles))
	for name := range cfg.Validation.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]validationProfileRecord, 0, len(names))
	for _, name := range names {
		rec, _ := validationProfileRecordFor(cfg, name)
		out = append(out, rec)
	}
	return out
}

func validationProfileRecordFor(cfg appcfg.Config, name string) (validationProfileRecord, bool) {
	prof, ok := cfg.Validation.Profiles[name]
	if !ok {
		return validationProfileRecord{}, false
	}
	return validationProfileRecord{
		Name:        name,
		Description: prof.Description,
		Cost:        prof.Cost,
		Manual:      prof.Manual,
		Paths:       nonNilStrings(prof.Paths),
		Steps:       nonNilStrings(prof.Steps),
		Commands:    prof.Commands,
		EnvKeys:     sortedMapKeys(prof.Env),
		Artifacts:   nonNilStrings(prof.Artifacts),
		Default:     name == cfg.Validation.Default || cfg.Validation.Default == "" && name == "quick",
		StepCount:   len(prof.Steps) + len(prof.Commands),

		ExcludeInputDirs: prof.ExcludeInputDirs,
	}, true
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return append([]string(nil), values...)
}

func validationDiagnostic(stage, severity, message string) validation.Diagnostic {
	return validation.Diagnostic{Stage: stage, Severity: severity, Message: message}
}

func executeValidationPlan(ctx context.Context, appRoot string, cfg appcfg.Config, plan validation.ResolvedPlan, opts validateOptions, runCommand scriptCommandRunner) validationResultResponse {
	artifactCtx := newValidationArtifactContext(appRoot, opts.Write)
	// Steps run concurrently, so human mode echoes each step's complete
	// output after it finishes instead of interleaving live streams.
	var echoMu sync.Mutex
	run := func(ctx context.Context, step validation.PlanStep, stdout, stderr io.Writer) error {
		if opts.JSON {
			return runValidationStepCommand(ctx, appRoot, cfg, step, stdout, stderr, runCommand)
		}
		var out, errOut bytes.Buffer
		err := runValidationStepCommand(ctx, appRoot, cfg, step, &out, &errOut, runCommand)
		_, _ = stdout.Write(out.Bytes())
		_, _ = stderr.Write(errOut.Bytes())
		echoMu.Lock()
		defer echoMu.Unlock()
		_, _ = os.Stdout.Write(out.Bytes())
		_, _ = os.Stderr.Write(errOut.Bytes())
		return err
	}
	writeArtifacts := func(step validation.PlanStep, stdout, stderr []byte) ([]validation.OutputArtifact, []validation.Diagnostic) {
		return writeValidationOutputArtifacts(artifactCtx, step, stdout, stderr)
	}
	observation := newValidationObservation(appRoot, cfg, plan, opts, artifactCtx)
	result := validationResultResponseFrom(validation.ExecutePlan(ctx, plan, validation.DefaultParallelism(), run, writeArtifacts))
	result.Provenance = observation.Provenance
	result.Run, result.Plan, result.DryRun = observation.Run, observation.Plan, observation.DryRun
	result.SelectedSteps, result.OmittedSteps, result.UnknownStages = observation.SelectedSteps, observation.OmittedSteps, observation.UnknownStages
	completeValidationObservation(appRoot, &result)
	return result
}

func validationResultResponseFrom(result validation.Result) validationResultResponse {
	resp := validationResultResponse{
		cliPayloadIdentity: newCLIPayloadIdentity(validationResultKind),
		OK:                 result.OK,
		GeneratedAt:        result.GeneratedAt,
		App:                result.App,
		Profile:            result.Profile,
		Selection:          result.Selection,
		Steps:              make([]validationResultStep, 0, len(result.Steps)),
		Artifacts:          result.Artifacts,
		Diagnostics:        result.Diagnostics,
		NextActions:        result.NextActions,
	}
	for _, step := range result.Steps {
		resp.Steps = append(resp.Steps, validationResultStepFrom(step))
	}
	return resp
}

func validationResultStepFrom(step validation.StepResult) validationResultStep {
	evidence := newHarnessEvidence(step.Command, step.CWD, step.Started)
	var artifacts []harnessEvidenceArtifact
	for _, artifact := range step.Artifacts {
		artifacts = append(artifacts, harnessEvidenceArtifact{Name: artifact.Name, Path: artifact.Path})
	}
	finalizeHarnessEvidence(&evidence, step.ExecutionDuration, step.OK, step.Stdout, step.Stderr, exitCodeFromError(step.Err), artifacts)
	return validationResultStep{
		ID:         step.ID,
		Name:       step.Name,
		Kind:       step.Kind,
		Profile:    step.Profile,
		OK:         step.OK,
		DurationMS: step.Duration.Milliseconds(), Outcome: validationStepOutcome(step), ExecutionMS: step.ExecutionDuration.Milliseconds(), ArtifactMS: step.ArtifactDuration.Milliseconds(),
		Evidence: &evidence,
		Error:    step.Error,
	}
}

func runValidationStepCommand(ctx context.Context, appRoot string, cfg appcfg.Config, step validation.PlanStep, stdout, stderr io.Writer, runCommand scriptCommandRunner) error {
	ref := validation.ParseStepRef(step.Name)
	if step.Kind == "command" {
		if len(step.Command) == 0 {
			return fmt.Errorf("validation command has no executable")
		}
		command := applyLinkedFrameworkGoCommand(appRoot, step.CWD, step.Command)
		cmd := commandTreeContext(ctx, command[0], command[1:]...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = step.CWD, stdout, stderr
		overrides := make([]string, 0, len(step.Env))
		for _, key := range sortedMapKeys(step.Env) {
			overrides = append(overrides, key+"="+step.Env[key])
		}
		cmd.Env = envWithOverrides(envpolicy.Environ(), overrides...)
		if runCommand != nil {
			return runCommand(cmd)
		}
		return cmd.Run()
	}
	switch ref.Kind {
	case "task":
		return runValidationTask(ctx, appRoot, cfg, ref.Name, nil, stdout, stderr, step.Env, runCommand)
	case "builtin":
		if ref.Name == "check" {
			return runSceneryCheck(ctx, stdout, []string{"--app-root", appRoot, "-o", "json"})
		}
	}
	return fmt.Errorf("unsupported validation step %q", step.Name)
}

func runValidationTask(ctx context.Context, appRoot string, cfg appcfg.Config, target string, stack []string, stdout, stderr io.Writer, envOverlay map[string]string, runCommand scriptCommandRunner) error {
	if _, err := taskTargetKind(target); err != nil {
		return err
	}
	return runSceneryScript(ctx, scriptOptions{
		AppRoot:    appRoot,
		EnvOverlay: envOverlay,
		Target:     target,
		Stdout:     stdout,
		Stderr:     stderr,
		Stdin:      os.Stdin,
		RunCommand: runCommand,
	})
}

func newValidationArtifactContext(root string, enabled bool) validationArtifactContext {
	return validationArtifactContext{
		Root:    root,
		Enabled: enabled,
		RunID:   time.Now().UTC().Format("20060102T150405.000000000Z"),
	}
}

// writeValidationOutputArtifacts names files by step ID, which is unique within
// a plan, so concurrently finishing steps never share an artifact path.
func writeValidationOutputArtifacts(ctx validationArtifactContext, step validation.PlanStep, stdout, stderr []byte) ([]validation.OutputArtifact, []validation.Diagnostic) {
	if !ctx.Enabled {
		return nil, nil
	}
	stepName := step.Name
	var artifacts []validation.OutputArtifact
	var diags []validation.Diagnostic
	write := func(kind string, data []byte) {
		if len(data) == 0 {
			return
		}
		name := sanitizeHarnessArtifactName(firstNonEmpty(step.ID, stepName) + " " + kind)
		filename := sanitizeHarnessArtifactFilename(name + "." + kind + ".txt")
		rel := filepath.ToSlash(filepath.Join(".scenery", "harness", "validation", "artifacts", ctx.RunID, filename))
		abs := filepath.Join(ctx.Root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			diags = append(diags, validation.Diagnostic(formatArtifactWriteError(stepName, err)))
			return
		}
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			diags = append(diags, validation.Diagnostic(formatArtifactWriteError(stepName, err)))
			return
		}
		artifacts = append(artifacts, validation.OutputArtifact{Name: name, Path: rel})
	}
	write("stdout", stdout)
	write("stderr", stderr)
	return artifacts, diags
}

func writeValidationText(stdout io.Writer, result validationResultResponse) error {
	_, _ = fmt.Fprintf(stdout, "profile %s\n", result.Profile)
	for _, step := range result.Steps {
		status := "ok"
		if step.Outcome == "canceled" {
			status = "stop"
		} else if !step.OK {
			status = "fail"
		}
		_, _ = fmt.Fprintf(stdout, "  %-4s %-28s %.1fs\n", status, step.Name, float64(step.DurationMS)/1000)
	}
	writeValidationCoverage(stdout, result.Selection)
	if result.OK {
		_, _ = fmt.Fprintln(stdout, "\nvalidation ok")
		return nil
	}
	for _, failed := range result.Steps {
		if failed.OK || failed.Outcome == "canceled" {
			continue
		}
		_, _ = fmt.Fprintf(stdout, "\nfailed: %s\n", failed.Name)
		if failed.Evidence != nil && failed.Evidence.ReproCommand != "" {
			_, _ = fmt.Fprintf(stdout, "repro: %s\n", failed.Evidence.ReproCommand)
		}
		if failed.Evidence != nil {
			for _, artifact := range failed.Evidence.Artifacts {
				_, _ = fmt.Fprintf(stdout, "artifact: %s\n", artifact.Path)
			}
		}
	}
	for _, action := range result.NextActions {
		_, _ = fmt.Fprintln(stdout, "next: "+action)
	}
	return nil
}

func writeValidationCoverage(stdout io.Writer, selection validation.Selection) {
	for _, path := range selection.Coverage {
		_, _ = fmt.Fprintf(stdout, "coverage %s\t%s\t%s\n", path.Status, path.Path, path.Reason)
	}
	for _, suggestion := range selection.SuggestedProfiles {
		_, _ = fmt.Fprintf(stdout, "suggested profile %s for %q: %s\n", suggestion.Name, suggestion.Paths, suggestion.Guidance)
	}
}
