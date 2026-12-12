package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"scenery.sh/internal/app"
	"scenery.sh/internal/build"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/contractagent"
	"scenery.sh/internal/contractproof"
	"scenery.sh/internal/generate"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/scn"
)

type contractOptions struct {
	AppRoot        string
	Output         string
	View           string
	Check          bool
	NonInteractive bool
	Quiet          bool
}

func runContractGenerate(stdout io.Writer, args []string) error {
	opts := contractOptions{Output: "human"}
	var target string
	flags := newCLIFlagSet("generate")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Output, "o", opts.Output, "")
	flags.StringVar(&target, "target", "", "")
	flags.BoolVar(&opts.Check, "check", false, "")
	flags.BoolVar(&opts.NonInteractive, "non-interactive", false, "")
	flags.BoolVar(&opts.Quiet, "quiet", false, "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return err
	}
	if err := validateContractOutput(opts.Output); err != nil {
		return err
	}
	if len(positionals) > 0 {
		return fmt.Errorf("invalid_request: unexpected argument %q", positionals[0])
	}
	if target != "" && target != "contracts" && !strings.HasPrefix(target, "typescript_client.") {
		return fmt.Errorf("invalid_request: unknown generation target %q; use contracts or typescript_client.<name>", target)
	}
	root, err := findContractRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	var result generate.GenerateResult
	var generateErr error
	if strings.HasPrefix(target, "typescript_client.") {
		result, generateErr = generate.GenerateTypeScriptClients(root, target, opts.Check)
	} else if target == "" {
		result, generateErr = generate.GenerateAll(root, opts.Check)
	} else {
		result, generateErr = generate.GenerateGoContracts(root, opts.Check)
	}
	compilation := result.Compilation
	coverage := generate.ClientCoverageFor(compilation, target)
	if target == "contracts" {
		coverage = []generate.ClientCoverage{}
	}
	var generateDiagnostic graph.Diagnostic
	if generateErr != nil {
		code := "SCN6207"
		if strings.HasPrefix(generateErr.Error(), "revision_conflict:") {
			code = "SCN8002"
		}
		if opts.Check && len(result.Changed) > 0 {
			code = "SCN6204"
		}
		generateDiagnostic = graph.Diagnostic{Code: code, Severity: "error", Message: generateErr.Error()}
	}
	wroteJSON := false
	if opts.Output == "json" {
		envelope := newCLIEnvelope(generateErr == nil, map[string]any{"target": target, "generation": result, "clients": coverage}, nil)
		if compilation != nil {
			envelope.WorkspaceRevision = compilation.WorkspaceRevision
			if compilation.Manifest != nil {
				envelope.ContractRevision = compilation.Manifest.ContractRevision
			}
			if len(compilation.ImplementationRevisions) > 0 {
				envelope.ImplementationRevision = compilation.ImplementationRevisions
			}
			envelope.Diagnostics = append(envelope.Diagnostics, compilation.Diagnostics...)
		}
		if generateErr != nil {
			envelope.Diagnostics = append(envelope.Diagnostics, generateDiagnostic)
		}
		if encodeErr := json.NewEncoder(stdout).Encode(envelope); encodeErr != nil {
			return &codedCLIError{err: fmt.Errorf("internal: encode generate output: %w", encodeErr), code: 10}
		}
		wroteJSON = true
	}
	if generateErr != nil {
		if opts.Check && len(result.Changed) > 0 {
			stale := findingsDiagnosticError(generateErr, generateDiagnostic)
			if wroteJSON {
				return &silentCLIError{err: stale, code: 1}
			}
			return stale
		}
		if wroteJSON {
			// Telemetry records the diagnostic this command rendered.
			code := cliExitCode(generateErr)
			return &silentCLIError{err: &cliDiagnosticError{err: generateErr, code: code, diagnostic: generateDiagnostic}, code: code}
		}
		return generateErr
	}
	if opts.Output == "human" && !opts.Quiet {
		for _, client := range coverage {
			_, _ = fmt.Fprintf(stdout, "scenery: %s: %d HTTP bindings\n", client.Target, client.Bindings)
			if client.Message != "" {
				_, _ = fmt.Fprintln(stdout, "scenery: warning: "+client.Message)
			}
		}
		if len(result.Changed) == 0 {
			_, _ = fmt.Fprintln(stdout, "scenery: generated contracts are current")
		} else {
			_, _ = fmt.Fprintln(stdout, strings.Join(result.Changed, "\n"))
		}
	}
	return nil
}

