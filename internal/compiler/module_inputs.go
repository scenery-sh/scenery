package compiler

import (
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var resourceRefTypePattern = regexp.MustCompile(`^resource_ref\("([a-z][a-z0-9_]*)"\)$`)

type packageInputDeclaration struct {
	Name             string
	Type             string
	Phase            string
	Default          any
	DefaultRange     *Range
	DeclarationRange *Range
	AttributeRanges  map[string]Range
	Optional         bool
	Sensitive        bool
	Public           bool
	Requires         []string
	Constraints      map[string]any
}

// substituteResolvedModuleInputsWithProvenance replaces var references with
// resolved input values. A deferred input is an environment-configurable
// deployment input without a declared value: a Go service config field that
// references it is removed, because the runtime snapshot supplies it, and any
// other reference remains an unresolved-input error.
func substituteResolvedModuleInputsWithProvenance(packageResources []Resource, values map[string]any, provenance map[string]FieldProvenance, deferred map[string]bool) ([]Resource, []Diagnostic) {
	var diagnostics []Diagnostic
	resolved := make([]Resource, len(packageResources))
	for index, resource := range packageResources {
		resolved[index] = resource
		resolved[index].Spec = cloneStringAnyMap(resource.Spec)
		if resource.Kind == "scenery.service" && len(deferred) > 0 {
			if config, ok := resolved[index].Spec["config"].(map[string]any); ok {
				kept := make(map[string]any, len(config))
				for name, item := range config {
					if reference := refString(item); strings.HasPrefix(reference, "var.") && deferred[strings.TrimPrefix(reference, "var.")] {
						continue
					}
					kept[name] = item
				}
				resolved[index].Spec["config"] = kept
			}
		}
		value, unresolved := substituteModuleInputs(resolved[index].Spec, values)
		resolved[index].Spec, _ = value.(map[string]any)
		collectModuleInputFieldProvenance(&resolved[index], resource.Spec, "/spec", provenance)
		for _, name := range unresolved {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN3007", Severity: "error", Message: "resource references unresolved module input " + name, Address: resource.Address})
		}
	}
	return resolved, diagnostics
}

func resolveModuleInputValuesWithSourceProvenance(rootResources, packageResources []Resource, packageSources []*Source, module, sourceModule *Block, callerModule string) (map[string]any, map[string]FieldProvenance, []Diagnostic) {
	declarations := packageInputDeclarations(packageSources)
	provided := map[string]any{}
	if expression, ok := module.Attributes["inputs"]; ok {
		provided, _ = expression.Value.(map[string]any)
	}
	sourceProvided := map[string]any{}
	if sourceModule != nil {
		if expression, ok := sourceModule.Attributes["inputs"]; ok {
			sourceProvided, _ = expression.Value.(map[string]any)
		}
	}
	values := map[string]any{}
	provenance := map[string]FieldProvenance{}
	var diagnostics []Diagnostic
	for name := range provided {
		if _, ok := declarations[name]; !ok {
			diagnostics = append(diagnostics, diagnosticForBlock("SCN3008", "module supplies unknown input "+name, module))
		}
	}
	allResources := make(map[string]Resource, len(rootResources)+len(packageResources))
	for _, resource := range rootResources {
		allResources[resource.Address] = resource
	}
	for _, resource := range packageResources {
		allResources[resource.Address] = resource
	}
	for name, declaration := range declarations {
		if declaration.Public && (declaration.Sensitive || !ConfigurableDeploymentInput(declaration.Phase, declaration.Type, false)) {
			// Public inputs reach browsers; only non-sensitive deployment values qualify.
			diagnostics = append(diagnostics, diagnosticForBlock("SCN3408", "input "+name+" is public, so it must be a non-sensitive deployment-phase value", module))
		}
		value, exists := provided[name]
		if !exists {
			if declaration.Default != nil {
				value, exists = declaration.Default, true
				provenance[name] = FieldProvenance{Kind: "package_default", DeclaredAt: declaration.DefaultRange, Input: "var." + name, ProvidedBy: moduleInputProviderAddress(callerModule, module, name), Transformations: []string{"module_input_substitution"}}
			} else if declaration.Optional || ConfigurableDeploymentInput(declaration.Phase, declaration.Type, declaration.Sensitive) {
				continue
			}
		}
		if !exists {
			diagnostics = append(diagnostics, diagnosticForBlock("SCN3007", "module is missing required input "+name, module))
			continue
		}
		if message := validateModuleInputValue(declaration, value, allResources, callerModule); message != "" {
			diagnostics = append(diagnostics, diagnosticForBlock("SCN3008", fmt.Sprintf("module input %s: %s", name, message), module))
			continue
		}
		values[name] = cloneSemanticValue(value)
		if _, ok := provenance[name]; !ok {
			rng := module.AttributeRanges["inputs"]
			rangeModule := module
			if sourceModule != nil {
				if _, explicit := sourceProvided[name]; explicit {
					rangeModule = sourceModule
				}
			}
			if expression, exists := rangeModule.Attributes["inputs"]; exists {
				if valueRange, rangeExists := expression.ValueRanges["/"+escapeJSONPointer(name)]; rangeExists {
					rng = valueRange
				}
			}
			providedBy := moduleInputProviderAddress(callerModule, sourceModule, "")
			transformations := []string{"module_input_substitution"}
			if _, explicit := sourceProvided[name]; !explicit && sourceModule != nil {
				providedBy = "app/module_defaults/input/" + name
				transformations = append([]string{"module_defaults_inheritance"}, transformations...)
			}
			if reference := refString(sourceProvided[name]); reference != "" {
				providedBy = referenceProviderAddress(reference, callerModule)
				if strings.HasPrefix(reference, "module.") {
					transformations = append([]string{"module_export_substitution"}, transformations...)
				}
			}
			provenance[name] = FieldProvenance{Kind: "module_input", DeclaredAt: &rng, Input: "var." + name, ProvidedBy: providedBy, Transformations: transformations}
		}
	}

	return values, provenance, diagnostics
}

// ConfigurableDeploymentInput reports whether an input declaration is an
// environment-configurable value: a deployment-phase input holding a plain
// value or, when sensitive, a secret reference. Other resource references are
// typed wiring that environments never supply.
func ConfigurableDeploymentInput(phase, typeExpression string, sensitive bool) bool {
	if strings.TrimSpace(phase) != "deployment" {
		return false
	}
	typeExpression = strings.TrimSpace(typeExpression)
	if typeExpression == `resource_ref("secret")` {
		return sensitive
	}
	return !strings.Contains(typeExpression, "resource_ref(")
}

// ConfigurationKey is the environment configuration key of one module
// instance input, for example designs.weather_pack_root.
func ConfigurationKey(moduleInstance, input string) string {
	return strings.ReplaceAll(moduleInstance, "/", ".") + "." + input
}

// deferredConfigurationInputs names configurable deployment inputs the module
// instance leaves without a value. Their value comes from the selected
// environment at runtime; an absent required value fails runtime-candidate
// validation, not compilation.
func deferredConfigurationInputs(sources []*Source, values map[string]any) map[string]bool {
	deferred := map[string]bool{}
	for name, declaration := range packageInputDeclarations(sources) {
		if _, exists := values[name]; exists {
			continue
		}
		if ConfigurableDeploymentInput(declaration.Phase, declaration.Type, declaration.Sensitive) {
			deferred[name] = true
		}
	}
	return deferred
}

func packageInputDeclarations(sources []*Source) map[string]packageInputDeclaration {
	declarations := map[string]packageInputDeclaration{}
	for _, source := range sources {
		for _, block := range source.Blocks {
			if block.Type != "input" || len(block.Labels) != 1 {
				continue
			}
			declaration := packageInputDeclaration{Name: block.Labels[0]}
			declarationRange := block.Range
			declaration.DeclarationRange = &declarationRange
			declaration.AttributeRanges = make(map[string]Range, len(block.AttributeRanges))
			maps.Copy(declaration.AttributeRanges, block.AttributeRanges)
			if expression, ok := block.Attributes["type"]; ok {
				declaration.Type = strings.TrimSpace(expression.Raw)
			}
			if expression, ok := block.Attributes["default"]; ok {
				declaration.Default = expressionValue(expression)
				rng := expression.Range
				declaration.DefaultRange = &rng
			}
			if expression, ok := block.Attributes["phase"]; ok {
				declaration.Phase, _ = expression.Value.(string)
			}
			if expression, ok := block.Attributes["sensitive"]; ok {
				declaration.Sensitive, _ = expression.Value.(bool)
			}
			if expression, ok := block.Attributes["optional"]; ok {
				declaration.Optional, _ = expression.Value.(bool)
			}
			if expression, ok := block.Attributes["public"]; ok {
				declaration.Public, _ = expression.Value.(bool)
			}
			if expression, ok := block.Attributes["requires"]; ok {
				values, _ := expression.Value.([]any)
				for _, value := range values {
					if text, ok := value.(string); ok {
						declaration.Requires = append(declaration.Requires, text)
					}
				}
				sort.Strings(declaration.Requires)
			}
			declaration.Constraints = map[string]any{}
			for _, name := range []string{"minimum", "maximum", "min_length", "max_length", "pattern", "format", "min_items", "max_items", "unique_items"} {
				if expression, ok := block.Attributes[name]; ok {
					declaration.Constraints[name] = expressionValue(expression)
				}
			}
			declarations[declaration.Name] = declaration
		}
	}
	return declarations
}

func moduleInputProviderAddress(callerModule string, module *Block, input string) string {
	name := ""
	if module != nil && len(module.Labels) == 1 {
		name = module.Labels[0]
	}
	address := resourceAddress(callerModule, "module", name)
	if input != "" {
		address += "/input/" + input
	}
	return address
}

func collectModuleInputFieldProvenance(resource *Resource, authored any, path string, provenance map[string]FieldProvenance) {
	if resource == nil || len(provenance) == 0 {
		return
	}
	switch value := authored.(type) {
	case map[string]any:
		if reference := refString(value); strings.HasPrefix(reference, "var.") {
			if field, ok := provenance[strings.TrimPrefix(reference, "var.")]; ok {
				if resource.Origin.FieldProvenance == nil {
					resource.Origin.FieldProvenance = map[string]FieldProvenance{}
				}
				field.SourceAddress = resource.Address
				resource.Origin.FieldProvenance[path] = field
			}
			return
		}
		for name, child := range value {
			collectModuleInputFieldProvenance(resource, child, provenanceChildPath(path, name), provenance)
		}
	case []any:
		for index, child := range value {
			collectModuleInputFieldProvenance(resource, child, provenanceChildPath(path, strconv.Itoa(index)), provenance)
		}
	}
}

func validateModuleInputValue(declaration packageInputDeclaration, value any, resources map[string]Resource, callerModule string) string {
	if matches := resourceRefTypePattern.FindStringSubmatch(declaration.Type); matches != nil {
		reference := refString(value)
		if reference == "" {
			return "requires a typed resource reference"
		}
		address := reference
		parts := strings.Split(reference, ".")
		if !strings.Contains(reference, "/") {
			if len(parts) != 2 || parts[0] != matches[1] {
				return fmt.Sprintf("requires resource_ref(%q), got %q", matches[1], reference)
			}
			module := callerModule
			if rootResourceKinds[parts[0]] {
				module = "app"
			}
			address = resourceAddress(module, parts[0], parts[1])
		}
		resource, exists := resources[address]
		if !exists || resource.Kind != kindForBlock(matches[1]) {
			return "references an unavailable resource " + reference
		}
		available := stringListSet(resource.Spec["effective_capabilities"])
		for _, capability := range declaration.Requires {
			if !available[capability] {
				return "resource does not satisfy required capability " + capability
			}
		}
		return ""
	}
	if declaration.Type == "" {
		return "has no declared type"
	}
	if refString(value) != "" {
		return "requires a value, not a resource reference"
	}
	return ""
}

func substituteModuleInputs(value any, values map[string]any) (any, []string) {
	switch typed := value.(type) {
	case map[string]any:
		if len(typed) == 1 {
			if reference := refString(typed); strings.HasPrefix(reference, "var.") {
				name := strings.TrimPrefix(reference, "var.")
				replacement, ok := values[name]
				if !ok {
					return typed, []string{name}
				}
				return cloneSemanticValue(replacement), nil
			}
		}
		result := make(map[string]any, len(typed))
		var unresolved []string
		for key, item := range typed {
			resolved, missing := substituteModuleInputs(item, values)
			result[key] = resolved
			unresolved = append(unresolved, missing...)
		}
		return result, canonicalStrings(unresolved)
	case []any:
		result := make([]any, len(typed))
		var unresolved []string
		for index, item := range typed {
			resolved, missing := substituteModuleInputs(item, values)
			result[index] = resolved
			unresolved = append(unresolved, missing...)
		}
		return result, canonicalStrings(unresolved)
	default:
		return typed, nil
	}
}

func cloneSemanticValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneStringAnyMap(typed)
	case []any:
		result := make([]any, len(typed))
		for index, item := range typed {
			result[index] = cloneSemanticValue(item)
		}
		return result
	default:
		return typed
	}
}

