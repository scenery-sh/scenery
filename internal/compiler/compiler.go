package compiler

import (
	"context"
	"fmt"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"scenery.sh/internal/machine"
	"scenery.sh/internal/scn"
	"scenery.sh/internal/spec"
	"scenery.sh/internal/workspacetx"
)

var rootSingletons = map[string]bool{"application": true, "workspace": true, "module_defaults": true}

var rootResourceKinds = map[string]bool{
	"go_module": true, "go_toolchain": true, "go_target": true,
	"js_workspace": true, "js_toolchain": true, "js_target": true,
	"python_workspace": true, "python_toolchain": true, "python_target": true,
	"rust_workspace": true, "rust_toolchain": true, "rust_target": true,
	"http_gateway": true, "authentication": true, "authorization": true,
	"pipeline": true, "provider": true, "data_source": true,
	"execution_engine": true, "secret_store": true,
	"secret": true, "typescript_client": true,
	"mcp_server": true, "assistant": true,
}

// rootSharedTypeKinds are named type declarations allowed at top level in
// app.scn so multiple modules can share one canonical schema without
// duplicating identical record/enum/union definitions. They are kept separate
// from rootResourceKinds so module-local `record.<name>` references continue
// to resolve locally before falling back to `app/record/<name>`.
var rootSharedTypeKinds = map[string]bool{
	"record": true, "enum": true, "union": true,
}

var packageResourceKinds = map[string]bool{
	"service": true, "record": true, "enum": true, "union": true,
	"operation": true, "execution": true, "binding": true,
	"schedule": true, "event": true, "subscription": true,
	"page": true, "renderer": true, "react_component": true, "status_map": true, "form_dialog": true, "table_page": true, "split_page": true, "content_page": true, "workspace_page": true, "detail_page": true,
}

func Compile(root string) (*Result, error) {
	return CompileContext(context.Background(), root)
}

func CompileContext(ctx context.Context, root string) (*Result, error) {
	return compileValidatedResult(ctx, root, workspacetx.NormalRead)
}

// CompileUnvalidatedContext compiles root after RecoverOrReject without the
// trailing SnapshotUnchanged check, for callers that validate the snapshot
// before returning or publishing.
func CompileUnvalidatedContext(ctx context.Context, root string) (*Result, error) {
	return compileUnvalidatedResult(ctx, root, workspacetx.NormalRead, false)
}

// CompileDeclarationsUnvalidatedContext compiles root like
// CompileUnvalidatedContext but computes WorkspaceRevision from declarations,
// declared resource inputs, and scenery.lock only (skipping implementation root
// walks). Use only for callers that never inspect implementation bytes.
func CompileDeclarationsUnvalidatedContext(ctx context.Context, root string) (*Result, error) {
	return compileUnvalidatedResult(ctx, root, workspacetx.NormalRead, true)
}

func compileUnvalidatedResult(ctx context.Context, root string, mode workspacetx.ReadMode, declarationsOnly bool) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := workspacetx.RecoverOrReject(root, mode); err != nil {
		return nil, err
	}
	result, err := compileResultWithMode(root, declarationsOnly)
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	return result, nil
}

func compileValidatedResult(ctx context.Context, root string, mode workspacetx.ReadMode) (*Result, error) {
	result, err := compileUnvalidatedResult(ctx, root, mode, false)
	if err != nil {
		return result, err
	}
	unchanged, err := snapshotUnchanged(result, mode)
	if err != nil {
		return result, err
	}
	if !unchanged {
		return result, fmt.Errorf("revision_conflict: application changed during compilation; retry the command")
	}
	return result, nil
}

func compileResult(root string) (*Result, error) {
	return compileResultWithMode(root, false)
}