func parseContractOptions(name string, args []string) (contractOptions, []string, error) {
	opts := contractOptions{Output: "human", View: "expanded"}
	flags := newCLIFlagSet(name)
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Output, "o", opts.Output, "")
	flags.StringVar(&opts.View, "view", opts.View, "")
	flags.BoolVar(&opts.Check, "check", false, "")
	flags.BoolVar(&opts.NonInteractive, "non-interactive", false, "")
	flags.BoolVar(&opts.Quiet, "quiet", false, "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return contractOptions{}, nil, err
	}
	if err := validateContractOutput(opts.Output); err != nil {
		return contractOptions{}, nil, err
	}
	if opts.View != "source" && opts.View != "effective" && opts.View != "expanded" {
		return contractOptions{}, nil, fmt.Errorf("invalid_request: unsupported graph view %q", opts.View)
	}
	return opts, positionals, nil
}

func validateContractOutput(output string) error {
	if output != "human" && output != "json" {
		return fmt.Errorf("invalid_request: unsupported output %q; use human or json", output)
	}
	return nil
}

func findContractRoot(value string) (string, error) {
	start := value
	if start == "" {
		start = "."
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if pathExistsLocal(filepath.Join(abs, scn.AppFilename)) {
			return abs, nil
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", usageErrorf("no %s found from %s; run inside a Scenery app or pass --app-root <path>", scn.AppFilename, start)
		}
		abs = parent
	}
}

var compileForContractCheck = compiler.CompileUnvalidatedContext

func runContractCheck(stdout io.Writer, args []string) error {
	return runContractCheckContext(context.Background(), stdout, args)
}