func cloneStringAnyMap(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, item := range value {
		result[key] = cloneSemanticValue(item)
	}
	return result
}

// synthesizeModuleDefaultDatabases creates managed Postgres data_source
// resources for root modules that declare an `input "database"` without an
// explicit binding when `module_defaults { database_provider = provider.postgres }`
// is configured. Modules that explicitly supply `database` (or share another
// module's database) keep their explicit binding unchanged.
func synthesizeModuleDefaultDatabases(root string, validModules []*Block, moduleDefaults *Block, resources []Resource, lockfile *Lockfile, precompiled precompiledPackages) ([]Resource, map[string]string, []Diagnostic) {
	if moduleDefaults == nil {
		return resources, nil, nil
	}
	providerExpr, ok := moduleDefaults.Attributes["database_provider"]
	if !ok {
		return resources, nil, nil
	}
	providerRef := refString(expressionValue(providerExpr))
	if providerRef == "" {
		rng := providerExpr.Range
		return resources, nil, []Diagnostic{{Code: "SCN3008", Severity: "error", Message: "module_defaults.database_provider must reference a provider resource", Range: &rng}}
	}
	byAddress := resourcesByAddress(&Manifest{Resources: resources})
	providerAddress := resolveResourceRef(Resource{Module: "app"}, providerRef, "provider")
	provider, exists := byAddress[providerAddress]
	if !exists || provider.Kind != "scenery.provider" {
		rng := providerExpr.Range
		return resources, nil, []Diagnostic{{Code: "SCN3008", Severity: "error", Message: "module_defaults.database_provider references unknown provider " + providerRef, Range: &rng}}
	}
	if stringValue(provider.Spec["source"]) != "registry.scenery.dev/core/postgres" {
		rng := providerExpr.Range
		return resources, nil, []Diagnostic{{Code: "SCN3008", Severity: "error", Message: "module_defaults.database_provider requires a registry.scenery.dev/core/postgres provider", Range: &rng}}
	}

	defaultsHasDB := false
	if defaultsExpr, ok := moduleDefaults.Attributes["inputs"]; ok {
		if defaultsMap, ok := expressionValue(defaultsExpr).(map[string]any); ok {
			_, defaultsHasDB = defaultsMap["database"]
		}
	}

	autoDatabases := map[string]string{}
	var synthesized []Resource
	for _, module := range validModules {
		if len(module.Labels) != 1 || defaultsHasDB {
			continue
		}
		if expr, hasInputs := module.Attributes["inputs"]; hasInputs {
			if values, ok := expressionValue(expr).(map[string]any); ok {
				if _, explicit := values["database"]; explicit {
					continue
				}
			}
		}
		sourcePath, err := requireLiteralString(module, "source")
		if err != nil {
			continue
		}
		location, err := resolveModuleLocation(root, root, sourcePath, lockfile)
		if err != nil {
			continue
		}
		packageSources := precompiled.peekSources(root, location.Directory, module.Labels[0], location.LogicalBase)
		declarations := packageInputDeclarations(packageSources)
		dbInput, declaresDB := declarations["database"]
		if !declaresDB {
			continue
		}
		if strings.TrimSpace(dbInput.Type) != `resource_ref("data_source")` {
			continue
		}
		moduleName := module.Labels[0]
		dsName := moduleName + "_database"
		dsAddr := "app/data_source/" + dsName
		autoDatabases[moduleName] = "data_source." + dsName
		if _, alreadyExists := byAddress[dsAddr]; alreadyExists {
			continue
		}
		modRange := module.Range
		ds := Resource{
			Address: dsAddr,
			Module:  "app",
			Kind:    "scenery.data-source",
			Name:    dsName,
			Origin: Origin{
				Kind:             "expanded",
				SourceID:         modRange.SourceID,
				DeclarationRange: &modRange,
				ModuleChain:      []string{"app"},
				ExpansionLineage: []ExpansionStep{{
					Generator:               "app/module_defaults",
					GeneratorSchemaRevision: "scenery.source.module_defaults",
					Key:                     "database_provider:" + moduleName,
					SourceRange:             &modRange,
					ParentAddress:           "app/module/" + moduleName,
					Output:                  dsAddr,
				}},
			},
			Spec: map[string]any{
				"provider":             map[string]any{"$ref": providerRef},
				"lifecycle":            "managed",
				"require_capabilities": stringsToAny([]string{"sql.query/v1", "sql.transaction/v1"}),
				"config":               map[string]any{"database": moduleName},
			},
		}
		byAddress[dsAddr] = ds
		synthesized = append(synthesized, ds)
	}
	if len(synthesized) == 0 {
		return resources, autoDatabases, nil
	}
	combined := append(append([]Resource(nil), resources...), synthesized...)
	enriched, diags := enrichProviderInstances(combined)
	return enriched, autoDatabases, diags
}

