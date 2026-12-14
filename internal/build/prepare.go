package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
	generateapi "scenery.sh/internal/generate/api"
	"scenery.sh/internal/gotarget"
)

// PrepareForCompileWithContractSnapshotContext continues preparation from the
// exact graph already computed by the development engine. It prevents a cache
// miss from recompiling the same graph while retaining the ordinary public
// generation transaction and target checks.
func PrepareForCompileWithContractSnapshotContext(ctx context.Context, appRoot string, cfg app.Config, snapshot *SourceSnapshot, contract *compiler.Result) (*Result, error) {
	// A declaration edit can leave the contract and configuration unchanged.
	// Recheck the startup projections and sync sources before rediscovering imports.
	if prior, ok, err := LoadPrimedWorkspace(appRoot, cfg, contract); err == nil && ok {
		current, err := prepareCachedWorkspace(ctx, appRoot, cfg, prior, snapshot, false)
		if err != nil {
			return nil, err
		}
		if current {
			return prior, nil
		}
	}
	return PrepareForTargetWithContractSnapshotContext(ctx, appRoot, cfg, snapshot, contract, "", "development")
}

// PrepareForTargetWithContractSnapshotContext is that preparation for the
// named go_target, or for the target with role defaultRole when targetName is
// empty. A worker bundle links its Go services from the target its build
// selected, so a production bundle carries the declared artifact build.
func PrepareForTargetWithContractSnapshotContext(ctx context.Context, appRoot string, cfg app.Config, snapshot *SourceSnapshot, contract *compiler.Result, targetName, defaultRole string) (*Result, error) {
	return prepareForTarget(ctx, appRoot, cfg, snapshot, contract, targetName, defaultRole, nil)
}

// PrepareForPlatformContext prepares the selected target to build for
// platform instead of the build host, as `scenery build --oci` does.
func PrepareForPlatformContext(ctx context.Context, appRoot string, cfg app.Config, contract *compiler.Result, targetName, defaultRole string, platform compiler.GoPlatform) (*Result, error) {
	return prepareForTarget(ctx, appRoot, cfg, nil, contract, targetName, defaultRole, &platform)
}

func prepareForTarget(ctx context.Context, appRoot string, cfg app.Config, snapshot *SourceSnapshot, contract *compiler.Result, targetName, defaultRole string, platform *compiler.GoPlatform) (*Result, error) {
	if err := requireGenerateHooks(); err != nil {
		return nil, err
	}
	if err := preparedContractError(contract); err != nil {
		return nil, err
	}
	// An unavailable target fails before anything is generated for it.
	target, err := compiler.ResolveGoBuildTargetFor(contract, targetName, defaultRole, platform)
	if err != nil {
		return nil, err
	}
	if target.Role == "contract" {
		return nil, fmt.Errorf("go contract target %s does not produce a runtime binary", target.Name)
	}
	var (
		projection      generateapi.GoWorkspaceProjection
		typeScriptPaths []string
		goErr, tsErr    error
		wg              sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		projection, goErr = observeBuild(ctx, "projection.go", func() (generateapi.GoWorkspaceProjection, error) {
			return generateHooks.PrepareBuildGoWorkspace(ctx, contract)
		})
	}()
	go func() {
		defer wg.Done()
		typeScriptPaths, tsErr = observeBuild(ctx, "projection.typescript", func() ([]string, error) {
			return generateHooks.SyncCachedTypeScript(ctx, contract)
		})
	}()
	wg.Wait()
	if goErr != nil {
		return nil, goErr
	}
	if tsErr != nil {
		return nil, tsErr
	}
	return prepareWithContractTargetContext(ctx, appRoot, cfg, snapshot, contract, target, projection, typeScriptPaths)
}

func preparedContractError(contract *compiler.Result) error {
	if contract.Valid() {
		return nil
	}
	if contract != nil {
		for _, diagnostic := range contract.Diagnostics {
			if diagnostic.Severity == "error" {
				return &ContractError{Diagnostic: diagnostic}
			}
		}
	}
	return fmt.Errorf("build preparation failed: invalid contract has no error diagnostic")
}

// ContractError retains compiler diagnostics across build and detached-startup
// orchestration; user-fixable generated drift must not become SCN9000.
type ContractError struct{ Diagnostic compiler.Diagnostic }