func runContractCheckContext(ctx context.Context, stdout io.Writer, args []string) (err error) {
	opts := contractOptions{Output: "human", View: "expanded"}
	var against string
	var fix bool
	flags := newCLIFlagSet("check")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Output, "o", opts.Output, "")
	flags.StringVar(&opts.View, "view", opts.View, "")
	flags.BoolVar(&opts.Check, "check", false, "")
	flags.BoolVar(&fix, "fix", false, "")
	flags.BoolVar(&opts.NonInteractive, "non-interactive", false, "")
	flags.BoolVar(&opts.Quiet, "quiet", false, "")
	flags.StringVar(&against, "against", "", "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return err
	}
	if fix && opts.Check {
		return usageErrorf("--fix and --check cannot be combined")
	}
	if err := validateContractOutput(opts.Output); err != nil {
		return err
	}
	if opts.View != "source" && opts.View != "effective" && opts.View != "expanded" {
		return fmt.Errorf("invalid_request: unsupported graph view %q", opts.View)
	}
	if cliFlagSet(flags, "against") {
		against = strings.TrimSpace(against)
		if against == "" {
			return usageErrorf("--against must not be empty")
		}
	}
	if len(positionals) > 0 {
		return usageErrorf("unexpected argument %q", positionals[0])
	}
	root, err := findContractRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	pinned, err := app.ReadFrameworkVersion(root)
	if err != nil {
		return &codedCLIError{err: err, code: 3}
	}
	if err := build.VerifyPrebuiltFramework(root, pinned, runningFrameworkVersion()); err != nil {
		return &codedCLIError{err: err, code: 3}
	}
	// Validation profiles, harnesses and scaffolds call this function too.
	// Only a directly invoked check may opt into development auto-refresh.
	mode := checkMode(opts.Check, fix)
	if mode == "development" && ctx.Value(checkTelemetryKey{}) == nil {
		mode = "read_only"
	}
	// Development mode is --fix chosen by an explicit development purpose:
	// stale managed artifacts are refreshed and remaining problems reported.
	refresh := mode == "fix" || mode == "development"
	rec := newCheckRecorder(mode)
	var result *compiler.Result
	defer func() {
		outcome := "error"
		if err == nil && (rec.detail.Cache == "hit" || result != nil && result.Valid()) {
			outcome = "valid"
		} else if result != nil && !result.Valid() {
			outcome = "invalid"
		}
		rec.finish(ctx, outcome)
	}()
	if against == "" {
		done := rec.phase("cache_lookup")
		cached, ok, reason := tryCheckCacheHitDetailed(root, pinned)
		done()
		rec.cacheOutcome(ok, reason)
		if ok {
			return writeCachedCheckResult(stdout, opts.Output, opts.Quiet, cached)
		}
	} else {
		rec.detail.Cache = "bypass"
	}
	done := rec.phase("compile")
	result, err = compileForContractCheck(ctx, root)
	done()
	rec.detail.Compilations++
	if err != nil {
		return err
	}
	var fixedFiles []string
	if refresh && result.Valid() {
		// Generate from this compilation: the generator revalidates the
		// snapshot before publishing, so a second compile adds nothing.
		done := rec.phase("generate")
		genResult, genErr := generate.GenerateFromCompilationContext(ctx, result, "", false)
		done()
		if genErr != nil {
			code := "SCN6207"
			if strings.HasPrefix(genErr.Error(), "revision_conflict:") {
				code = "SCN8002"
			}
			result.ImplementationStatus = "invalid"
			result.Diagnostics = append(result.Diagnostics, graph.Diagnostic{Code: code, Severity: "error", Message: genErr.Error()})
		} else if len(genResult.Changed) > 0 {
			fixedFiles = append([]string(nil), genResult.Changed...)
			sort.Strings(fixedFiles)
			rec.detail.RefreshedFiles = len(fixedFiles)
			// Published artifacts change the workspace revision, so the
			// implementation check needs a compilation that includes them.
			done := rec.phase("recompile")
			result, err = compileForContractCheck(ctx, root)
			done()
			rec.detail.Compilations++
			if err != nil {
				return err
			}
		}
	}
	var verifiedOutputs map[string]string
	if result.Valid() {
		done := rec.phase("implementation_check")
		stats := generate.TrackGoVerify(result)
		check := generate.Check(result)
		generate.ApplyCheck(result, check)
		verifiedOutputs = check.VerifiedOutputs
		rec.goVerification(stats())
		done()
	}
	if result.Valid() {
		done := rec.phase("worker_bundle")
		_, bundleErr := buildWorkerBundle(ctx, result, "development", "", true)
		done()
		if bundleErr != nil {
			result.ImplementationStatus = "invalid"
			result.Diagnostics = append(result.Diagnostics, workerCheckDiagnostic(result, bundleErr))
		} else {
			result.ImplementationStatus = "valid"
		}
	}
	var rollingReport *contractproof.RollingUpgradeReport
	if against != "" && result.Manifest != nil && result.ContractStatus == "valid" {
		done := rec.phase("rolling_upgrade")
		report, proofErr := runRollingUpgradeProof(ctx, root, result, against)
		done()
		if proofErr != nil {
			return proofErr
		}
		rollingReport = &report
		result.Diagnostics = append(result.Diagnostics, report.Diagnostics()...)
	}
	// check is a validation gate: it reports statuses, revisions, and a
	// compact manifest summary. The full graph stays on `scenery compile`.
	data := map[string]any{"contract_status": result.ContractStatus, "implementation_status": result.ImplementationStatus, "manifest_summary": contractManifestSummary(result.Manifest), "http_surface_revision": result.HTTPSurfaceRevisions, "openapi_revision": result.OpenAPIRevisions}
	if result.PartialGraph != nil {
		data["partial_graph"] = result.PartialGraph
	}
	if rollingReport != nil {
		data["rolling_upgrade"] = rollingReport
	}
	if len(fixedFiles) > 0 {
		data["fixed_files"] = fixedFiles
	}
	if err := writeSourceResult(stdout, opts.Output, opts.Quiet, result, data); err != nil {
		return err
	}
	if len(fixedFiles) > 0 && opts.Output == "human" && !opts.Quiet {
		_, _ = fmt.Fprintf(stdout, "scenery: regenerated %d stale file(s)\n", len(fixedFiles))
	}
	if rollingReport != nil && opts.Output == "human" && !opts.Quiet {
		_, _ = fmt.Fprintf(stdout, "scenery: rolling-upgrade ok against %s (%d durable, %d gateways/%d ops, %d migrations, %d warnings)\n",
			rollingReport.BaselineRef, rollingReport.Summary.DurableExecutionsChecked, rollingReport.Summary.OpenAPIGatewaysChecked, rollingReport.Summary.OpenAPIOperationsChecked, rollingReport.Summary.SQLMigrationsChecked, rollingReport.Summary.Warnings)
		for _, f := range rollingReport.Findings {
			if f.Severity == "warning" {
				_, _ = fmt.Fprintf(stdout, "scenery: warning: %s (%s): %s\n", f.Code, f.Subject, f.Message)
			}
		}
	}
	if result.Valid() && against == "" {
		done := rec.phase("cache_record")
		recordCheckCache(root, pinned, result, verifiedOutputs)
		done()
	}
	return nil
}