// applyRootModuleDefaults overlays matching entries from the optional root
// `module_defaults { inputs = { ... } }` block onto a root module block.
// Defaults are applied only for input names declared by the target package and
// never override an input explicitly authored on the module block.
func applyRootModuleDefaults(root string, module, moduleDefaults *Block, autoDatabases map[string]string, lockfile *Lockfile, precompiled precompiledPackages) *Block {
	if module == nil || moduleDefaults == nil || len(module.Labels) != 1 {
		return module
	}
	autoDBRef := autoDatabases[module.Labels[0]]
	defaultsExpr, hasDefaultsInputs := moduleDefaults.Attributes["inputs"]
	defaultsMap, _ := expressionValue(defaultsExpr).(map[string]any)
	if (!hasDefaultsInputs || len(defaultsMap) == 0) && autoDBRef == "" {
		return module
	}
	sourcePath, err := requireLiteralString(module, "source")
	if err != nil {
		return module
	}
	location, err := resolveModuleLocation(root, root, sourcePath, lockfile)
	if err != nil {
		return module
	}
	packageSources := precompiled.peekSources(root, location.Directory, module.Labels[0], location.LogicalBase)
	declarations := packageInputDeclarations(packageSources)
	if len(declarations) == 0 {
		return module
	}

	explicit := map[string]any{}
	explicitRanges := map[string]Range{}
	inputsRange := defaultsExpr.Range
	if !hasDefaultsInputs {
		inputsRange = moduleDefaults.Range
	}
	if expr, exists := module.Attributes["inputs"]; exists {
		inputsRange = expr.Range
		if values, ok := expressionValue(expr).(map[string]any); ok {
			explicit = cloneStringAnyMap(values)
		}
		maps.Copy(explicitRanges, expr.ValueRanges)
	}

	added := false
	for name, value := range defaultsMap {
		if _, declared := declarations[name]; !declared {
			continue
		}
		if _, alreadySet := explicit[name]; alreadySet {
			continue
		}
		explicit[name] = cloneSemanticValue(value)
		if rng, ok := defaultsExpr.ValueRanges["/"+escapeJSONPointer(name)]; ok {
			explicitRanges["/"+escapeJSONPointer(name)] = rng
		}
		added = true
	}
	if autoDBRef != "" {
		if _, alreadySet := explicit["database"]; !alreadySet {
			explicit["database"] = map[string]any{"$ref": autoDBRef}
			explicitRanges["/database"] = moduleDefaults.Range
			added = true
		}
	}
	if !added {
		return module
	}

	merged := &Block{
		Type:            module.Type,
		Labels:          append([]string(nil), module.Labels...),
		Attributes:      make(map[string]Expression, len(module.Attributes)+1),
		AttributeRanges: make(map[string]Range, len(module.AttributeRanges)+1),
		Blocks:          module.Blocks,
		Range:           module.Range,
	}
	maps.Copy(merged.Attributes, module.Attributes)
	maps.Copy(merged.AttributeRanges, module.AttributeRanges)
	merged.Attributes["inputs"] = Expression{
		Kind:        "literal",
		Value:       explicit,
		Range:       inputsRange,
		ValueRanges: explicitRanges,
		Static:      true,
	}
	if _, hasRange := merged.AttributeRanges["inputs"]; !hasRange {
		merged.AttributeRanges["inputs"] = defaultsExpr.Range
	}
	return merged
}

func stringListSet(value any) map[string]bool {
	result := map[string]bool{}
	items, _ := value.([]any)
	for _, item := range items {
		if text, ok := item.(string); ok {
			result[text] = true
		}
	}
	return result
}