func compileResultWithMode(root string, declarationsOnly bool) (*Result, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	result := &Result{Root: absRoot, ContractStatus: "invalid", ImplementationStatus: "not_requested", declarationsOnly: declarationsOnly}
	// Every return path benefits: diagnostics carry ranges keyed by hashed
	// source ids, and the readable Path is backfilled from parsed sources so
	// consumers can locate the offending file without a source-id lookup.
	defer func() { backfillDiagnosticPaths(result) }()
	paths, err := scn.SourceFiles(absRoot, true)
	if err != nil {
		return nil, err
	}
	if !containsBase(paths, scn.AppFilename) {
		return nil, &MissingAppError{Root: absRoot}
	}
	for _, path := range paths {
		source, syntaxDiagnostics := scn.Parse(absRoot, path)
		diagnostics := compilerSyntaxDiagnostics(syntaxDiagnostics)
		if source != nil {
			result.Sources = append(result.Sources, source)
		}
		result.Diagnostics = append(result.Diagnostics, diagnostics...)
	}
	lockfile, lockDiagnostics, err := loadLockfile(absRoot)
	if err != nil {
		return nil, err
	}
	result.Diagnostics = append(result.Diagnostics, lockDiagnostics...)
	result.Diagnostics = append(result.Diagnostics, validateAuthoredBlockSchemas(result.Sources, false)...)
	result.Diagnostics = append(result.Diagnostics, validateStaticExpressions(result.Sources)...)
	if hasErrors(result.Diagnostics) {
		workspaceRevision, revisionErr := computeWorkspaceRevision(absRoot, result.Sources)
		if revisionErr != nil {
			return nil, revisionErr
		}
		result.WorkspaceRevision = workspaceRevision
		return result, nil
	}

	// The implementation roots are listed while the modules compile; the
	// captured revision is validated against current bytes before returning.
	var walk *implementationWalk
	if !declarationsOnly {
		walk = beginImplementationWalk(absRoot, result.Sources)
	}
	manifest, viewManifests, diagnostics, packageSources := compileSources(absRoot, result.Sources, lockfile)
	result.Sources = append(result.Sources, packageSources...)
	diagnostics = append(diagnostics, validateStaticExpressions(packageSources)...)
	var workspaceRevision string
	if declarationsOnly {
		workspaceRevision, err = computeDeclarationWorkspaceRevision(absRoot, result.Sources)
	} else {
		workspaceRevision, err = computeWorkspaceRevisionWalked(absRoot, result.Sources, walk)
	}
	if err != nil {
		return nil, err
	}
	result.WorkspaceRevision = workspaceRevision
	result.Diagnostics = append(result.Diagnostics, diagnostics...)
	if manifest != nil && hasErrors(diagnostics) {
		result.PartialGraph = &PartialGraph{Deployable: false, Application: manifest.Application, Resources: append([]Resource(nil), manifest.Resources...), SourceMap: manifest.SourceMap}
		return result, nil
	}
	result.Manifest = manifest
	result.ViewManifests = viewManifests
	if manifest != nil {
		authConfig, frameworkErr := frameworkAuthConfig(absRoot)
		if frameworkErr != nil {
			return nil, frameworkErr
		}
		result.FrameworkResources = standardAuthProjectionResources(authConfig, manifest.Resources)
		var requirementDiagnostics []Diagnostic
		result.SQLRequirements, requirementDiagnostics = ProjectSQLRequirementsWithSourceMap(manifest.Resources, manifest.SourceMap, authConfig.Enabled)
		result.Diagnostics = append(result.Diagnostics, requirementDiagnostics...)
		if hasErrors(requirementDiagnostics) {
			manifest.Diagnostics = append([]Diagnostic{}, result.Diagnostics...)
			return result, nil
		}
		result.ContractStatus = "valid"
		result.HTTPSurfaceRevisions, result.OpenAPIRevisions = computeHTTPProjectionRevisions(manifest)
		// The language compiler never approximates the Go build graph.
		// implementation_revision is produced only when a build supplies an
		// exact content-addressed input manifest for a verified target.
		result.ImplementationRevisions = nil
		manifest.Diagnostics = append([]Diagnostic{}, result.Diagnostics...)
	}
	return result, nil
}

// backfillDiagnosticPaths resolves each diagnostic's readable file path from
// its range's hashed source id. Runs on every compile return path so that
// even error-shortcut results locate their diagnostics.
func backfillDiagnosticPaths(result *Result) {
	if result == nil {
		return
	}
	var relByID map[string]string
	resolve := func(diagnostics []Diagnostic) {
		for i := range diagnostics {
			if diagnostics[i].Path != "" || diagnostics[i].Range == nil {
				continue
			}
			if relByID == nil {
				relByID = make(map[string]string, len(result.Sources))
				for _, source := range result.Sources {
					if source != nil {
						relByID[source.ID] = source.Relative
					}
				}
			}
			diagnostics[i].Path = relByID[diagnostics[i].Range.SourceID]
		}
	}
	resolve(result.Diagnostics)
	if result.Manifest != nil {
		resolve(result.Manifest.Diagnostics)
	}
}

