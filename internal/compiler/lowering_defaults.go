package compiler

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
)

const (
	defaultRustToolchainVersion   = "1.99.1"
	defaultJSToolchainVersion     = "1.3.14"
	defaultPythonToolchainVersion = "3.14.6"
)

var synthesizableBuiltinProviders = map[string]string{
	"postgres": "registry.scenery.dev/core/postgres",
	"storage":  "registry.scenery.dev/core/storage",
	"durable":  "registry.scenery.dev/core/durable",
}

func collectBuiltinProviderReferences(sources []*Source) map[string]Range {
	found := map[string]Range{}
	var visitValue func(val any, rng Range)
	visitValue = func(val any, rng Range) {
		switch typed := val.(type) {
		case map[string]any:
			if ref := refString(typed); strings.HasPrefix(ref, "provider.") {
				name := strings.TrimPrefix(ref, "provider.")
				if _, ok := synthesizableBuiltinProviders[name]; ok {
					if _, exists := found[name]; !exists {
						found[name] = rng
					}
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
		if source == nil || source.External {
			continue
		}
		for _, block := range source.Blocks {
			visitBlock(block)
		}
	}
	return found
}

// synthesizeBuiltinProviders materializes canonical `app/provider/<name>`
// resources whenever `provider.postgres`, `provider.storage`, or
// `provider.durable` is referenced without an explicit `provider` declaration.
func synthesizeBuiltinProviders(root string, rootSources []*Source, validModules []*Block, resources []Resource, lockfile *Lockfile, precompiled precompiledPackages) []Resource {
	explicit := map[string]bool{}
	for _, resource := range resources {
		if resource.Kind == "scenery.provider" && resource.Module == "app" {
			explicit[resource.Name] = true
		}
	}
	allSources := append([]*Source(nil), rootSources...)
	for _, module := range validModules {
		if module == nil || len(module.Labels) != 1 {
			continue
		}
		sourcePath, err := requireLiteralString(module, "source")
		if err != nil {
			continue
		}
		location, err := resolveModuleLocation(root, root, sourcePath, lockfile)
		if err != nil || location.LockEntry != nil {
			continue
		}
		allSources = append(allSources, precompiled.peekSources(root, location.Directory, module.Labels[0], location.LogicalBase)...)
	}
	refs := collectBuiltinProviderReferences(allSources)
	if len(refs) == 0 {
		return resources
	}
	names := make([]string, 0, len(refs))
	for name := range refs {
		if !explicit[name] {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return resources
	}
	sort.Strings(names)
	result := append([]Resource(nil), resources...)
	for _, name := range names {
		rng := refs[name]
		source := synthesizableBuiltinProviders[name]
		address := resourceAddress("app", "provider", name)
		result = append(result, Resource{
			Address: address,
			Kind:    "scenery.provider",
			Name:    name,
			Module:  "app",
			Spec:    map[string]any{"source": source},
			Origin: Origin{
				Kind:             "expanded",
				SourceID:         rng.SourceID,
				DeclarationRange: &rng,
				ModuleChain:      []string{"app"},
				FieldProvenance: map[string]FieldProvenance{
					"/spec/source": {
						Kind:            "default",
						DeclaredAt:      &rng,
						ProvidedBy:      "scenery.provider",
						SourceAddress:   address,
						Transformations: []string{"builtin_provider_default"},
					},
				},
			},
		})
	}
	return result
}

type inferredGoMod struct {
	present    bool
	importPath string
	version    string
}

func readWorkspaceGoMod(root string) inferredGoMod {
	if root == "" {
		return inferredGoMod{}
	}
	modPath := filepath.Join(root, "go.mod")
	info, err := observedLstat(modPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return inferredGoMod{}
	}
	if rejectPathSymlinks(root, modPath) != nil {
		return inferredGoMod{}
	}
	data, err := observedReadFile(modPath)
	if err != nil {
		return inferredGoMod{}
	}
	parsed, err := modfile.Parse("go.mod", data, nil)
	if err != nil || parsed == nil {
		parsed, err = modfile.ParseLax("go.mod", data, nil)
		if err != nil || parsed == nil {
			return inferredGoMod{present: true}
		}
	}
	out := inferredGoMod{present: true}
	if parsed.Module != nil {
		out.importPath = strings.TrimSpace(parsed.Module.Mod.Path)
	}
	if parsed.Toolchain != nil && strings.TrimSpace(parsed.Toolchain.Name) != "" {
		out.version = strings.TrimPrefix(strings.TrimSpace(parsed.Toolchain.Name), "go")
	} else if parsed.Go != nil && strings.TrimSpace(parsed.Go.Version) != "" {
		out.version = strings.TrimPrefix(strings.TrimSpace(parsed.Go.Version), "go")
	}
	return out
}

func regularWorkspaceFileExists(root, rel string) bool {
	if root == "" || rel == "" {
		return false
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	info, err := observedLstat(full)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false
	}
	return rejectPathSymlinks(root, full) == nil
}

func readCargoPackageName(root, relDir string) string {
	if root == "" || relDir == "" {
		return ""
	}
	rel := filepath.ToSlash(filepath.Join(relDir, "Cargo.toml"))
	full := filepath.Join(root, filepath.FromSlash(rel))
	info, err := observedLstat(full)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ""
	}
	if rejectPathSymlinks(root, full) != nil {
		return ""
	}
	data, err := observedReadFile(full)
	if err != nil {
		return ""
	}
	return parseCargoPackageName(string(data))
}

func parseCargoPackageName(contents string) string {
	inPackage := false
	for rawLine := range strings.SplitSeq(contents, "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSpace(line[1 : len(line)-1])
			section = strings.Trim(section, `"'`)
			inPackage = section == "package"
			continue
		}
		if !inPackage {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.Trim(strings.TrimSpace(key), `"'`)
		if key != "name" {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			return val[1 : len(val)-1]
		}
	}
	return ""
}

func stripTOMLComment(line string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if c == '\\' && quote == '"' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' {
			return line[:i]
		}
	}
	return line
}

func synthesizedRootResource(application *Block, kindBlock, name string, spec map[string]any, transformation string) Resource {
	address := resourceAddress("app", kindBlock, name)
	kind := kindForBlock(kindBlock)
	var declRange *Range
	var sourceID string
	if application != nil {
		rng := application.Range
		declRange = &rng
		sourceID = rng.SourceID
	}
	origin := Origin{
		Kind:             "expanded",
		SourceID:         sourceID,
		DeclarationRange: declRange,
		ModuleChain:      []string{"app"},
		FieldProvenance:  map[string]FieldProvenance{},
	}
	prov := FieldProvenance{
		Kind:            "default",
		DeclaredAt:      declRange,
		ProvidedBy:      kind,
		SourceAddress:   address,
		Transformations: []string{transformation},
	}
	for field, val := range spec {
		setFieldProvenance(&origin, "/spec/"+escapeJSONPointer(field), val, prov)
	}
	return Resource{
		Address: address,
		Kind:    kind,
		Name:    name,
		Module:  "app",
		Spec:    spec,
		Origin:  origin,
	}
}

// synthesizeDefaultToolchainsAndTargets lowers omitted Go, Rust, JS/TS, and
// Python workspace/toolchain/target blocks when the application declares
// services in those runtimes.
func synthesizeDefaultToolchainsAndTargets(root string, application *Block, resources []Resource) []Resource {
	result := append([]Resource(nil), resources...)
	occupied := make(map[string]bool, len(result))
	var (
		hasGoService, hasGoContract         bool
		hasRustService, hasJSService, hasPy bool
		goModules, goToolchains, goTargets  []Resource
		rustWorkspaces, rustToolchains      []Resource
		rustTargets                         []Resource
		jsWorkspaces, jsToolchains          []Resource
		jsTargets                           []Resource
		pyWorkspaces, pyToolchains          []Resource
		pyTargets                           []Resource
		moduleByInstance                    = map[string]Resource{}
	)
	if application != nil {
		for _, child := range application.Blocks {
			if child.Type == "go_contract" {
				hasGoContract = true
			}
		}
	}
	for _, r := range result {
		occupied[r.Address] = true
		switch r.Kind {
		case "scenery.module":
			moduleByInstance[moduleInstancePath(r)] = r
			if metadata, _ := r.Spec["package"].(map[string]any); metadata["go_contract"] != nil {
				hasGoContract = true
			}
		case "scenery.service":
			rt := stringValue(r.Spec["runtime"])
			switch {
			case rt == "go":
				hasGoService = true
			case rt == "rust":
				hasRustService = true
			case IsJSRuntime(rt):
				hasJSService = true
			case IsPythonRuntime(rt):
				hasPy = true
			}
		case "scenery.go-module":
			goModules = append(goModules, r)
		case "scenery.go-toolchain":
			goToolchains = append(goToolchains, r)
		case "scenery.go-target":
			goTargets = append(goTargets, r)
		case "scenery.rust-workspace":
			rustWorkspaces = append(rustWorkspaces, r)
		case "scenery.rust-toolchain":
			rustToolchains = append(rustToolchains, r)
		case "scenery.rust-target":
			rustTargets = append(rustTargets, r)
		case "scenery.js-workspace":
			jsWorkspaces = append(jsWorkspaces, r)
		case "scenery.js-toolchain":
			jsToolchains = append(jsToolchains, r)
		case "scenery.js-target":
			jsTargets = append(jsTargets, r)
		case "scenery.python-workspace":
			pyWorkspaces = append(pyWorkspaces, r)
		case "scenery.python-toolchain":
			pyToolchains = append(pyToolchains, r)
		case "scenery.python-target":
			pyTargets = append(pyTargets, r)
		}
	}

	addSynthesized := func(res Resource) Resource {
		occupied[res.Address] = true
		result = append(result, res)
		return res
	}

	// Go module, toolchain, and targets (inferred from go.mod when present or
	// when explicit Go workspace blocks are partially authored).
	if hasGoService || hasGoContract || len(goTargets) > 0 || len(goModules) > 0 || len(goToolchains) > 0 {
		var goMod inferredGoMod
		if len(goModules) == 0 || len(goToolchains) == 0 {
			goMod = readWorkspaceGoMod(root)
		}
		if len(goModules) == 0 && goMod.importPath != "" && !occupied["app/go_module/application"] {
			mod := addSynthesized(synthesizedRootResource(application, "go_module", "application", map[string]any{
				"root":        ".",
				"import_path": goMod.importPath,
			}, "go_mod_default"))
			goModules = append(goModules, mod)
		}
		if len(goToolchains) == 0 && (goMod.present || len(goModules) > 0 || len(goTargets) > 0) && !occupied["app/go_toolchain/application"] {
			tc := addSynthesized(synthesizedRootResource(application, "go_toolchain", "application", map[string]any{
				"version": goMod.version,
			}, "go_mod_default"))
			goToolchains = append(goToolchains, tc)
		}
		if hasGoService && len(goTargets) == 0 && len(goModules) > 0 && len(goToolchains) == 1 {
			selectedMod := goModules[0]
			for _, candidate := range goModules {
				if filepath.ToSlash(filepath.Clean(stringValue(candidate.Spec["root"]))) == "." {
					selectedMod = candidate
					break
				}
			}
			tc := goToolchains[0]
			for _, targetSpec := range []struct{ name, role string }{
				{"development", "development"},
				{"production", "artifact"},
			} {
				addr := resourceAddress("app", "go_target", targetSpec.name)
				if occupied[addr] {
					continue
				}
				addSynthesized(synthesizedRootResource(application, "go_target", targetSpec.name, map[string]any{
					"role":      targetSpec.role,
					"platform":  "host",
					"toolchain": map[string]any{"$ref": "go_toolchain." + tc.Name},
					"module":    map[string]any{"$ref": "go_module." + selectedMod.Name},
					"packages":  []any{"./..."},
					"cgo":       "disabled",
				}, "default_target"))
			}
		}
	}

	// Rust workspace, toolchain, and targets.
	if hasRustService {
		if len(rustToolchains) == 0 && !occupied["app/rust_toolchain/application"] {
			tc := addSynthesized(synthesizedRootResource(application, "rust_toolchain", "application", map[string]any{
				"version": defaultRustToolchainVersion,
			}, "default_toolchain"))
			rustToolchains = append(rustToolchains, tc)
		}
		if len(rustWorkspaces) == 0 {
			if regularWorkspaceFileExists(root, "Cargo.toml") {
				if !occupied["app/rust_workspace/application"] {
					ws := addSynthesized(synthesizedRootResource(application, "rust_workspace", "application", map[string]any{
						"root": ".",
					}, "default_workspace"))
					rustWorkspaces = append(rustWorkspaces, ws)
				}
			} else {
				seenDirs := map[string]bool{}
				var dirs []string
				for _, r := range result {
					if r.Kind != "scenery.service" || stringValue(r.Spec["runtime"]) != "rust" {
						continue
					}
					mod := moduleByInstance[r.Module]
					dir := strings.TrimSpace(stringValue(mod.Spec["workspace_package_root"]))
					if dir != "" && !seenDirs[dir] {
						seenDirs[dir] = true
						dirs = append(dirs, dir)
					}
				}
				sort.Strings(dirs)
				if len(dirs) == 0 {
					dirs = []string{"."}
				}
				for _, dir := range dirs {
					label := "application"
					if len(dirs) > 1 {
						label = sanitizeSynthesizedLabel(dir)
					}
					if occupied[resourceAddress("app", "rust_workspace", label)] {
						continue
					}
					ws := addSynthesized(synthesizedRootResource(application, "rust_workspace", label, map[string]any{
						"root": dir,
					}, "default_workspace"))
					rustWorkspaces = append(rustWorkspaces, ws)
				}
			}
		}
		if len(rustTargets) == 0 && len(rustToolchains) == 1 && len(rustWorkspaces) > 0 {
			tc := rustToolchains[0]
			for _, ws := range rustWorkspaces {
				for _, targetSpec := range []struct{ suffix, role string }{
					{"development", "development"},
					{"production", "artifact"},
				} {
					name := targetSpec.suffix
					if len(rustWorkspaces) > 1 {
						name = ws.Name + "_" + targetSpec.suffix
					}
					if occupied[resourceAddress("app", "rust_target", name)] {
						continue
					}
					addSynthesized(synthesizedRootResource(application, "rust_target", name, map[string]any{
						"role":      targetSpec.role,
						"workspace": map[string]any{"$ref": "rust_workspace." + ws.Name},
						"toolchain": map[string]any{"$ref": "rust_toolchain." + tc.Name},
					}, "default_target"))
				}
			}
		}
	}

	// JS/TS workspace, toolchain, and targets.
	if hasJSService {
		if len(jsWorkspaces) == 0 && !occupied["app/js_workspace/application"] {
			ws := addSynthesized(synthesizedRootResource(application, "js_workspace", "application", map[string]any{
				"root": ".",
			}, "default_workspace"))
			jsWorkspaces = append(jsWorkspaces, ws)
		}
		if len(jsToolchains) == 0 && !occupied["app/js_toolchain/application"] {
			tc := addSynthesized(synthesizedRootResource(application, "js_toolchain", "application", map[string]any{
				"version": defaultJSToolchainVersion,
			}, "default_toolchain"))
			jsToolchains = append(jsToolchains, tc)
		}
		if len(jsTargets) == 0 && len(jsWorkspaces) == 1 && len(jsToolchains) == 1 {
			ws, tc := jsWorkspaces[0], jsToolchains[0]
			for _, targetSpec := range []struct{ name, role string }{
				{"development", "development"},
				{"production", "artifact"},
			} {
				if occupied[resourceAddress("app", "js_target", targetSpec.name)] {
					continue
				}
				addSynthesized(synthesizedRootResource(application, "js_target", targetSpec.name, map[string]any{
					"role":      targetSpec.role,
					"workspace": map[string]any{"$ref": "js_workspace." + ws.Name},
					"toolchain": map[string]any{"$ref": "js_toolchain." + tc.Name},
				}, "default_target"))
			}
		}
	}

	// Python workspace, toolchain, and targets.
	if hasPy {
		if len(pyWorkspaces) == 0 && !occupied["app/python_workspace/application"] {
			ws := addSynthesized(synthesizedRootResource(application, "python_workspace", "application", map[string]any{
				"root": ".",
			}, "default_workspace"))
			pyWorkspaces = append(pyWorkspaces, ws)
		}
		if len(pyToolchains) == 0 && !occupied["app/python_toolchain/application"] {
			tc := addSynthesized(synthesizedRootResource(application, "python_toolchain", "application", map[string]any{
				"version": defaultPythonToolchainVersion,
			}, "default_toolchain"))
			pyToolchains = append(pyToolchains, tc)
		}
		if len(pyTargets) == 0 && len(pyWorkspaces) == 1 && len(pyToolchains) == 1 {
			ws, tc := pyWorkspaces[0], pyToolchains[0]
			for _, targetSpec := range []struct{ name, role string }{
				{"development", "development"},
				{"production", "artifact"},
			} {
				if occupied[resourceAddress("app", "python_target", targetSpec.name)] {
					continue
				}
				addSynthesized(synthesizedRootResource(application, "python_target", targetSpec.name, map[string]any{
					"role":      targetSpec.role,
					"workspace": map[string]any{"$ref": "python_workspace." + ws.Name},
					"toolchain": map[string]any{"$ref": "python_toolchain." + tc.Name},
				}, "default_target"))
			}
		}
	}

	return result
}

func sanitizeSynthesizedLabel(path string) string {
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c)
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
		case c >= '0' && c <= '9':
			if b.Len() == 0 {
				b.WriteString("m_")
			}
			b.WriteByte(c)
		default:
			if b.Len() > 0 {
				b.WriteByte('_')
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "application"
	}
	return out
}

