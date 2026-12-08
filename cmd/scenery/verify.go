package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/contractproof"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/postgresdb"
)

const verifyResultPayloadKind = "scenery.verify.result"

type verifyOptions struct {
	AppRoot     string
	Against     string
	Fuzz        bool
	Concurrency int
	Output      string
	Quiet       bool
}

type verifyResultResponse struct {
	cliPayloadIdentity
	OK               bool                                `json:"ok"`
	AppRoot          string                              `json:"app_root"`
	ContractRevision string                              `json:"contract_revision,omitempty"`
	RollingUpgrade   *contractproof.RollingUpgradeReport `json:"rolling_upgrade,omitempty"`
	Fuzz             *contractproof.FuzzReport           `json:"fuzz,omitempty"`
	DurationMS       int64                               `json:"duration_ms"`
}

func verifyCommand(args []string) error {
	return runSceneryVerify(context.Background(), os.Stdout, args)
}

func parseVerifyArgs(args []string) (verifyOptions, error) {
	opts := verifyOptions{Output: "human", Concurrency: 4}
	flags := newCLIFlagSet("verify")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Against, "against", "", "")
	flags.BoolVar(&opts.Fuzz, "fuzz", false, "")
	flags.IntVar(&opts.Concurrency, "concurrency", opts.Concurrency, "")
	flags.StringVar(&opts.Output, "o", opts.Output, "")
	flags.BoolVar(&opts.Quiet, "quiet", false, "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return verifyOptions{}, err
	}
	if len(positionals) > 0 {
		return verifyOptions{}, usageErrorf("unexpected argument %q", positionals[0])
	}
	if err := validateContractOutput(opts.Output); err != nil {
		return verifyOptions{}, err
	}
	if cliFlagSet(flags, "against") {
		opts.Against = strings.TrimSpace(opts.Against)
		if opts.Against == "" {
			return verifyOptions{}, usageErrorf("--against must not be empty")
		}
	}
	if opts.Concurrency < 2 || opts.Concurrency > 32 {
		return verifyOptions{}, usageErrorf("--concurrency must be between 2 and 32")
	}
	return opts, nil
}

// newVerifyFuzzEnv constructs the runtime fuzz environment. Tests may replace it.
var newVerifyFuzzEnv = func(ctx context.Context, root string, cfg appcfg.Config, compiled *compiler.Result, baseEnv []string) (contractproof.FuzzEnvironment, func() error, error) {
	return startSceneryFuzzEnvironment(ctx, root, cfg, compiled, baseEnv)
}