func (e *ContractError) Error() string {
	message := "build preparation failed: " + e.Diagnostic.Code + ": " + e.Diagnostic.Message
	if len(e.Diagnostic.Suggestions) > 0 {
		message += " (" + e.Diagnostic.Suggestions[0] + ")"
	}
	return message
}

func (e *ContractError) ExitCode() int {
	if strings.HasPrefix(e.Diagnostic.Code, "SCN9") {
		return 10
	}
	return 3
}

// The caller publishes public Go projections before implementation checking or
// target preparation. Keep that transaction outside the shared workspace phase
// so ordinary development does not publish the same projection twice.
func prepareWithContractTargetContext(ctx context.Context, appRoot string, cfg app.Config, snapshot *SourceSnapshot, contract *compiler.Result, target compiler.GoBuildTarget, projection generateapi.GoWorkspaceProjection, typeScriptPaths []string) (*Result, error) {
	runtimePlan, err := generateHooks.RuntimeIntegrationPlan(contract)
	if err != nil {
		return nil, err
	}
	goWorkerMode := cfg.EffectiveGoWorkerMode(target.Role)
	runtimePlan = generateapi.ApplyGoWorkerMode(runtimePlan, goWorkerMode)
	goBuildFlags := append([]string(nil), target.Context.BuildFlags...)
	if len(target.Context.BuildTags) > 0 {
		goBuildFlags = append(goBuildFlags, "-tags="+strings.Join(target.Context.BuildTags, ","))
	}
	generatorFingerprint, err := currentGeneratorFingerprint()
	if err != nil {
		return nil, err
	}
	gen, err := renderSharedCompositionContext(ctx, cfg.Name, cfg, runtimePlan, contract.SQLRequirements, generatorFingerprint)
	if err != nil {
		return nil, err
	}
	for relative, contents := range projection.Files {
		if _, exists := gen.Generated[relative]; exists {
			return nil, fmt.Errorf("generated artifact path collision: %s", relative)
		}
		gen.Generated[relative] = contents
	}
	ownedSQLC, err := ownedSQLCSources(appRoot)
	if err != nil {
		return nil, err
	}
	for relative, contents := range ownedSQLC {
		if _, exists := gen.Generated[relative]; exists {
			return nil, fmt.Errorf("generated artifact path collision: %s", relative)
		}
		gen.Generated[relative] = contents
	}
	workspaceDir, err := workspaceDir(appRoot, cfg.Name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return nil, err
	}
	unlock, err := lockWorkspace(workspaceDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := WriteWorkspaceMarker(workspaceDir, appRoot, cfg.Name); err != nil {
		return nil, err
	}
	state, err := loadBuildState(workspaceDir)
	if err != nil {
		return nil, err
	}
	// Hash the app source before syncing so a file that changes mid-prepare
	// invalidates this fingerprint instead of blessing a workspace that may
	// not contain the change.
	sourceFingerprint, err := currentAppSourceFingerprintWithSnapshot(appRoot, snapshot)
	if err != nil {
		return nil, err
	}
	generatedPaths := make(map[string]struct{}, len(gen.Generated))
	for relative := range gen.Generated {
		generatedPaths[filepath.ToSlash(relative)] = struct{}{}
	}
	var (
		sourceFiles    []string
		sourceStamps   map[string]SourceStamp
		generatedFiles []string
		ownedSources   []OwnedGoModuleSource
		mutation       workspaceMutation
	)
	materializeStarted := time.Now()
	materializeErr := func() error {
		var syncErr error
		sourceFiles, sourceStamps, syncErr = syncSourceFilesWithSnapshotObserved(workspaceDir, appRoot, state.SourceStamps, generatedPaths, snapshot, &mutation)
		if syncErr != nil {
			return syncErr
		}
		generatedFiles, syncErr = syncGeneratedFilesObserved(workspaceDir, appRoot, gen, state.GeneratedFiles, sourceFiles, &mutation)
		if syncErr != nil {
			return syncErr
		}
		if syncErr = removeUnexpectedFilesFromListsObserved(workspaceDir, sourceFiles, generatedFiles, &mutation); syncErr != nil {
			return syncErr
		}
		ownedSources, syncErr = bindOwnedGoModuleSources(ctx, appRoot, workspaceDir, snapshot, &mutation)
		if syncErr != nil {
			return syncErr
		}
		return seedWorkspaceSceneryGoSumObserved(workspaceDir, &mutation)
	}()
	recordWorkspaceMaterialization(ctx, materializeStarted, mutation, materializeErr)
	if materializeErr != nil {
		return nil, materializeErr
	}
	generatedStamps, err := artifactPathStamps(workspaceDir, generatedFiles)
	if err != nil {
		return nil, err
	}
	publicGeneratedPaths := make([]string, 0, len(projection.Files))
	for rel := range projection.Files {
		if _, statErr := os.Lstat(filepath.Join(appRoot, filepath.FromSlash(rel))); statErr == nil {
			publicGeneratedPaths = append(publicGeneratedPaths, rel)
		} else if !os.IsNotExist(statErr) {
			return nil, statErr
		}
	}
	// Owned SQLC output is read from the checkout, so a later regeneration must
	// invalidate a cached workspace the same way a republished projection does.
	for rel := range ownedSQLC {
		publicGeneratedPaths = append(publicGeneratedPaths, rel)
	}
	publicGeneratedStamps, err := artifactPathStamps(appRoot, publicGeneratedPaths)
	if err != nil {
		return nil, err
	}
	cachedTypeScriptStamps, err := artifactPathStamps(appRoot, typeScriptPaths)
	if err != nil {
		return nil, err
	}
	managedGenerated, err := compiler.GeneratedPaths(appRoot)
	if err != nil {
		return nil, err
	}
	managedGeneratedPaths := make([]string, 0, len(managedGenerated))
	for rel := range managedGenerated {
		managedGeneratedPaths = append(managedGeneratedPaths, filepath.ToSlash(rel))
	}
	sort.Strings(managedGeneratedPaths)
	sourceMetadataFingerprint := sourceStampsFingerprint(sourceStamps)
	preparationFingerprint, err := PreparationFingerprint(cfg, contract)
	if err != nil {
		return nil, err
	}
	inventory := newWorkspaceInventory(workspaceDir)
	depFingerprint, err := dependencyFingerprintForMembership(inventory, sourceFiles, generatedFiles)
	if err != nil {
		return nil, err
	}
	frameworkFingerprint, err := observeBuild(ctx, "framework.workspace_fingerprint", func() (string, error) {
		return workspaceFrameworkFingerprint(ctx, workspaceDir)
	})
	if err != nil {
		return nil, err
	}
	needsTidy := state.DependencyFingerprint != depFingerprint
	buildFingerprint, err := workspaceBuildFingerprintFromInventory(inventory, goBuildFlags, sourceFiles, generatedFiles)
	if err != nil {
		return nil, err
	}
	binary := filepath.Join(workspaceDir, workspaceBinaryName(appRoot, buildFingerprint))
	result := &Result{
		AppRoot:                   appRoot,
		AppName:                   cfg.Name,
		AppID:                     cfg.ID,
		Dir:                       workspaceDir,
		Binary:                    binary,
		NeedsTidy:                 needsTidy,
		DependencyFingerprint:     depFingerprint,
		SourceFingerprint:         sourceFingerprint,
		SourceMetadataFingerprint: sourceMetadataFingerprint,
		FrameworkFingerprint:      frameworkFingerprint,
		GeneratorFingerprint:      generatorFingerprint,
		PreparationFingerprint:    preparationFingerprint,
		BuildFingerprint:          buildFingerprint,
		SourceFiles:               sourceFiles,
		SourceStamps:              sourceStamps,
		GeneratedFiles:            generatedFiles,
		GeneratedStamps:           generatedStamps,
		PublicGeneratedStamps:     publicGeneratedStamps,
		CachedTypeScriptStamps:    cachedTypeScriptStamps,
		ManagedGeneratedPaths:     managedGeneratedPaths,
		GoBuildFlags:              append([]string(nil), goBuildFlags...),
		OwnedGoModuleSources:      ownedSources,
		Contract:                  contract,
		Target:                    &target,
		GoWorkerMode:              goWorkerMode,
		verification:              &preparedVerification{},
	}
	result.GoEnvironment = gotarget.Environment(target.Context)
	if err := WriteLatestBuildManifest(result, "prepared"); err != nil {
		return nil, err
	}
	return result, nil
}