// applyServiceAndContractCoordinateDefaults infers omitted package contract
// coordinates (`go_contract.import_path`, `rust_contract.crate`,
// `js_contract.entry`, `python_contract.entry`), default service constructors,
// and default operation handler methods from the owning service runtime.
func applyServiceAndContractCoordinateDefaults(root string, resources []Resource) {
	type goModuleOwner struct {
		root       string
		importPath string
	}
	var goModules []goModuleOwner
	servicesByAddress := map[string]Resource{}
	runtimesByInstance := map[string]map[string]bool{}

	for index := range resources {
		resource := &resources[index]
		switch resource.Kind {
		case "scenery.go-module":
			goModules = append(goModules, goModuleOwner{
				root:       filepath.ToSlash(filepath.Clean(stringValue(resource.Spec["root"]))),
				importPath: strings.TrimSuffix(strings.TrimSpace(stringValue(resource.Spec["import_path"])), "/"),
			})
		case "scenery.service":
			rt := strings.TrimSpace(stringValue(resource.Spec["runtime"]))
			if runtimesByInstance[resource.Module] == nil {
				runtimesByInstance[resource.Module] = map[string]bool{}
			}
			if rt != "" {
				runtimesByInstance[resource.Module][rt] = true
			}
			impl, _ := resource.Spec["implementation"].(map[string]any)
			if stringValue(impl["constructor"]) == "" {
				if ctor := defaultConstructorForRuntime(rt); ctor != "" {
					if impl == nil {
						impl = map[string]any{}
					} else {
						impl = cloneMapValue(impl)
					}
					impl["constructor"] = ctor
					resource.Spec["implementation"] = impl
					setFieldProvenance(&resource.Origin, "/spec/implementation", impl, FieldProvenance{
						Kind:            "default",
						DeclaredAt:      resource.Origin.DeclarationRange,
						ProvidedBy:      "scenery.service",
						SourceAddress:   resource.Address,
						Transformations: []string{"runtime_constructor_default"},
					})
				}
			}
			servicesByAddress[resource.Address] = *resource
		}
	}

	owningGoImport := func(pkgRel string) string {
		bestImport := ""
		bestLen := -1
		for _, mod := range goModules {
			if mod.importPath == "" {
				continue
			}
			if mod.root == "" || mod.root == "." {
				if bestLen < 0 {
					bestImport = mod.importPath + "/" + pkgRel
					bestLen = 0
				}
				continue
			}
			if pkgRel == mod.root && len(mod.root) > bestLen {
				bestImport = mod.importPath
				bestLen = len(mod.root)
				continue
			}
			if trimmed, ok := strings.CutPrefix(pkgRel, mod.root+"/"); ok && len(mod.root) > bestLen {
				bestImport = mod.importPath + "/" + trimmed
				bestLen = len(mod.root)
			}
		}
		return bestImport
	}

	// Default operation handler methods once services are indexed.
	for index := range resources {
		op := &resources[index]
		if op.Kind != "scenery.operation" {
			continue
		}
		handler, _ := op.Spec["handler"].(map[string]any)
		if stringValue(handler["method"]) != "" {
			continue
		}
		svcAddr := resolveResourceRef(*op, refString(op.Spec["service"]), "service")
		svc, ok := servicesByAddress[svcAddr]
		if !ok {
			continue
		}
		method := defaultHandlerMethodForRuntime(strings.TrimSpace(stringValue(svc.Spec["runtime"])), op.Name)
		if method == "" {
			continue
		}
		if handler == nil {
			handler = map[string]any{}
		} else {
			handler = cloneMapValue(handler)
		}
		handler["method"] = method
		op.Spec["handler"] = handler
		setFieldProvenance(&op.Origin, "/spec/handler", handler, FieldProvenance{
			Kind:            "default",
			DeclaredAt:      op.Origin.DeclarationRange,
			ProvidedBy:      "scenery.operation",
			SourceAddress:   op.Address,
			Transformations: []string{"operation_handler_default"},
		})
	}

	// Default local module package contract coordinates.
	for index := range resources {
		mod := &resources[index]
		if mod.Kind != "scenery.module" || mod.Spec["locked_integrity"] != nil {
			continue
		}
		workspaceRoot := strings.TrimSpace(stringValue(mod.Spec["workspace_package_root"]))
		if workspaceRoot == "" {
			continue
		}
		instance := moduleInstancePath(*mod)
		runtimes := runtimesByInstance[instance]
		if len(runtimes) == 0 {
			continue
		}
		metadata := cloneMapValue(mod.Spec["package"])
		if metadata == nil {
			metadata = map[string]any{}
		}
		changed := false
		setContractProv := func(field string, value map[string]any) {
			metadata[field] = value
			changed = true
			setFieldProvenance(&mod.Origin, "/spec/package/"+field, value, FieldProvenance{
				Kind:            "default",
				DeclaredAt:      mod.Origin.DeclarationRange,
				ProvidedBy:      "scenery.module",
				SourceAddress:   mod.Address,
				Transformations: []string{"package_contract_default"},
			})
		}

		if runtimes["go"] {
			goContract, _ := metadata["go_contract"].(map[string]any)
			if stringValue(goContract["import_path"]) == "" {
				if inferred := owningGoImport(filepath.ToSlash(filepath.Clean(workspaceRoot))); inferred != "" {
					updated := cloneMapValue(goContract)
					if updated == nil {
						updated = map[string]any{}
					}
					updated["import_path"] = inferred
					setContractProv("go_contract", updated)
				}
			}
		}
		if runtimes["rust"] {
			rustContract, _ := metadata["rust_contract"].(map[string]any)
			if stringValue(rustContract["crate"]) == "" {
				if crate := readCargoPackageName(root, workspaceRoot); crate != "" {
					updated := cloneMapValue(rustContract)
					if updated == nil {
						updated = map[string]any{}
					}
					updated["crate"] = crate
					setContractProv("rust_contract", updated)
				}
			}
		}
		if runtimes["ts"] || runtimes["js"] {
			jsContract, _ := metadata["js_contract"].(map[string]any)
			if stringValue(jsContract["entry"]) == "" {
				entry := "service.js"
				if runtimes["ts"] {
					entry = "service.ts"
				}
				updated := cloneMapValue(jsContract)
				if updated == nil {
					updated = map[string]any{}
				}
				updated["entry"] = entry
				setContractProv("js_contract", updated)
			}
		}
		if runtimes["python"] {
			pyContract, _ := metadata["python_contract"].(map[string]any)
			if stringValue(pyContract["entry"]) == "" {
				updated := cloneMapValue(pyContract)
				if updated == nil {
					updated = map[string]any{}
				}
				updated["entry"] = "service.py"
				setContractProv("python_contract", updated)
			}
		}
		if changed {
			mod.Spec["package"] = metadata
		}
	}
}

func defaultConstructorForRuntime(runtime string) string {
	switch runtime {
	case "go":
		return "NewService"
	case "ts", "js":
		return "newService"
	case "rust", "python":
		return "new_service"
	default:
		return ""
	}
}

func defaultHandlerMethodForRuntime(runtime, opName string) string {
	switch runtime {
	case "go":
		return goName(opName)
	case "ts", "js":
		return tsName(opName)
	case "rust", "python":
		return opName
	default:
		return ""
	}
}