func runSceneryVerify(ctx context.Context, stdout io.Writer, args []string) error {
	opts, err := parseVerifyArgs(args)
	if err != nil {
		return err
	}
	started := time.Now()
	root, err := findContractRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	if canonical, evalErr := filepath.EvalSymlinks(root); evalErr == nil {
		root = canonical
	}

	compiled, err := compileForContractCheck(ctx, root)
	if err != nil {
		return err
	}
	if !compiled.Valid() {
		data := map[string]any{
			"contract_status":       compiled.ContractStatus,
			"implementation_status": compiled.ImplementationStatus,
		}
		return writeContractResult(stdout, opts.Output, opts.Quiet, compiled, data)
	}

	// Mode selection:
	// - --against without --fuzz -> rolling-upgrade safety only
	// - --fuzz without --against -> automatic contract fuzzing only
	// - both or neither -> run both (auto-detecting main/origin/main when --against is omitted)
	runRolling := opts.Against != "" || !opts.Fuzz
	runFuzz := opts.Fuzz || opts.Against == ""

	response := verifyResultResponse{
		cliPayloadIdentity: newCLIPayloadIdentity(verifyResultPayloadKind),
		OK:                 true,
		AppRoot:            root,
		ContractRevision:   compiled.Manifest.ContractRevision,
	}
	diagnostics := append([]graph.Diagnostic(nil), compiled.Diagnostics...)

	if runRolling {
		ref := opts.Against
		explicit := ref != ""
		if !explicit {
			if detected, ok := detectDefaultAgainstRef(ctx, root); ok {
				ref = detected
			}
		}
		if ref == "" {
			response.RollingUpgrade = &contractproof.RollingUpgradeReport{
				OK:          true,
				BaselineRef: "main",
				Skipped:     true,
				SkipReason:  "no git baseline ref (main or origin/main) found; pass --against <ref> to check rolling-upgrade safety",
				Findings:    []contractproof.Finding{},
			}
		} else {
			report, proofErr := runRollingUpgradeProof(ctx, root, compiled, ref)
			if proofErr != nil {
				return proofErr
			}
			response.RollingUpgrade = &report
			diagnostics = append(diagnostics, report.Diagnostics()...)
			if !report.OK {
				response.OK = false
			}
		}
	}

	if runFuzz {
		var cfg appcfg.Config
		if _, discoveredCfg, cfgErr := appcfg.DiscoverRoot(root); cfgErr == nil {
			cfg = discoveredCfg
		} else if compiled.Manifest != nil {
			cfg.Name = compiled.Manifest.Application.Name
		}

		targets := contractproof.DiscoverHTTPTargets(compiled.Manifest)
		hasFuzzTarget := false
		for _, t := range targets {
			if t.Access == "auth" || t.Access == "private" || t.IdempotencyKeyed {
				hasFuzzTarget = true
				break
			}
		}

		if !hasFuzzTarget {
			response.Fuzz = &contractproof.FuzzReport{
				OK:                true,
				Concurrency:       opts.Concurrency,
				Skipped:           true,
				SkipReason:        "no non-public HTTP bindings or keyed-idempotent HTTP operations declared in contract",
				AuthProbes:        []contractproof.AuthProbeResult{},
				IdempotencyProbes: []contractproof.IdempotencyProbeResult{},
				Findings:          []contractproof.Finding{},
			}
		} else {
			fuzzEnv, closeEnv, envErr := newVerifyFuzzEnv(ctx, root, cfg, compiled, envpolicy.Environ())
			if envErr != nil {
				return envErr
			}
			defer func() { _ = closeEnv() }()

			fuzzReport, fuzzErr := contractproof.RunContractFuzz(ctx, compiled.Manifest, fuzzEnv, contractproof.FuzzOptions{
				Concurrency: opts.Concurrency,
			})
			if fuzzErr != nil {
				return fuzzErr
			}
			response.Fuzz = &fuzzReport
			diagnostics = append(diagnostics, fuzzReport.Diagnostics()...)
			if !fuzzReport.OK {
				response.OK = false
			}
		}
	}

	response.DurationMS = time.Since(started).Milliseconds()

	if opts.Output == "json" {
		env := newCLIEnvelope(response.OK, response, diagnostics)
		env.WorkspaceRevision = compiled.WorkspaceRevision
		env.ContractRevision = compiled.Manifest.ContractRevision
		if err := json.NewEncoder(stdout).Encode(env); err != nil {
			return &codedCLIError{err: fmt.Errorf("internal: encode verify output: %w", err), code: 10}
		}
		if !response.OK {
			return &silentCLIError{err: verifyFindingsError(diagnostics), code: 1}
		}
		return nil
	}

	if !opts.Quiet || !response.OK {
		writeVerifyHuman(stdout, response)
	}
	if !response.OK {
		return verifyFindingsError(diagnostics)
	}
	return nil
}

func verifyFindingsError(diagnostics []graph.Diagnostic) error {
	for _, d := range diagnostics {
		if d.Severity == "error" {
			return findingsDiagnosticError(fmt.Errorf("contract verification failed"), d)
		}
	}
	return &codedCLIError{err: fmt.Errorf("contract verification failed"), code: 1}
}

