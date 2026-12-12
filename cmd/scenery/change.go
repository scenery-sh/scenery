package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/contractchange"
	"scenery.sh/internal/contractproof"
	"scenery.sh/internal/evolution"
	"scenery.sh/internal/generate"
	"scenery.sh/internal/graph"
)

const changeResultPayloadKind = "scenery.change.result"

// changeReport is the `scenery change` payload: what changed in the effective
// contract since a baseline, who is affected, and which mechanical work
// (regeneration, bound fixture retypes) is planned or was applied.
type changeReport struct {
	cliPayloadIdentity
	OK                       bool                                `json:"ok"`
	Mode                     string                              `json:"mode"` // preview | fix
	AppRoot                  string                              `json:"app_root"`
	BaselineRef              string                              `json:"baseline_ref"`
	BaselineCommit           string                              `json:"baseline_commit,omitempty"`
	BaselineContractRevision string                              `json:"baseline_contract_revision"`
	CurrentContractRevision  string                              `json:"current_contract_revision"`
	Changes                  []contractchange.Change             `json:"changes"`
	Impacts                  []changeImpact                      `json:"impacts"`
	RollingUpgrade           *contractproof.RollingUpgradeReport `json:"rolling_upgrade"`
	Actions                  []contractchange.Action             `json:"actions"`
	Refusals                 []contractchange.Refusal            `json:"refusals"`
	Applied                  bool                                `json:"applied"`
}

// changeImpact lists the static consumers of one changed operation or type.
type changeImpact struct {
	Subject string           `json:"subject"`
	Kind    string           `json:"kind"` // operation | type
	Paths   []string         `json:"paths,omitempty"`
	Handler *changeLocation  `json:"handler,omitempty"`
	Callers []agentUsageEdge `json:"callers"`
}