func validateStaticExpressions(sources []*Source) []Diagnostic {
	var diagnostics []Diagnostic
	var visit func(*Block, string)
	visit = func(block *Block, parent string) {
		for name, expression := range block.Attributes {
			if expression.Kind == "expression" && !expression.Static && !runtimeExpressionField(parent, block.Type, name) {
				rng := expression.Range
				diagnostics = append(diagnostics, Diagnostic{Code: "SCN1010", Severity: "error", Message: "dynamic HCL expression is forbidden in current source", Range: &rng})
			}
		}
		for _, child := range block.Blocks {
			visit(child, block.Type)
		}
	}
	for _, source := range sources {
		for _, block := range source.Blocks {
			visit(block, "")
		}
	}
	return diagnostics
}

func runtimeExpressionField(parent, blockType, attribute string) bool {
	schema, ok := authoredSchemaForBlock(parent, blockType)
	if !ok {
		return false
	}
	field, ok := schema.Attributes[attribute]
	return ok && field.Phase == "runtime"
}

func authoredSchemaForBlock(parent, blockType string) (*authoredBlockSchema, bool) {
	if parent == "" {
		if schema, ok := authoredStructuralSchemas[blockType]; ok {
			return schema, true
		}
		return authoredResourceSourceSchema(blockType)
	}
	find := func(rootType string, root *authoredBlockSchema) (*authoredBlockSchema, bool) {
		var visit func(string, *authoredBlockSchema) (*authoredBlockSchema, bool)
		visit = func(currentType string, current *authoredBlockSchema) (*authoredBlockSchema, bool) {
			if currentType == parent {
				if child, ok := current.Children[blockType]; ok {
					return child.Schema, true
				}
			}
			for childType, child := range current.Children {
				if found, ok := visit(childType, child.Schema); ok {
					return found, true
				}
			}
			return nil, false
		}
		return visit(rootType, root)
	}
	for rootType := range authoredResourceChildren {
		root, ok := authoredResourceSourceSchema(rootType)
		if !ok {
			continue
		}
		if schema, ok := find(rootType, root); ok {
			return schema, true
		}
	}
	for rootType, root := range authoredStructuralSchemas {
		if schema, ok := find(rootType, root); ok {
			return schema, true
		}
	}
	return nil, false
}