func writeVerifyHuman(w io.Writer, res verifyResultResponse) {
	if r := res.RollingUpgrade; r != nil {
		if r.Skipped {
			_, _ = fmt.Fprintf(w, "scenery verify: rolling-upgrade skipped (%s)\n", r.SkipReason)
		} else if r.OK {
			_, _ = fmt.Fprintf(w, "scenery verify: rolling-upgrade ok against %s (%d durable, %d gateways/%d ops, %d migrations, %d warnings)\n",
				r.BaselineRef, r.Summary.DurableExecutionsChecked, r.Summary.OpenAPIGatewaysChecked, r.Summary.OpenAPIOperationsChecked, r.Summary.SQLMigrationsChecked, r.Summary.Warnings)
		} else {
			_, _ = fmt.Fprintf(w, "scenery verify: rolling-upgrade FAILED against %s (%d errors, %d warnings)\n",
				r.BaselineRef, r.Summary.Errors, r.Summary.Warnings)
		}
		for _, f := range r.Findings {
			_, _ = fmt.Fprintf(w, "  [%s] %s (%s): %s\n", strings.ToUpper(f.Severity), f.Code, f.Subject, f.Message)
			if f.Suggestion != "" {
				_, _ = fmt.Fprintf(w, "    hint: %s\n", f.Suggestion)
			}
		}
	}
	if f := res.Fuzz; f != nil {
		if f.Skipped {
			_, _ = fmt.Fprintf(w, "scenery verify: contract fuzz skipped (%s)\n", f.SkipReason)
		} else if f.OK {
			branchInfo := ""
			if f.Summary.DatabaseBranchesCreated > 0 {
				branchInfo = fmt.Sprintf(", %d db branches (max %dms)", f.Summary.DatabaseBranchesCreated, f.Summary.MaxDatabaseBranchMS)
			}
			_, _ = fmt.Fprintf(w, "scenery verify: contract fuzz ok (%d auth bindings/%d probes, %d idempotent ops x%d%s)\n",
				f.Summary.NonPublicBindingsTested, f.Summary.AuthProbesExecuted, f.Summary.IdempotentOpsTested, f.Concurrency, branchInfo)
		} else {
			_, _ = fmt.Fprintf(w, "scenery verify: contract fuzz FAILED (%d errors, %d warnings)\n",
				f.Summary.Errors, f.Summary.Warnings)
		}
		for _, finding := range f.Findings {
			_, _ = fmt.Fprintf(w, "  [%s] %s (%s): %s\n", strings.ToUpper(finding.Severity), finding.Code, finding.Subject, finding.Message)
			if finding.Suggestion != "" {
				_, _ = fmt.Fprintf(w, "    hint: %s\n", finding.Suggestion)
			}
		}
	}
}

// runRollingUpgradeProof loads baseline (from git ref or snapshot directory),
// compiles it, collects SQL migrations from both baseline and current, and
// proves durable job, OpenAPI, and SQL migration rolling-upgrade safety.
func runRollingUpgradeProof(ctx context.Context, currentRoot string, currentCompiled *compiler.Result, ref string) (contractproof.RollingUpgradeReport, error) {
	baselineRoot, commitSHA, cleanup, err := materializeBaselineRoot(ctx, currentRoot, ref)
	if err != nil {
		return contractproof.RollingUpgradeReport{}, err
	}
	defer cleanup()

	baselineCompiled, err := compileForContractCheck(ctx, baselineRoot)
	if err != nil {
		return contractproof.RollingUpgradeReport{}, fmt.Errorf("failed_precondition: compile baseline %q: %w", ref, err)
	}
	if !baselineCompiled.Valid() || baselineCompiled.Manifest == nil {
		firstMsg := "contract compilation failed"
		for _, d := range baselineCompiled.Diagnostics {
			if d.Severity == "error" {
				firstMsg = fmt.Sprintf("%s: %s", d.Code, d.Message)
				break
			}
		}
		return contractproof.RollingUpgradeReport{}, fmt.Errorf("failed_precondition: baseline %q does not compile cleanly (%s)", ref, firstMsg)
	}

	baseMigrations := collectWorkspaceMigrations(baselineRoot, baselineCompiled)
	currMigrations := collectWorkspaceMigrations(currentRoot, currentCompiled)

	baseSnap := contractproof.RollingUpgradeSnapshot{
		Ref:                ref,
		Commit:             commitSHA,
		Manifest:           baselineCompiled.Manifest,
		FrameworkResources: baselineCompiled.FrameworkResources,
		HTTPRevisions:      baselineCompiled.HTTPSurfaceRevisions,
		OpenAPIRevisions:   baselineCompiled.OpenAPIRevisions,
		Migrations:         baseMigrations,
	}
	currSnap := contractproof.RollingUpgradeSnapshot{
		Ref:                "working-tree",
		Manifest:           currentCompiled.Manifest,
		FrameworkResources: currentCompiled.FrameworkResources,
		HTTPRevisions:      currentCompiled.HTTPSurfaceRevisions,
		OpenAPIRevisions:   currentCompiled.OpenAPIRevisions,
		Migrations:         currMigrations,
	}
	return contractproof.VerifyRollingUpgrade(baseSnap, currSnap)
}