type changeLocation struct {
	Method   string `json:"method,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Location string `json:"location,omitempty"`
}

type changeOptions struct {
	AppRoot string
	Against string
	Fix     bool
	Output  string
	Quiet   bool
}

func changeCommand(args []string) error {
	return runSceneryChange(context.Background(), os.Stdout, args)
}

func parseChangeArgs(args []string) (changeOptions, error) {
	opts := changeOptions{Output: "human"}
	flags := newCLIFlagSet("change")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Against, "against", "", "")
	flags.BoolVar(&opts.Fix, "fix", false, "")
	flags.StringVar(&opts.Output, "o", opts.Output, "")
	flags.BoolVar(&opts.Quiet, "quiet", false, "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return changeOptions{}, err
	}
	if len(positionals) > 0 {
		return changeOptions{}, usageErrorf("unexpected argument %q", positionals[0])
	}
	if err := validateContractOutput(opts.Output); err != nil {
		return changeOptions{}, err
	}
	opts.Against = strings.TrimSpace(opts.Against)
	if opts.Against == "" {
		return changeOptions{}, usageErrorf("usage: scenery change --against <ref> [--fix] [-o human|json]")
	}
	return opts, nil
}

func runSceneryChange(ctx context.Context, stdout io.Writer, args []string) error {
	opts, err := parseChangeArgs(args)
	if err != nil {
		return err
	}
	root, err := findContractRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	if canonical, evalErr := filepath.EvalSymlinks(root); evalErr == nil {
		root = canonical
	}
	current, err := compileForContractCheck(ctx, root)
	if err != nil {
		return err
	}
	if !current.Valid() {
		return writeContractResult(stdout, opts.Output, opts.Quiet, current, map[string]any{
			"contract_status": current.ContractStatus, "implementation_status": current.ImplementationStatus,
		})
	}

	report, err := planContractChange(ctx, root, current, opts.Against)
	if err != nil {
		return err
	}
	if opts.Fix {
		report.Mode = "fix"
		if fixErr := applyContractChange(ctx, root, current, &report); fixErr != nil {
			report.OK = false
			if writeErr := writeChangeReport(stdout, opts, current, report, fixErr); writeErr != nil {
				return writeErr
			}
			if opts.Output == "json" {
				return &silentCLIError{err: fixErr, code: cliExitCode(fixErr)}
			}
			return fixErr
		}
	}
	return writeChangeReport(stdout, opts, current, report, nil)
}

// planContractChange computes the no-write preview against ref.
func planContractChange(ctx context.Context, root string, current *compiler.Result, ref string) (changeReport, error) {
	baselineRoot, commit, cleanup, err := materializeBaselineRoot(ctx, root, ref)
	if err != nil {
		return changeReport{}, err
	}
	defer cleanup()
	baseline, err := compileForContractCheck(ctx, baselineRoot)
	if err != nil {
		return changeReport{}, fmt.Errorf("failed_precondition: compile baseline %q: %w", ref, err)
	}
	if !baseline.Valid() {
		return changeReport{}, fmt.Errorf("failed_precondition: baseline %q does not compile cleanly (%s)", ref, firstCompilerDiagnostic(baseline.Diagnostics))
	}
	baseEffective, err := baseline.ManifestForView("effective")
	if err != nil {
		return changeReport{}, fmt.Errorf("failed_precondition: baseline effective view: %w", err)
	}
	currEffective, err := current.ManifestForView("effective")
	if err != nil {
		return changeReport{}, fmt.Errorf("failed_precondition: current effective view: %w", err)
	}

	report := changeReport{
		cliPayloadIdentity: newCLIPayloadIdentity(changeResultPayloadKind),
		OK:                 true, Mode: "preview", AppRoot: root, BaselineRef: ref, BaselineCommit: commit,
		BaselineContractRevision: baseline.Manifest.ContractRevision,
		CurrentContractRevision:  current.Manifest.ContractRevision,
		Actions:                  []contractchange.Action{}, Refusals: []contractchange.Refusal{},
	}
	report.Changes = contractchange.Diff(baseEffective, currEffective)

	rolling, err := contractproof.VerifyRollingUpgrade(
		contractproof.RollingUpgradeSnapshot{
			Ref: ref, Commit: commit, Manifest: baseline.Manifest, FrameworkResources: baseline.FrameworkResources,
			HTTPRevisions: baseline.HTTPSurfaceRevisions, OpenAPIRevisions: baseline.OpenAPIRevisions,
			Migrations: collectWorkspaceMigrations(baselineRoot, baseline),
		},
		contractproof.RollingUpgradeSnapshot{
			Ref: "working-tree", Manifest: current.Manifest, FrameworkResources: current.FrameworkResources,
			HTTPRevisions: current.HTTPSurfaceRevisions, OpenAPIRevisions: current.OpenAPIRevisions,
			Migrations: collectWorkspaceMigrations(root, current),
		},
	)
	if err != nil {
		return changeReport{}, err
	}
	report.RollingUpgrade = &rolling
	report.Impacts = changeImpacts(root, current, report.Changes)

	// Managed generation drift: preview only, the snapshot is never written here.
	// Check mode reports drift as a "stale" error together with the paths.
	regen, genErr := generate.GenerateSnapshotWithContext(ctx, current, "", true)
	if errors.Is(genErr, generate.ErrStaleArtifacts) {
		genErr = nil
	}
	if genErr != nil {
		report.Refusals = append(report.Refusals, contractchange.Refusal{Rule: "generation_failed", Message: genErr.Error()})
	} else {
		changed := append([]string(nil), regen.Changed...)
		sort.Strings(changed)
		for _, path := range changed {
			report.Actions = append(report.Actions, contractchange.Action{Kind: contractchange.ActionRegenerate, Path: relativeChangePath(root, path), Status: contractchange.StatusPlanned})
		}
	}

	fixtures, err := contractchange.DiscoverFixtures(root)
	if err != nil {
		return changeReport{}, fmt.Errorf("failed_precondition: discover fixtures: %w", err)
	}
	actions, refusals := contractchange.PlanFixtureMigrations(baseEffective, currEffective, report.Changes, fixtures)
	report.Actions = append(report.Actions, actions...)
	report.Refusals = append(report.Refusals, refusals...)
	return report, nil
}

// applyContractChange performs the planned actions. It writes nothing when
// any refusal exists or the compiled snapshot no longer matches the tree.
func applyContractChange(ctx context.Context, root string, current *compiler.Result, report *changeReport) error {
	if len(report.Refusals) > 0 {
		return fmt.Errorf("failed_precondition: %d item(s) cannot be migrated safely; nothing was written (first: %s)", len(report.Refusals), describeRefusal(report.Refusals[0]))
	}
	unchanged, err := compiler.SnapshotUnchanged(current)
	if err != nil {
		return err
	}
	if !unchanged {
		return fmt.Errorf("revision_conflict: the workspace changed while planning; nothing was written, rerun scenery change")
	}
	var edits []evolution.SourceEdit
	regenerate := false
	for _, action := range report.Actions {
		switch action.Kind {
		case contractchange.ActionRegenerate:
			regenerate = true
		case contractchange.ActionFixtureRetype:
			edits = append(edits, evolution.SourceEdit{Path: action.Path, BeforeDigest: action.BeforeDigest, BeforeExists: true, AfterExists: true, After: action.After, Mode: action.Mode})
		}
	}
	if regenerate {
		// Generation publishes through its own guarded workspace transaction and
		// re-validates this exact snapshot before replacing managed files.
		if _, err := generate.GenerateSnapshotWithContext(ctx, current, "", false); err != nil {
			return fmt.Errorf("failed_precondition: regenerate managed files: %w", err)
		}
		markChangeActions(report, contractchange.ActionRegenerate)
		report.Applied = true
	}
	if len(edits) > 0 {
		validate := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			unchanged, err := compiler.SnapshotUnchangedDuringChangeTransaction(current)
			if err != nil {
				return err
			}
			if !unchanged {
				return fmt.Errorf("the workspace changed while staging fixtures")
			}
			return ctx.Err()
		}
		if err := evolution.ApplySourceEdits(root, edits, validate); err != nil {
			if regenerate {
				return fmt.Errorf("revision_conflict: managed files were regenerated but fixture migration was aborted: %w", err)
			}
			return fmt.Errorf("revision_conflict: fixture migration aborted: %w", err)
		}
		markChangeActions(report, contractchange.ActionFixtureRetype)
	}
	report.Applied = regenerate || len(edits) > 0
	return nil
}

func markChangeActions(report *changeReport, kind string) {
	for i := range report.Actions {
		if report.Actions[i].Kind == kind {
			report.Actions[i].Status = contractchange.StatusApplied
		}
	}
}

func describeRefusal(r contractchange.Refusal) string {
	where := r.Path
	if r.Pointer != "" {
		where += "#" + r.Pointer
	}
	if where == "" {
		return r.Rule + ": " + r.Message
	}
	return where + ": " + r.Rule + ": " + r.Message
}

func relativeChangePath(root, path string) string {
	if !filepath.IsAbs(path) {
		return filepath.ToSlash(path)
	}
	if rel, err := filepath.Rel(root, path); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(path)
}

// changeImpacts resolves the static consumers (generated clients, frontend
// call sites, service clients, MCP capabilities, ...) and handlers of every
// operation and named type a change reaches.
func changeImpacts(root string, current *compiler.Result, changes []contractchange.Change) []changeImpact {
	g, ok := partialOrFullGraph(current)
	if !ok {
		return []changeImpact{}
	}
	opPaths := map[string][]string{}
	types := map[string]bool{}
	for _, c := range changes {
		if _, exists := g.resources[c.Resource]; !exists {
			continue // removed in current: no current consumers to locate
		}
		if c.ResourceKind == "operation" {
			opPaths[c.Resource] = appendUniqueString(opPaths[c.Resource], c.Member)
			continue
		}
		types[c.Resource] = true
		for _, effect := range c.Operations {
			if _, exists := g.resources[effect.Operation]; exists {
				opPaths[effect.Operation] = appendUniqueString(opPaths[effect.Operation], effect.Path)
			}
		}
	}
	targets := map[string]bool{}
	for addr := range opPaths {
		targets[addr] = true
	}
	for addr := range types {
		targets[addr] = true
	}
	if len(targets) == 0 {
		return []changeImpact{}
	}
	var cfg appcfg.Config
	if _, loaded, err := appcfg.DiscoverRoot(root); err == nil {
		cfg = loaded
	}
	blast := g.buildBlastRadiusFor(cfg, targets)

	modules, _ := g.modules()
	symbols := map[string]moduleSymbolIndex{}
	handlerFor := func(op graph.Resource) *changeLocation {
		idx, cached := symbols[op.Module]
		if !cached {
			for _, m := range modules {
				if m.Name == op.Module {
					idx = g.buildModuleSymbolIndex(m.Directory, m.Name, m.Runtime)
				}
			}
			symbols[op.Module] = idx
		}
		handler := g.operationHandlerContext(op, idx)
		if !handler.Found {
			return nil
		}
		return &changeLocation{Method: handler.Method, File: handler.File, Line: handler.Line, Location: handler.Location}
	}

	impacts := []changeImpact{}
	for _, addr := range sortedKeysOf(opPaths) {
		paths := opPaths[addr]
		sort.Strings(paths)
		impact := changeImpact{Subject: addr, Kind: "operation", Paths: nonEmptyStrings(paths), Handler: handlerFor(g.resources[addr]), Callers: blast[addr]}
		if impact.Callers == nil {
			impact.Callers = []agentUsageEdge{}
		}
		impacts = append(impacts, impact)
	}
	for _, addr := range sortedKeysOf(types) {
		callers := blast[addr]
		if callers == nil {
			callers = []agentUsageEdge{}
		}
		impacts = append(impacts, changeImpact{Subject: addr, Kind: "type", Callers: callers})
	}
	return impacts
}

func appendUniqueString(list []string, value string) []string {
	for _, existing := range list {
		if existing == value {
			return list
		}
	}
	return append(list, value)
}

func nonEmptyStrings(values []string) []string {
	out := values[:0:0]
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func sortedKeysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func writeChangeReport(stdout io.Writer, opts changeOptions, current *compiler.Result, report changeReport, failure error) error {
	if opts.Output == "json" {
		diagnostics := []graph.Diagnostic{}
		if failure != nil {
			diagnostics = append(diagnostics, cliErrorDiagnostic(failure))
		}
		env := newCLIEnvelope(report.OK, report, diagnostics)
		env.WorkspaceRevision = current.WorkspaceRevision
		env.ContractRevision = current.Manifest.ContractRevision
		if err := json.NewEncoder(stdout).Encode(env); err != nil {
			return &codedCLIError{err: fmt.Errorf("internal: encode change output: %w", err), code: 10}
		}
		return nil
	}
	if opts.Quiet && report.OK {
		return nil
	}
	w := stdout
	_, _ = fmt.Fprintf(w, "scenery change: %d effective change(s) against %s\n", len(report.Changes), report.BaselineRef)
	for _, c := range report.Changes {
		_, _ = fmt.Fprintf(w, "  %s\n", c.Summary)
		for _, effect := range c.Operations {
			_, _ = fmt.Fprintf(w, "    affects %s at %s\n", effect.Operation, effect.Path)
		}
	}
	for _, impact := range report.Impacts {
		if impact.Handler == nil && len(impact.Callers) == 0 {
			continue
		}
		_, _ = fmt.Fprintf(w, "  impacted %s %s\n", impact.Kind, impact.Subject)
		if h := impact.Handler; h != nil && h.Location != "" {
			_, _ = fmt.Fprintf(w, "    handler %s (%s)\n", h.Method, h.Location)
		}
		for _, caller := range impact.Callers {
			location := caller.Location
			if location == "" {
				location = caller.Consumer
			}
			_, _ = fmt.Fprintf(w, "    %s %s\n", caller.Kind, location)
		}
	}
	if r := report.RollingUpgrade; r != nil && !r.OK {
		_, _ = fmt.Fprintf(w, "  rolling-upgrade risk: %d error(s); see scenery verify --against %s\n", r.Summary.Errors, report.BaselineRef)
	}
	for _, action := range report.Actions {
		_, _ = fmt.Fprintf(w, "  %s %s %s\n", action.Status, action.Kind, action.Path)
		for _, edit := range action.Edits {
			_, _ = fmt.Fprintf(w, "    %s: %s -> %s\n", edit.Pointer, edit.Before, edit.After)
		}
	}
	for _, refusal := range report.Refusals {
		_, _ = fmt.Fprintf(w, "  refused %s\n", describeRefusal(refusal))
	}
	if report.Mode == "preview" && len(report.Actions) > 0 {
		_, _ = fmt.Fprintln(w, "scenery change: preview only; rerun with --fix to apply")
	}
	return nil
}
