package compiler

import "strings"

// collectPackageModuleReferences returns all `module.<target>...` module names
// referenced anywhere in a package's `.scn` sources (both direct `$ref`
// traversals and wrapped type `$expression` references).
func collectPackageModuleReferences(sources []*Source) map[string]Range {
	targets := map[string]Range{}
	recordRef := func(ref string, rng Range) {
		if !strings.HasPrefix(ref, "module.") {
			return
		}
		parts := strings.Split(ref, ".")
		if len(parts) < 3 || parts[1] == "" {
			return
		}
		if _, exists := targets[parts[1]]; !exists {
			targets[parts[1]] = rng
		}
	}
	var visitValue func(val any, rng Range)
	visitValue = func(val any, rng Range) {
		switch typed := val.(type) {
		case map[string]any:
			if ref := refString(typed); ref != "" {
				recordRef(ref, rng)
				return
			}
			if raw, ok := typed["$expression"].(string); ok {
				for _, name := range typeExpressionNames(raw) {
					recordRef(name, rng)
				}
				return
			}
			for _, child := range typed {
				visitValue(child, rng)
			}
		case []any:
			for _, item := range typed {
				visitValue(item, rng)
			}
		}
	}
	var visitBlock func(block *Block)
	visitBlock = func(block *Block) {
		if block == nil {
			return
		}
		for _, expr := range block.Attributes {
			visitValue(expressionValue(expr), expr.Range)
		}
		for _, child := range block.Blocks {
			visitBlock(child)
		}
	}
	for _, source := range sources {
		if source == nil {
			continue
		}
		for _, block := range source.Blocks {
			visitBlock(block)
		}
	}
	return targets
}

// unresolvedRootSiblingDependencies reports whether a local root module
// references any sibling root module export (`module.<sibling>.*`) that has not
// finished compiling yet. Nested modules declared inside the package itself do
// not block root module ordering.
func unresolvedRootSiblingDependencies(root, moduleName string, module *Block, seenRootModules map[string]bool, rootModuleExports map[string]map[string]any, lockfile *Lockfile, precompiled precompiledPackages) bool {
	if module == nil {
		return false
	}
	sourcePath, err := requireLiteralString(module, "source")
	if err != nil {
		return false
	}
	location, err := resolveModuleLocation(root, root, sourcePath, lockfile)
	if err != nil || location.LockEntry != nil {
		return false
	}
	packageSources := precompiled.peekSources(root, location.Directory, moduleName, location.LogicalBase)
	nestedNames := map[string]bool{}
	for _, nested := range packageModuleBlocks(packageSources) {
		if len(nested.Labels) == 1 {
			nestedNames[nested.Labels[0]] = true
		}
	}
	for target := range collectPackageModuleReferences(packageSources) {
		if nestedNames[target] {
			// If target also exists in seenRootModules, let compilation proceed
			// immediately so compileModuleInstancePrecompiled reports the explicit
			// collision diagnostic instead of a cycle diagnostic.
			continue
		}
		if !seenRootModules[target] {
			continue
		}
		if rootModuleExports[target] == nil {
			return true
		}
	}
	return false
}

// validateExternalPackageIsolation ensures external/locked registry packages
// remain hermetic and cannot capture consumer application resources, shared
// root types, or root sibling module exports.
func validateExternalPackageIsolation(packageResources []Resource, packageSources []*Source, moduleBlock *Block) []Diagnostic {
	localTypes := map[string]bool{}
	for _, res := range packageResources {
		switch res.Kind {
		case "scenery.record":
			localTypes["record."+res.Name] = true
		case "scenery.enum":
			localTypes["enum."+res.Name] = true
		case "scenery.union":
			localTypes["union."+res.Name] = true
		}
	}
	nestedModules := map[string]bool{}
	for _, nested := range packageModuleBlocks(packageSources) {
		if len(nested.Labels) == 1 {
			nestedModules[nested.Labels[0]] = true
		}
	}
	var diagnostics []Diagnostic
	checkRef := func(ref, address, path string, blockRange *Range) {
		if ref == "" || primitiveTypes[ref] || deploymentOnlyTypes[ref] || strings.HasPrefix(ref, "std.") || strings.HasPrefix(ref, "var.") {
			return
		}
		parts := strings.Split(ref, ".")
		if len(parts) >= 2 && parts[0] == "module" {
			if len(parts) < 3 || !nestedModules[parts[1]] {
				diagnostics = append(diagnostics, Diagnostic{
					Code:     "SCN3010",
					Severity: "error",
					Message:  "external package cannot reference ambient sibling module " + ref + "; declare an explicit package input",
					Address:  address,
					Path:     path,
					Range:    blockRange,
				})
			}
			return
		}
		if len(parts) == 2 && rootResourceKinds[parts[0]] {
			diagnostics = append(diagnostics, Diagnostic{
				Code:     "SCN1207",
				Severity: "error",
				Message:  "external package cannot reference ambient application resource " + ref + "; declare an explicit package input",
				Address:  address,
				Path:     path,
				Range:    blockRange,
			})
			return
		}
		if len(parts) == 2 && (parts[0] == "record" || parts[0] == "enum" || parts[0] == "union") && !localTypes[ref] {
			diagnostics = append(diagnostics, Diagnostic{
				Code:     "SCN1203",
				Severity: "error",
				Message:  "external package cannot reference ambient application type " + ref,
				Address:  address,
				Path:     path,
				Range:    blockRange,
			})
		}
	}

	var walkSpec func(val any, address, path string, rng *Range)
	walkSpec = func(val any, address, path string, rng *Range) {
		switch typed := val.(type) {
		case map[string]any:
			if ref := refString(typed); ref != "" {
				checkRef(ref, address, path, rng)
				return
			}
			if raw, ok := typed["$expression"].(string); ok {
				for _, name := range typeExpressionNames(raw) {
					checkRef(name, address, path, rng)
				}
				return
			}
			for key, child := range typed {
				walkSpec(child, address, provenanceChildPath(path, key), rng)
			}
		case []any:
			for idx, item := range typed {
				walkSpec(item, address, provenanceChildPath(path, scnIntString(idx)), rng)
			}
		}
	}

	for _, res := range packageResources {
		walkSpec(res.Spec, res.Address, "/spec", res.Origin.DeclarationRange)
	}
	var modRange *Range
	if moduleBlock != nil {
		r := moduleBlock.Range
		modRange = &r
	}
	for _, item := range blocksFromSources(packageSources) {
		if item.Block.Type == "export" && len(item.Block.Labels) == 1 {
			spec := blockSpec(item.Block)
			walkSpec(spec["value"], "", "/spec/exports/"+escapeJSONPointer(item.Block.Labels[0]), modRange)
		}
	}
	return diagnostics
}

func scnIntString(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