func detectDefaultAgainstRef(ctx context.Context, appRoot string) (string, bool) {
	if _, err := runGitOutput(ctx, appRoot, "rev-parse", "--show-toplevel"); err != nil {
		return "", false
	}
	for _, candidate := range []string{"main", "origin/main"} {
		if _, err := runGitOutput(ctx, appRoot, "rev-parse", "--verify", "--quiet", candidate+"^{commit}"); err == nil {
			return candidate, true
		}
	}
	return "", false
}

// materializeBaselineRoot exports a git ref's application tree into a temporary
// directory without touching the working tree. If ref points to an existing
// local directory containing app.scn (and is not a git commit), it is used directly.
func materializeBaselineRoot(ctx context.Context, appRoot, ref string) (baselineRoot string, commitSHA string, cleanup func(), err error) {
	noop := func() {}
	topOut, gitErr := runGitOutput(ctx, appRoot, "rev-parse", "--show-toplevel")
	if gitErr == nil {
		if shaOut, revErr := runGitOutput(ctx, appRoot, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); revErr == nil {
			commitSHA = strings.TrimSpace(string(shaOut))
			gitRoot := strings.TrimSpace(string(topOut))
			if canonical, evalErr := filepath.EvalSymlinks(gitRoot); evalErr == nil {
				gitRoot = canonical
			}
			canonicalApp := appRoot
			if canonical, evalErr := filepath.EvalSymlinks(appRoot); evalErr == nil {
				canonicalApp = canonical
			}
			relApp, relErr := filepath.Rel(gitRoot, canonicalApp)
			if relErr != nil || strings.HasPrefix(relApp, "..") {
				return "", "", noop, fmt.Errorf("failed_precondition: app root %s is outside git repository %s", appRoot, gitRoot)
			}
			relSlash := filepath.ToSlash(relApp)
			tmpDir, mkErr := os.MkdirTemp("", "scenery-against-*")
			if mkErr != nil {
				return "", "", noop, mkErr
			}
			cleanupFn := func() { _ = os.RemoveAll(tmpDir) }
			if err := extractGitArchiveTree(ctx, gitRoot, commitSHA, relSlash, tmpDir); err != nil {
				cleanupFn()
				return "", "", noop, fmt.Errorf("failed_precondition: export baseline %q: %w", ref, err)
			}
			extractedAppRoot := tmpDir
			if relSlash != "." && relSlash != "" {
				extractedAppRoot = filepath.Join(tmpDir, filepath.FromSlash(relSlash))
			}
			if !pathExistsLocal(filepath.Join(extractedAppRoot, "app.scn")) {
				cleanupFn()
				return "", "", noop, fmt.Errorf("failed_precondition: baseline %q does not contain app.scn at %s", ref, relSlash)
			}
			return extractedAppRoot, commitSHA, cleanupFn, nil
		}
	}

	// Fallback: allow comparing against an explicit local directory containing app.scn.
	if absDir, absErr := filepath.Abs(ref); absErr == nil {
		if info, statErr := os.Stat(absDir); statErr == nil && info.IsDir() && pathExistsLocal(filepath.Join(absDir, "app.scn")) {
			return absDir, "", noop, nil
		}
	}

	if gitErr != nil {
		return "", "", noop, fmt.Errorf("failed_precondition: --against %q requires a git repository or an existing Scenery app directory", ref)
	}
	return "", "", noop, fmt.Errorf("failed_precondition: --against ref %q is not a valid git commit or Scenery app directory", ref)
}