func contractManifestSummary(manifest *graph.Manifest) map[string]any {
	if manifest == nil {
		return nil
	}
	byKind := map[string]int{}
	for _, resource := range manifest.Resources {
		byKind[resource.Kind]++
	}
	return map[string]any{
		"application":       manifest.Application,
		"resources":         len(manifest.Resources),
		"resources_by_kind": byKind,
	}
}

func runContractCompile(stdout io.Writer, args []string) error {
	opts, positionals, err := parseContractOptions("compile", args)
	if err != nil {
		return err
	}
	if len(positionals) > 0 {
		return usageErrorf("unexpected argument %q", positionals[0])
	}
	result, err := compileContractRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	manifest := result.Manifest
	if result.Valid() {
		manifest, err = result.ManifestForView(opts.View)
		if err != nil {
			return err
		}
	}
	data := map[string]any{"contract_status": result.ContractStatus, "implementation_status": result.ImplementationStatus, "view": opts.View, "manifest": manifest}
	if result.PartialGraph != nil {
		data["partial_graph"] = result.PartialGraph
	}
	return writeSourceResult(stdout, opts.Output, opts.Quiet, result, data)
}

func runContractSchema(stdout io.Writer, args []string) error {
	opts, positionals, err := parseContractOptions("schema", args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usageErrorf("usage: scenery schema <kind>")
	}
	schema, ok := contractagent.AgentSchema(positionals[0])
	if !ok {
		qualified := "scenery." + positionals[0]
		if _, found := contractagent.AgentSchema(qualified); found {
			return fmt.Errorf("invalid_request: schema %q not found; use scenery schema %s -o json", positionals[0], qualified)
		}
		return fmt.Errorf("schema %q not found", positionals[0])
	}
	if opts.Output == "json" {
		return json.NewEncoder(stdout).Encode(newCLIEnvelope(true, schema, nil))
	}
	b, _ := json.MarshalIndent(schema, "", "  ")
	if opts.Quiet {
		return nil
	}
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}

func runContractFmt(stdout io.Writer, args []string) error {
	opts, positionals, err := parseContractOptions("fmt", args)
	if err != nil {
		return err
	}
	root, err := findContractRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	result, formatErr := scn.FormatPaths(root, positionals, opts.Check)
	var formatDiagnostic graph.Diagnostic
	if formatErr != nil {
		formatDiagnostic = graph.Diagnostic{Code: "SCN1019", Severity: "error", Message: formatErr.Error()}
	}
	if opts.Output == "json" {
		diagnostics := []graph.Diagnostic{}
		if formatErr != nil {
			diagnostics = append(diagnostics, formatDiagnostic)
		}
		_ = json.NewEncoder(stdout).Encode(newCLIEnvelope(formatErr == nil, result, diagnostics))
	}
	if formatErr != nil {
		if opts.Check && len(result.Changed) > 0 {
			drift := findingsDiagnosticError(formatErr, formatDiagnostic)
			if opts.Output == "json" {
				return &silentCLIError{err: drift, code: 1}
			}
			// A person needs the files and the reason, not only exit 1.
			if !opts.Quiet {
				sort.Strings(result.Changed)
				_, _ = fmt.Fprintln(stdout, strings.Join(result.Changed, "\n"))
			}
			return drift
		}
		if opts.Output == "json" {
			return &silentCLIError{err: formatErr, code: 2}
		}
		return &codedCLIError{err: formatErr, code: 2}
	}
	if opts.Output == "human" && !opts.Quiet {
		if len(result.Changed) == 0 {
			_, _ = fmt.Fprintln(stdout, "scenery: format ok")
		} else {
			sort.Strings(result.Changed)
			_, _ = fmt.Fprintln(stdout, strings.Join(result.Changed, "\n"))
		}
	}
	return nil
}