func compileSources(root string, sources []*Source, lockfile *Lockfile) (*Manifest, map[string]*Manifest, []Diagnostic, []*Source) {
	var diagnostics []Diagnostic
	var packageSources []*Source
	allBlocks := blocksFromSources(sources)
	counts := map[string]int{}
	var application *Block
	var moduleDefaults *Block
	var modules []*Block
	resources := []Resource{}
	sourceResources := []Resource{}
	sourceMap := map[string]SourceRecord{}
	for _, source := range sources {
		sourceMap[source.ID] = SourceRecord{URI: source.Relative}
	}
	for _, item := range allBlocks {
		block := item.Block
		counts[block.Type]++
		switch {
		case rootSingletons[block.Type]:
			switch block.Type {
			case "application":
				application = block
			case "module_defaults":
				moduleDefaults = block
			}
		case block.Type == "module":
			modules = append(modules, block)
		case rootResourceKinds[block.Type] || rootSharedTypeKinds[block.Type]:
			resource, diag := resourceFromBlock("app", block, item.Source.ID)
			if diag != nil {
				diagnostics = append(diagnostics, *diag)
			} else {
				resources = append(resources, resource)
				sourceResources = append(sourceResources, authoredResourceView(resource))
			}
		default:
			diagnostics = append(diagnostics, diagnosticForBlock("SCN1002", "unknown top-level block "+block.Type, block))
		}
	}
	for singleton := range rootSingletons {
		if singleton == "workspace" {
			continue
		}
		if singleton == "module_defaults" {
			if counts[singleton] > 1 {
				diagnostics = append(diagnostics, Diagnostic{Code: "SCN1101", Severity: "error", Message: fmt.Sprintf("application allows at most one %s block; found %d", singleton, counts[singleton])})
			}
			continue
		}
		if counts[singleton] != 1 {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN1101", Severity: "error", Message: fmt.Sprintf("application requires exactly one %s block; found %d", singleton, counts[singleton])})
		}
	}
	appName := ""
	if application != nil {
		if len(application.Labels) != 1 {
			diagnostics = append(diagnostics, diagnosticForBlock("SCN1004", "application requires one label", application))
		} else {
			appName = application.Labels[0]
		}
	}
	resources, providerDiagnostics := resolveLockedProviders(root, resources, lockfile)
	diagnostics = append(diagnostics, providerDiagnostics...)
	resources, providerDiagnostics = enrichProviderInstances(resources)
	diagnostics = append(diagnostics, providerDiagnostics...)

	seenModules := map[string]bool{}
	validModules := make([]*Block, 0, len(modules))
	for _, module := range modules {
		if len(module.Labels) != 1 {
			diagnostics = append(diagnostics, diagnosticForBlock("SCN3001", "module requires one label", module))
			continue
		}
		name := module.Labels[0]
		if seenModules[name] {
			diagnostics = append(diagnostics, diagnosticForBlock("SCN1102", "duplicate module "+name, module))
			continue
		}
		seenModules[name] = true
		validModules = append(validModules, module)
	}
	sort.Slice(validModules, func(i, j int) bool { return validModules[i].Labels[0] < validModules[j].Labels[0] })
	rootModuleExports := map[string]map[string]any{}
	pendingModules := append([]*Block(nil), validModules...)
	precompiled := precompileRootPackages(root, validModules, lockfile)
	if moduleDefaults != nil && precompiled == nil {
		precompiled = precompiledPackages{}
	}
	var autoDatabases map[string]string
	if moduleDefaults != nil {
		var autoDBDiagnostics []Diagnostic
		resources, autoDatabases, autoDBDiagnostics = synthesizeModuleDefaultDatabases(root, validModules, moduleDefaults, resources, lockfile, precompiled)
		diagnostics = append(diagnostics, autoDBDiagnostics...)
	}
	for len(pendingModules) > 0 {
		progress := false
		remaining := make([]*Block, 0, len(pendingModules))
		for _, module := range pendingModules {
			effectiveModule := applyRootModuleDefaults(root, module, moduleDefaults, autoDatabases, lockfile, precompiled)
			prepared, unresolved := prepareNestedModuleBlock(effectiveModule, nil, rootModuleExports)
			if len(unresolved) > 0 {
				remaining = append(remaining, module)
				continue
			}
			compiled := compileModuleInstancePrecompiled(root, root, "app", prepared, module, resources, lockfile, map[string]bool{}, precompiled)
			resources = append(resources, compiled.Resources...)
			sourceResources = append(sourceResources, compiled.SourceResources...)
			diagnostics = append(diagnostics, compiled.Diagnostics...)
			for _, source := range compiled.Sources {
				sourceMap[source.ID] = SourceRecord{URI: source.Relative}
				packageSources = append(packageSources, source)
			}
			if compiled.ModuleResource.Address != "" {
				exports, _ := compiled.ModuleResource.Spec["exports"].(map[string]any)
				rootModuleExports[module.Labels[0]] = cloneMapValue(exports)
			}
			progress = true
		}
		if !progress {
			for _, module := range remaining {
				diagnostics = append(diagnostics, diagnosticForBlock("SCN3009", "root module dependency cycle or unavailable export", module))
			}
			break
		}
		pendingModules = remaining
	}
	for index := range resources {
		if resources[index].Module != "app" || resources[index].Kind == "scenery.module" {
			continue
		}
		before := cloneMapValue(resources[index].Spec)
		resolved, unresolved := substituteModuleExports(resources[index].Spec, rootModuleExports)
		resources[index].Spec, _ = resolved.(map[string]any)
		markResolvedReferenceProvenance(&resources[index], before, resources[index].Spec, "/spec", resources[index].Module, nil)
		for _, reference := range unresolved {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN3010", Severity: "error", Message: "unknown root module export " + reference, Address: resources[index].Address})
		}
	}
	resources, inlineDiagnostics := expandInlineOperationRecords(resources)
	diagnostics = append(diagnostics, inlineDiagnostics...)
	canonicalizeSharedTypeReferences(resources)

	sourceNative := cloneResourceView(sourceResources)
	resources, resourceDiagnostics := expandHTTPDefaultsAndShorthands(resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	// Contextual provenance compares specs only; the before-image does not need origins.
	preContextNative := make([]Resource, len(resources))
	for index, resource := range resources {
		preContextNative[index].Address = resource.Address
		preContextNative[index].Spec, _ = cloneResourceValue(resource.Spec).(map[string]any)
	}
	resources, resourceDiagnostics = contextualizeResourceScalars(resources)
	markContextualScalarProvenance(preContextNative, resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	applyHTTPEffectiveDefaults(resources)
	applyAuthoredEffectiveDefaults(resources)
	applyGoTargetContractPackageDefaults(resources)
	diagnostics = append(diagnostics, applyHTTPDirectoryGroups(resources)...)
	resources, resourceDiagnostics = enrichUIImplementationDigests(root, resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	completeFieldProvenance(sourceNative, "source")
	completeFieldProvenance(resources, "effective")
	effectiveNative := cloneResourceView(resources)
	resources, resourceDiagnostics = expandTablePageResources(resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	resources, resourceDiagnostics = expandSplitPageResources(resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	resources, resourceDiagnostics = expandContentPageResources(resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	resources, resourceDiagnostics = expandWorkspacePageResources(resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	resources, resourceDiagnostics = expandDetailPageResources(resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	resources, resourceDiagnostics = enrichUIImplementationDigests(root, resources)
	diagnostics = append(diagnostics, resourceDiagnostics...)
	applyHTTPEffectiveDefaults(resources)
	completeFieldProvenance(resources, "expanded")
	diagnostics = append(diagnostics, validateResources(root, resources)...)
	sort.Slice(resources, func(i, j int) bool { return resources[i].Address < resources[j].Address })
	if usesGoImplementation(resources) {
		diagnostics = append(diagnostics, validateGoContractOwnership(application, effectiveNative)...)
	}
	revision, err := contractRevision(resources, appName)
	if err != nil {
		diagnostics = append(diagnostics, internalDiagnostic("SCN9002", err.Error()))
	}
	manifest := &Manifest{Kind: ManifestKind, SchemaRevision: ManifestSchemaRevision, SpecRevision: string(spec.CurrentRevision()), Producer: machine.RuntimeProducer(), DiagnosticCatalog: DiagnosticCatalog, Application: ApplicationIdentity{Name: appName}, ContractRevision: revision, Resources: resources, SourceMap: sourceMap, Diagnostics: []Diagnostic{}}
	views := map[string]*Manifest{
		"source":    viewManifest(manifest, sourceNative),
		"effective": viewManifest(manifest, effectiveNative),
		"expanded":  manifest,
	}
	return manifest, views, diagnostics, packageSources
}

func authoredResourceView(resource Resource) Resource {
	cloned := cloneResourceView([]Resource{resource})[0]
	schema, ok := authoredResourceSourceSchema(blockTypeForKind(resource.Kind))
	if !ok {
		return cloned
	}
	spec := map[string]any{}
	for name, value := range cloned.Spec {
		if _, ok := schema.Attributes[name]; ok {
			spec[name] = value
			continue
		}
		if _, ok := schema.Children[name]; ok {
			spec[name] = value
		}
	}
	cloned.Spec = spec
	return cloned
}

func viewManifest(expanded *Manifest, resources []Resource) *Manifest {
	if expanded == nil {
		return nil
	}
	return &Manifest{
		Kind: expanded.Kind, SchemaRevision: expanded.SchemaRevision, SpecRevision: expanded.SpecRevision, Producer: expanded.Producer, DiagnosticCatalog: expanded.DiagnosticCatalog,
		Application: expanded.Application, ContractRevision: expanded.ContractRevision,
		Resources: resources, SourceMap: expanded.SourceMap, Diagnostics: append([]Diagnostic{}, expanded.Diagnostics...),
	}
}

func packageInterfaceMetadata(sources []*Source) (map[string]any, map[string]any, map[string]any, map[string]any) {
	packageMetadata := map[string]any{}
	inputs := map[string]any{}
	exports := map[string]any{}
	exportMetadata := map[string]any{}
	for _, item := range blocksFromSources(sources) {
		block := item.Block
		if len(block.Labels) != 1 && block.Type != "package" {
			continue
		}
		switch block.Type {
		case "package":
			packageMetadata = blockSpec(block)
			if len(block.Labels) == 1 {
				packageMetadata["name"] = block.Labels[0]
			}
		case "input":
			inputs[block.Labels[0]] = blockSpec(block)
		case "export":
			spec := blockSpec(block)
			exports[block.Labels[0]] = spec["value"]
			exportMetadata[block.Labels[0]] = spec
		}
	}
	return packageMetadata, inputs, exports, exportMetadata
}

func packageCompileDescriptorDigest(resources []Resource, sources []*Source) string {
	packageMetadata, inputs, exports, exportMetadata := packageInterfaceMetadata(sources)
	declarations := make([]map[string]any, 0, len(resources))
	for _, resource := range resources {
		declarations = append(declarations, map[string]any{
			"kind": resource.Kind, "name": resource.Name, "spec": resource.Spec,
		})
	}
	sort.Slice(declarations, func(i, j int) bool {
		if declarations[i]["kind"].(string) != declarations[j]["kind"].(string) {
			return declarations[i]["kind"].(string) < declarations[j]["kind"].(string)
		}
		return declarations[i]["name"].(string) < declarations[j]["name"].(string)
	})
	return revisionHash("scenery.package-compile-descriptor\x00", map[string]any{
		"spec_revision": string(spec.CurrentRevision()),
		"package":       packageMetadata, "inputs": inputs, "exports": exports,
		"export_metadata": exportMetadata, "resources": declarations,
	})
}

type sourcedBlock struct {
	Source *Source
	Block  *Block
}

func blocksFromSources(sources []*Source) []sourcedBlock {
	var result []sourcedBlock
	for _, source := range sources {
		for _, block := range source.Blocks {
			result = append(result, sourcedBlock{Source: source, Block: block})
		}
	}
	return result
}

func compilePackageLogical(root, dir, module, logicalBase string) ([]Resource, []*Source, []Diagnostic) {
	paths, err := scn.SourceFiles(dir, false)
	if err != nil {
		return nil, nil, []Diagnostic{{Code: "SCN3004", Severity: "error", Message: err.Error()}}
	}
	if !containsBase(paths, scn.PackageFilename) {
		return nil, nil, []Diagnostic{{Code: "SCN3005", Severity: "error", Message: fmt.Sprintf("module %s is missing %s", module, scn.PackageFilename)}}
	}
	var sources []*Source
	var diagnostics []Diagnostic
	for _, path := range paths {
		var source *Source
		var diags []Diagnostic
		if logicalBase == "" {
			var syntaxDiagnostics []scn.Diagnostic
			source, syntaxDiagnostics = scn.Parse(root, path)
			diags = compilerSyntaxDiagnostics(syntaxDiagnostics)
		} else {
			relative, _ := filepath.Rel(dir, path)
			var syntaxDiagnostics []scn.Diagnostic
			source, syntaxDiagnostics = scn.ParseLogical(path, pathpkg.Join(logicalBase, filepath.ToSlash(relative)))
			diags = compilerSyntaxDiagnostics(syntaxDiagnostics)
			if source != nil {
				source.External = true
			}
		}
		if source != nil {
			sources = append(sources, source)
		}
		diagnostics = append(diagnostics, diags...)
	}
	diagnostics = append(diagnostics, validateAuthoredBlockSchemas(sources, true)...)
	packageCount := 0
	seen := map[string]bool{}
	var resources []Resource
	for _, item := range blocksFromSources(sources) {
		block := item.Block
		switch {
		case block.Type == "package":
			packageCount++
		case block.Type == "input" || block.Type == "export":
			// Package interface declarations are represented in module metadata, not standalone resources.
		case block.Type == "module":
			// Nested package instances are compiled by compileModuleInstance after
			// this package's own inputs have been resolved.
		case packageResourceKinds[block.Type]:
			resource, diag := resourceFromBlock(module, block, item.Source.ID)
			if diag != nil {
				diagnostics = append(diagnostics, *diag)
				continue
			}
			if seen[resource.Address] {
				diagnostics = append(diagnostics, diagnosticForBlock("SCN1103", "duplicate resource "+resource.Address, block))
				continue
			}
			seen[resource.Address] = true
			resources = append(resources, resource)
		default:
			diagnostics = append(diagnostics, diagnosticForBlock("SCN1005", "unknown package block "+block.Type, block))
		}
	}
	if packageCount != 1 {
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN3006", Severity: "error", Message: fmt.Sprintf("module %s requires exactly one package block; found %d", module, packageCount)})
	}
	resources, configDiagnostics := enrichPackageGoServiceSchemas(resources, sources)
	diagnostics = append(diagnostics, configDiagnostics...)
	return resources, sources, diagnostics
}

func resourceFromBlock(module string, block *Block, sourceID string) (Resource, *Diagnostic) {
	if len(block.Labels) != 1 {
		d := diagnosticForBlock("SCN1006", block.Type+" requires one label", block)
		return Resource{}, &d
	}
	name := block.Labels[0]
	spec := blockSpec(block)
	declarationRange := block.Range
	moduleChain := []string(nil)
	if module != "app" {
		moduleChain = moduleInstantiationChain(module)
	}
	attributeRanges := make(map[string]Range, len(block.AttributeRanges))
	for name, rng := range block.AttributeRanges {
		attributeRanges["/spec/"+escapeJSONPointer(name)] = rng
	}
	address := resourceAddress(module, block.Type, name)
	return Resource{Address: address, Kind: kindForBlock(block.Type), Name: name, Module: module, Spec: spec, Origin: Origin{
		Kind: "authored", SourceID: sourceID, DeclarationRange: &declarationRange, AttributeRanges: attributeRanges,
		ModuleChain: moduleChain, FieldProvenance: authoredFieldProvenance(block, "/spec", address, module),
	}}, nil
}

func moduleInstantiationChain(instance string) []string {
	parts := strings.Split(strings.Trim(instance, "/"), "/")
	chain := make([]string, 0, len(parts))
	parent := "app"
	for _, part := range parts {
		chain = append(chain, resourceAddress(parent, "module", part))
		if parent == "app" {
			parent = part
		} else {
			parent += "/" + part
		}
	}
	return chain
}

func blockSpec(block *Block) map[string]any {
	spec := make(map[string]any, len(block.Attributes)+len(block.Blocks))
	for name, expression := range block.Attributes {
		if runtimeKeyExpressionField(block.Type, name) {
			spec[name] = runtimeKeyExpressionValue(expression)
		} else {
			spec[name] = expressionValue(expression)
		}
	}
	for _, child := range block.Blocks {
		value := blockSpec(child)
		if len(child.Labels) > 0 {
			// MCP capabilities have both an identity label and an explicit
			// public tool name. Preserve the latter; namedChildren reads the
			// explicit name while the label remains available for provenance.
			if child.Type == "capability" {
				if _, explicitName := value["name"]; explicitName {
					value["label"] = child.Labels[0]
				} else {
					value["name"] = child.Labels[0]
				}
			} else {
				value["name"] = child.Labels[0]
			}
		}
		if existing, ok := spec[child.Type]; ok {
			switch current := existing.(type) {
			case []any:
				spec[child.Type] = append(current, value)
			default:
				spec[child.Type] = []any{current, value}
			}
		} else {
			spec[child.Type] = value
		}
	}
	return spec
}

func runtimeKeyExpressionField(blockType, attribute string) bool {
	return (blockType == "idempotency" || blockType == "concurrency") && attribute == "key"
}

func runtimeKeyExpressionValue(expression Expression) any {
	if expression.Kind == "reference" {
		return map[string]any{"$expression": expression.Traversal}
	}
	if expression.Kind != "literal" {
		return map[string]any{"$expression": strings.TrimSpace(expression.Raw)}
	}
	values, ok := expression.Value.([]any)
	if !ok {
		return expression.Value
	}
	converted := make([]any, len(values))
	for index, value := range values {
		if reference := refString(value); reference != "" {
			converted[index] = map[string]any{"$expression": reference}
		} else {
			converted[index] = value
		}
	}
	return converted
}

func expressionValue(expression Expression) any {
	switch expression.Kind {
	case "reference":
		return map[string]any{"$ref": expression.Traversal}
	case "literal":
		return expression.Value
	default:
		return map[string]any{"$expression": strings.TrimSpace(expression.Raw)}
	}
}

func validateResources(root string, resources []Resource) []Diagnostic {
	diagnostics := validateResourceSchemas(resources)
	diagnostics = append(diagnostics, validateTypeSystem(resources)...)
	diagnostics = append(diagnostics, validateConstraints(resources)...)
	diagnostics = append(diagnostics, validateGoServiceConfiguration(resources)...)
	diagnostics = append(diagnostics, validateGoGeneratedNames(resources)...)
	diagnostics = append(diagnostics, validateGoTargets(root, resources)...)
	diagnostics = append(diagnostics, validateRustTargets(root, resources)...)
	diagnostics = append(diagnostics, validateJSTargets(root, resources)...)
	diagnostics = append(diagnostics, validatePythonTargets(root, resources)...)
	diagnostics = append(diagnostics, validateSecurityResources(resources)...)
	diagnostics = append(diagnostics, validateReferences(resources)...)
	diagnostics = append(diagnostics, validateResourceSemantics(resources)...)
	diagnostics = append(diagnostics, validateDataSemantics(resources)...)
	diagnostics = append(diagnostics, validateUISemantics(root, resources)...)
	diagnostics = append(diagnostics, validateMCPAssistantPaths(root, resources)...)
	byAddress := make(map[string]Resource, len(resources))
	for _, resource := range resources {
		if previous, ok := byAddress[resource.Address]; ok {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN1104", Severity: "error", Message: "duplicate resource address " + resource.Address, Address: resource.Address, Related: []Related{{Address: previous.Address}}})
		}
		byAddress[resource.Address] = resource
	}
	diagnostics = append(diagnostics, validateHTTPResources(resources)...)
	diagnostics = append(diagnostics, validateTypeScriptResources(resources)...)
	return diagnostics
}

func canonicalRoute(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "*") || httpPathTailPattern.MatchString(part) {
			parts[i] = "{...}"
		} else if strings.HasPrefix(part, ":") || (strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}")) {
			parts[i] = "{}"
		}
	}
	return strings.Join(parts, "/")
}

func refString(value any) string {
	m, _ := value.(map[string]any)
	ref, _ := m["$ref"].(string)
	return ref
}

func literalStringList(block *Block, name string) []string {
	expression, ok := block.Attributes[name]
	if !ok {
		return nil
	}
	values, ok := expression.Value.([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if item, ok := value.(string); ok {
			result = append(result, item)
		}
	}
	return result
}

// globMatcher holds pattern segments split once. A workspace-revision walk
// tests every file against the same constant include/exclude patterns, so
// splitting them per file is pure repeated work.
type globMatcher [][]string

func newGlobMatcher(patterns []string) globMatcher {
	if len(patterns) == 0 {
		return nil
	}
	matcher := make(globMatcher, 0, len(patterns))
	for _, pattern := range patterns {
		matcher = append(matcher, strings.Split(filepath.ToSlash(pattern), "/"))
	}
	return matcher
}

func (m globMatcher) matches(value string) bool {
	if len(m) == 0 {
		return false
	}
	var storage [16]string
	return m.matchesSegments(splitGlobValue(value, storage[:0]))
}

func (m globMatcher) matchesSegments(segments []string) bool {
	for _, pattern := range m {
		if matchGlobSegments(pattern, segments) {
			return true
		}
	}
	return false
}

// coversDirectory reports whether one pattern matches every path beneath
// directory, which is the case for a pattern that names the directory segment
// by segment and ends in `**`. It is deliberately conservative: a pattern of
// another shape may cover the directory too, and the directory is then walked.
func (m globMatcher) coversDirectory(directory string) bool {
	if len(m) == 0 {
		return false
	}
	var storage [16]string
	segments := splitGlobValue(directory, storage[:0])
	for _, pattern := range m {
		if len(pattern) != len(segments)+1 || pattern[len(segments)] != "**" {
			continue
		}
		covered := true
		for index, segment := range segments {
			if pattern[index] == "**" || !matchGlobSegment(pattern[index], segment) {
				covered = false
				break
			}
		}
		if covered {
			return true
		}
	}
	return false
}

// Common workspace paths fit on the caller's stack. Deeper paths allocate one
// correctly sized slice, preserving empty segments and the same glob grammar.
func splitGlobValue(value string, storage []string) []string {
	value = filepath.ToSlash(value)
	count := strings.Count(value, "/") + 1
	if cap(storage) < count {
		storage = make([]string, 0, count)
	}
	for segment := range strings.SplitSeq(value, "/") {
		storage = append(storage, segment)
	}
	return storage
}

func matchGlobSegments(pattern, value []string) bool {
	if len(pattern) == 0 {
		return len(value) == 0
	}
	if pattern[0] == "**" {
		for index := 0; index <= len(value); index++ {
			if matchGlobSegments(pattern[1:], value[index:]) {
				return true
			}
		}
		return false
	}
	if len(value) == 0 {
		return false
	}
	return matchGlobSegment(pattern[0], value[0]) && matchGlobSegments(pattern[1:], value[1:])
}

// matchGlobSegment matches `*`/`?` with rune semantics. Walk UTF-8 byte
// boundaries directly so even long filenames need no temporary rune slices.
func matchGlobSegment(pattern, value string) bool {
	patternIndex, valueIndex := 0, 0
	starPattern, starValue := -1, 0
	for valueIndex < len(value) {
		if patternIndex < len(pattern) && pattern[patternIndex] == '*' {
			starPattern, starValue = patternIndex, valueIndex
			patternIndex++
			continue
		}
		if patternIndex < len(pattern) {
			patternRune, patternWidth := utf8.DecodeRuneInString(pattern[patternIndex:])
			valueRune, valueWidth := utf8.DecodeRuneInString(value[valueIndex:])
			if patternRune == '?' || patternRune == valueRune {
				patternIndex += patternWidth
				valueIndex += valueWidth
				continue
			}
		}
		if starPattern < 0 {
			return false
		}
		_, width := utf8.DecodeRuneInString(value[starValue:])
		starValue += width
		patternIndex, valueIndex = starPattern+1, starValue
	}
	for patternIndex < len(pattern) && pattern[patternIndex] == '*' {
		patternIndex++
	}
	return patternIndex == len(pattern)
}

func containsBase(paths []string, base string) bool {
	for _, path := range paths {
		if filepath.Base(path) == base {
			return true
		}
	}
	return false
}
func hasErrors(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == "error" {
			return true
		}
	}
	return false
}
func sourceIDForRange(rng Range) string { return rng.SourceID }
func diagnosticForBlock(code, message string, block *Block) Diagnostic {
	rng := block.Range
	return Diagnostic{Code: code, Severity: "error", Message: message, Range: &rng}
}