func extractGitArchiveTree(ctx context.Context, gitRoot, commitSHA, relPath, destDir string) error {
	args := []string{"archive", "--format=tar", commitSHA}
	if relPath != "" && relPath != "." {
		args = append(args, "--", relPath)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = gitRoot
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	tr := tar.NewReader(stdout)
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			_ = cmd.Wait()
			return nextErr
		}
		clean := filepath.ToSlash(filepath.Clean(hdr.Name))
		if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		if shouldSkipBaselineArchiveEntry(clean) {
			continue
		}
		target := filepath.Join(destDir, filepath.FromSlash(clean))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				_ = cmd.Wait()
				return err
			}
		case tar.TypeReg:
			if hdr.Size > 16<<20 {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				_ = cmd.Wait()
				return err
			}
			f, createErr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if createErr != nil {
				_ = cmd.Wait()
				return createErr
			}
			_, copyErr := io.Copy(f, io.LimitReader(tr, 16<<20))
			closeErr := f.Close()
			if copyErr != nil {
				_ = cmd.Wait()
				return copyErr
			}
			if closeErr != nil {
				_ = cmd.Wait()
				return closeErr
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func shouldSkipBaselineArchiveEntry(relSlash string) bool {
	for _, segment := range strings.Split(relSlash, "/") {
		switch segment {
		case "node_modules", ".git", "dist", "target", ".scenery":
			return true
		}
	}
	return false
}

// collectWorkspaceMigrations discovers all service SQL migrations in root
// without failing on deleted-revision gaps so rolling-upgrade checks can report
// deleted or mutated migrations accurately.
func collectWorkspaceMigrations(root string, compiled *compiler.Result) []contractproof.MigrationFile {
	if compiled == nil {
		return nil
	}
	var cfg appcfg.Config
	if _, loaded, err := appcfg.DiscoverRoot(root); err == nil {
		cfg = loaded
	}

	// Collect both explicit database.migrations and convention `<dir>/db/migrations`
	// directories for every application SQL binding.
	type migTarget struct {
		service string
		schema  string
		dir     string
	}
	var targets []migTarget
	seenService := map[string]bool{}
	for _, entry := range cfg.Database.Migrations {
		service := strings.TrimSpace(entry.Service)
		if service == "" || seenService[service] {
			continue
		}
		schema := service
		if binding, ok := compiled.SQLRequirements.Binding(service); ok {
			if binding.Schema == "scenery" {
				continue
			}
			service, schema = binding.Name, binding.Schema
		}
		seenService[service] = true
		targets = append(targets, migTarget{service: service, schema: schema, dir: entry.Directory})
	}
	for _, binding := range compiled.SQLRequirements.Bindings() {
		if binding.Schema == "scenery" || seenService[binding.Name] {
			continue
		}
		for _, baseDir := range autoDiscoverMigrationBaseDirs(binding) {
			candidate := filepath.ToSlash(filepath.Join(baseDir, "db", "migrations"))
			if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(candidate))); err == nil && info.IsDir() {
				seenService[binding.Name] = true
				targets = append(targets, migTarget{service: binding.Name, schema: binding.Schema, dir: candidate})
				break
			}
		}
	}

	var files []contractproof.MigrationFile
	for _, t := range targets {
		absDir := filepath.Join(root, filepath.FromSlash(t.dir))
		entries, err := os.ReadDir(absDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
				continue
			}
			matched := migrationFilename.FindStringSubmatch(entry.Name())
			if matched == nil {
				continue
			}
			rev, _ := strconv.Atoi(matched[1])
			relPath := filepath.ToSlash(filepath.Join(t.dir, entry.Name()))
			data, readErr := os.ReadFile(filepath.Join(absDir, entry.Name()))
			if readErr != nil {
				continue
			}
			sum := sha256.Sum256(data)
			files = append(files, contractproof.MigrationFile{
				Service:  t.service,
				Schema:   t.schema,
				Revision: rev,
				Path:     relPath,
				Checksum: "sha256:" + hex.EncodeToString(sum[:]),
				SQL:      string(data),
			})
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Service != files[j].Service {
			return files[i].Service < files[j].Service
		}
		return files[i].Revision < files[j].Revision
	})
	return files
}

// sceneryFuzzEnvironment implements contractproof.FuzzEnvironment backed by
// Scenery's <50ms PostgreSQL template branching harness and Rust test host.
type sceneryFuzzEnvironment struct {
	baseEnv     []string
	dbHarness   *testDatabaseHarness
	hostBuilder *testHostBuilder
	schemas     []string
	authEnabled bool
	httpClient  *http.Client
}

type sceneryFuzzBranch struct {
	baseURL    string
	branchName string
	branchMS   int64
	adminURL   string
	schemas    []string
	stopHost   func()
	cleanupDB  func()
}

func startSceneryFuzzEnvironment(ctx context.Context, root string, cfg appcfg.Config, compiled *compiler.Result, baseEnv []string) (contractproof.FuzzEnvironment, func() error, error) {
	var dbHarness *testDatabaseHarness
	var err error
	if len(compiled.SQLRequirements) > 0 {
		dbHarness, err = startTestDatabaseHarness(ctx, root, cfg, compiled, baseEnv)
		if err != nil {
			return nil, nil, err
		}
	}

	hostBuilder, err := prepareTestHostBuilder(ctx, root, cfg, compiled)
	if err != nil {
		if dbHarness != nil {
			_ = dbHarness.Close()
		}
		return nil, nil, err
	}

	// Enable dev-bootstrap strictly on the disposable test-host bundle so fuzzing
	// can mint isolated Tenant A / Tenant B sessions without touching prod config.
	authEnabled := hostBuilder.bundle.Auth != nil && hostBuilder.bundle.Auth.Enabled
	if authEnabled {
		hostBuilder.bundle.Auth.DevBootstrap.Enabled = true
	}

	schemaSet := map[string]bool{}
	for _, b := range compiled.SQLRequirements.Bindings() {
		if b.Schema != "" && b.Schema != "scenery" {
			schemaSet[b.Schema] = true
		}
	}
	schemas := make([]string, 0, len(schemaSet))
	for s := range schemaSet {
		schemas = append(schemas, s)
	}
	sort.Strings(schemas)

	env := &sceneryFuzzEnvironment{
		baseEnv:     baseEnv,
		dbHarness:   dbHarness,
		hostBuilder: hostBuilder,
		schemas:     schemas,
		authEnabled: authEnabled,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	closeFn := func() error {
		if dbHarness != nil {
			return dbHarness.Close()
		}
		return nil
	}
	return env, closeFn, nil
}

func (e *sceneryFuzzEnvironment) AcquireBranch(ctx context.Context, label string) (contractproof.FuzzBranch, error) {
	runEnv := slicesCloneEnv(e.baseEnv)
	var branchName string
	var branchMS int64
	var adminURL string
	cleanupDB := func() {}

	if e.dbHarness != nil {
		summary, dbEnv, dropClone, err := e.dbHarness.branchForModule(ctx, label)
		if err != nil {
			return nil, err
		}
		cleanupDB = dropClone
		runEnv = mergeEnvEntries(runEnv, dbEnv)
		if summary != nil {
			branchName = summary.Name
			branchMS = summary.CloneMS
		}
		adminURL = e.dbHarness.adminURL
	}

	hostSummary, _, stopHost, err := e.hostBuilder.startInstance(ctx, runEnv)
	if err != nil {
		cleanupDB()
		return nil, err
	}

	return &sceneryFuzzBranch{
		baseURL:    hostSummary.URL,
		branchName: branchName,
		branchMS:   branchMS,
		adminURL:   adminURL,
		schemas:    e.schemas,
		stopHost:   stopHost,
		cleanupDB:  cleanupDB,
	}, nil
}

func (e *sceneryFuzzEnvironment) MintToken(ctx context.Context, baseURL, userID, tenantID string) (string, bool, error) {
	if !e.authEnabled {
		return "", false, nil
	}
	body, err := json.Marshal(map[string]string{
		"user_id":   userID,
		"tenant_id": tenantID,
	})
	if err != nil {
		return "", true, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/users/dev-bootstrap", bytes.NewReader(body))
	if err != nil {
		return "", true, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return "", true, err
	}
	defer func() { _ = resp.Body.Close() }()
	var session struct {
		Token string `json:"token"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&session) != nil || session.Token == "" {
		return "", true, fmt.Errorf("dev-bootstrap returned HTTP %d", resp.StatusCode)
	}
	return "Bearer " + session.Token, true, nil
}

func (b *sceneryFuzzBranch) BaseURL() string    { return b.baseURL }
func (b *sceneryFuzzBranch) BranchName() string { return b.branchName }
func (b *sceneryFuzzBranch) BranchMS() int64    { return b.branchMS }

func (b *sceneryFuzzBranch) Close() error {
	if b.stopHost != nil {
		b.stopHost()
	}
	if b.cleanupDB != nil {
		b.cleanupDB()
	}
	return nil
}

// SnapshotState inspects exact row counts across every application schema table
// (excluding migration ledgers) and scenery.durable_jobs on this isolated branch.
func (b *sceneryFuzzBranch) SnapshotState(ctx context.Context) (map[string]int, error) {
	if b.adminURL == "" || b.branchName == "" {
		return nil, nil
	}
	dbURL, err := postgresdb.DatabaseURLWithName(b.adminURL, b.branchName)
	if err != nil {
		return nil, err
	}
	db, err := openPostgresDatabase(ctx, dbURL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	return snapshotPostgresRowCounts(ctx, db, b.schemas)
}

func snapshotPostgresRowCounts(ctx context.Context, db *sql.DB, appSchemas []string) (map[string]int, error) {
	counts := map[string]int{}
	// Inspect application tables in declared schemas.
	if len(appSchemas) > 0 {
		tables, err := listAppSchemaTables(ctx, db, appSchemas)
		if err != nil {
			return nil, err
		}
		for _, t := range tables {
			var n int
			q := fmt.Sprintf(`SELECT count(*) FROM %s.%s`, quotePGIdent(t.schema), quotePGIdent(t.name))
			if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
				return nil, err
			}
			counts[t.schema+"."+t.name] = n
		}
	}

	// Also inspect scenery.durable_jobs if present (verifies durable enqueue deduplication).
	var hasDurableJobs bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = 'scenery' AND tablename = 'durable_jobs')`).Scan(&hasDurableJobs); err == nil && hasDurableJobs {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM "scenery"."durable_jobs"`).Scan(&n); err != nil {
			return nil, err
		}
		counts["scenery.durable_jobs"] = n
	}

	return counts, nil
}

type schemaTableRef struct {
	schema string
	name   string
}

func listAppSchemaTables(ctx context.Context, db *sql.DB, appSchemas []string) ([]schemaTableRef, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT schemaname, tablename
		FROM pg_tables
		WHERE schemaname = ANY($1)
		  AND tablename <> '_scenery_migrations'
		ORDER BY schemaname, tablename
	`, appSchemas)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tables []schemaTableRef
	for rows.Next() {
		var r schemaTableRef
		if err := rows.Scan(&r.schema, &r.name); err != nil {
			return nil, err
		}
		tables = append(tables, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

func quotePGIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}
