package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/appconfig"
	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
)

type agentGraph struct {
	*compiler.Result
	resources map[string]graph.Resource
}

func loadAgentGraph(ctx context.Context, root string) (agentGraph, error) {
	return loadAgentGraphWith(ctx, root, compiler.CompileContext)
}

func loadAgentGraphDeclarations(ctx context.Context, root string) (agentGraph, error) {
	return loadAgentGraphWith(ctx, root, compiler.CompileDeclarationsUnvalidatedContext)
}

func loadAgentGraphWith(ctx context.Context, root string, compile func(context.Context, string) (*compiler.Result, error)) (agentGraph, error) {
	result, err := compile(ctx, root)
	if err != nil {
		return agentGraph{}, err
	}
	if !result.Valid() {
		return agentGraph{}, fmt.Errorf("failed_precondition: %s", firstCompilerDiagnostic(result.Diagnostics))
	}
	resources := map[string]graph.Resource{}
	for _, resource := range inspectProjectionResources(result) {
		resources[resource.Address] = resource
	}
	return agentGraph{result, resources}, nil
}

func (g agentGraph) ref(resource graph.Resource, field, kind string) graph.Resource {
	return g.resources[workerReference(resource, resource.Spec[field], kind)]
}

type agentModule struct {
	Name      string `json:"module"`
	Directory string `json:"directory"`
	Runtime   string `json:"runtime"`
}

func (g agentGraph) modules() ([]agentModule, error) {
	roots := map[string]string{"app": "."}
	for _, resource := range g.Manifest.Resources {
		if resource.Kind == "scenery.module" {
			roots[cp.ModuleInstancePath(resource)] = firstNonEmpty(inspectString(resource.Spec["workspace_package_root"]), inspectString(resource.Spec["source"]))
		}
	}
	modules := []agentModule{}
	seen := map[string]string{}
	for _, resource := range g.Manifest.Resources {
		if resource.Kind != "scenery.service" {
			continue
		}
		runtime := firstNonEmpty(inspectString(resource.Spec["runtime"]), "go")
		if previous, ok := seen[resource.Module]; ok {
			if previous != runtime {
				return nil, fmt.Errorf("failed_precondition: module %s declares multiple service runtimes", resource.Module)
			}
			continue
		}
		seen[resource.Module] = runtime
		dir := roots[resource.Module]
		if dir == "" {
			for _, source := range g.Sources {
				if source.ID == resource.Origin.SourceID {
					dir = filepath.Dir(source.Relative)
					break
				}
			}
		}
		modules = append(modules, agentModule{resource.Module, filepath.Clean(dir), runtime})
	}
	slices.SortFunc(modules, func(a, b agentModule) int { return strings.Compare(a.Name, b.Name) })
	return modules, nil
}

type agentResource struct {
	Address     string               `json:"address"`
	Kind        string               `json:"kind"`
	Spec        map[string]any       `json:"spec"`
	Declaration *agentSourceLocation `json:"declaration,omitempty"`
}

type agentServiceResource struct {
	Address     string                  `json:"address"`
	Kind        string                  `json:"kind"`
	Spec        map[string]any          `json:"spec"`
	Declaration *agentSourceLocation    `json:"declaration,omitempty"`
	Constructor agentConstructorContext `json:"constructor"`
	UsedBy      []agentUsageEdge        `json:"used_by"`
}

type agentOperationResource struct {
	Address     string                  `json:"address"`
	Kind        string                  `json:"kind"`
	Spec        map[string]any          `json:"spec"`
	Declaration *agentSourceLocation    `json:"declaration,omitempty"`
	Handler     agentHandlerContext     `json:"handler"`
	Effective   agentEffectiveOperation `json:"effective"`
	UsedBy      []agentUsageEdge        `json:"used_by"`
}

type agentTrackedResource struct {
	Address     string               `json:"address"`
	Kind        string               `json:"kind"`
	Spec        map[string]any       `json:"spec"`
	Declaration *agentSourceLocation `json:"declaration,omitempty"`
	UsedBy      []agentUsageEdge     `json:"used_by"`
}

type agentFocusContext struct {
	Target      string                   `json:"target"`
	Address     string                   `json:"address"`
	Kind        string                   `json:"kind"`
	Declaration *agentSourceLocation     `json:"declaration,omitempty"`
	Handler     *agentHandlerContext     `json:"handler,omitempty"`
	Effective   *agentEffectiveOperation `json:"effective,omitempty"`
	UsedBy      []agentUsageEdge         `json:"used_by"`
}

func (g agentGraph) resourceBrief(resource graph.Resource) agentResource {
	return agentResource{
		Address:     resource.Address,
		Kind:        resource.Kind,
		Spec:        resource.Spec,
		Declaration: g.declarationLocation(resource),
	}
}

type agentRoute struct {
	Binding        string `json:"binding"`
	Operation      string `json:"operation"`
	Method         string `json:"method"`
	Path           string `json:"path"`
	Authentication string `json:"authentication"`
	Authorization  string `json:"authorization"`
}

func (g agentGraph) route(binding graph.Resource) agentRoute {
	spec, _ := binding.Spec["http"].(map[string]any)
	gateway := g.ref(binding, "gateway", "http_gateway")
	return agentRoute{binding.Address, g.ref(binding, "operation", "operation").Address,
		strings.ToUpper(inspectString(spec["method"])), inspectJoinPath(inspectString(gateway.Spec["base_path"]), inspectString(spec["path"])),
		inspectReference(binding.Spec["authentication"]), inspectReference(binding.Spec["authorization"])}
}

func runAgentContext(ctx context.Context, out io.Writer, args []string) error {
	flags := newCLIFlagSet("context")
	var root, target string
	var jsonOutput bool
	flags.StringVar(&root, "app-root", "", "")
	flags.StringVar(&target, "for", "", "")
	registerJSONOutput(flags, &jsonOutput)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return usageErrorf("%v", err)
	}
	if target == "" || len(positionals) != 0 {
		return usageErrorf("usage: scenery context --for <module|service|operation|type|event|route|file[:line]>")
	}
	root, cfg, err := discoverConfiguredApp(root)
	if err != nil {
		return err
	}
	g, err := loadAgentGraphDeclarations(ctx, root)
	if err != nil {
		return err
	}
	modules, err := g.modules()
	if err != nil {
		return err
	}
	selected, focusedAddr, err := g.resolveContextTarget(target, modules)
	if err != nil {
		return err
	}
	data, err := g.contextData(selected, target, focusedAddr, cfg)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeCLIJSON(out, data)
	}
	return printAgentContext(out, data, selected)
}

func printAgentContext(out io.Writer, data map[string]any, module agentModule) error {
	var briefing strings.Builder
	fmt.Fprintf(&briefing, "%s (%s) in %s\nSources: %s\nContracts: %s\n", module.Name, module.Runtime, data["directory"],
		strings.Join(data["sources"].([]string), ", "), data["generated_contract_root"])
	if focus, ok := data["focus"].(*agentFocusContext); ok && focus != nil {
		fmt.Fprintf(&briefing, "Focus: %s (%s)\n", focus.Address, focus.Kind)
		if focus.Handler != nil {
			fmt.Fprintf(&briefing, "  Handler: %s -> %s\n", focus.Handler.Location, focus.Handler.Signature)
		}
	}
	for _, operation := range data["operations"].([]agentOperationResource) {
		fmt.Fprintf(&briefing, "Operation %s (%s) [%s]\n  Signature: %s\n",
			operation.Address, operation.Effective.Input, operation.Handler.Location, operation.Handler.Signature)
		for _, hb := range operation.Effective.HTTPBindings {
			fmt.Fprintf(&briefing, "  Effective HTTP: %s %s (auth=%s authz=%s exposure=%s auto_bind=%t)\n",
				hb.Method, hb.EffectivePath, hb.Authentication, hb.Authorization, hb.Exposure, hb.AutoBind)
		}
		if len(operation.UsedBy) > 0 {
			fmt.Fprintf(&briefing, "  Used by: %s\n", formatAgentUsageSummary(operation.UsedBy))
		}
	}
	for _, route := range data["routes"].([]agentRoute) {
		fmt.Fprintf(&briefing, "%s %s -> %s\n", route.Method, route.Path, route.Operation)
	}
	for _, key := range []string{"internal_bindings", "durable_executions", "schedules", "subscriptions"} {
		for _, resource := range data[key].([]agentResource) {
			fmt.Fprintln(&briefing, resource.Address)
		}
	}
	for _, ev := range data["events"].([]agentTrackedResource) {
		if len(ev.UsedBy) > 0 {
			fmt.Fprintf(&briefing, "%s (used by: %s)\n", ev.Address, formatAgentUsageSummary(ev.UsedBy))
		} else {
			fmt.Fprintln(&briefing, ev.Address)
		}
	}
	for _, typ := range data["types"].([]agentTrackedResource) {
		if len(typ.UsedBy) > 0 {
			fmt.Fprintf(&briefing, "Type %s (used by: %s)\n", typ.Address, formatAgentUsageSummary(typ.UsedBy))
		}
	}
	for _, publisher := range data["publishers"].([]map[string]string) {
		fmt.Fprintf(&briefing, "Publisher %s %s -> %s\n", publisher["service"], publisher["name"], publisher["event"])
	}
	fmt.Fprintf(&briefing, "Commands:\n  %s\n", strings.Join(data["commands"].([]string), "\n  "))
	_, err := io.WriteString(out, briefing.String())
	return err
}

func formatAgentUsageSummary(edges []agentUsageEdge) string {
	parts := make([]string, 0, len(edges))
	for _, e := range edges {
		label := e.Kind + ":" + e.Consumer
		if e.Location != "" {
			label += "@" + e.Location
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func matchesModuleSelector(module agentModule, target string) bool {
	return target == module.Name || target != "" && filepath.IsLocal(target) && filepath.Clean(target) == module.Directory
}

func (g agentGraph) contextModule(target string, modules []agentModule) (agentModule, error) {
	mod, _, err := g.resolveContextTarget(target, modules)
	return mod, err
}

func (g agentGraph) resolveContextTarget(target string, modules []agentModule) (agentModule, string, error) {
	moduleByName := map[string]agentModule{}
	for _, m := range modules {
		moduleByName[m.Name] = m
	}

	// 1. Direct module selector.
	for _, module := range modules {
		if matchesModuleSelector(module, target) || target == "module."+module.Name || graph.ModuleResourceAddress(module.Name) == target {
			return module, "", nil
		}
	}

	// 2. Resource, operation, route, event, or type selector.
	type candidate struct {
		module  string
		address string
	}
	var exactCandidates []candidate
	var shortCandidates []candidate
	addCand := func(list *[]candidate, mod, addr string) {
		if mod == "app" {
			mod = g.owningModuleForAppResource(addr, modules)
		}
		if _, ok := moduleByName[mod]; !ok {
			return
		}
		for _, c := range *list {
			if c.module == mod && c.address == addr {
				return
			}
		}
		*list = append(*list, candidate{module: mod, address: addr})
	}

	for _, resource := range g.Manifest.Resources {
		if target == resource.Address {
			focus := resource.Address
			if resource.Kind == "scenery.binding" || resource.Kind == "scenery.execution" {
				if op := g.ref(resource, "operation", "operation"); op.Address != "" {
					focus = op.Address
				}
			}
			addCand(&exactCandidates, resource.Module, focus)
		}
		switch resource.Kind {
		case "scenery.service":
			if target == resource.Name {
				addCand(&shortCandidates, resource.Module, resource.Address)
			}
		case "scenery.operation":
			handler, _ := resource.Spec["handler"].(map[string]any)
			method := inspectString(handler["method"])
			if target == resource.Module+"."+resource.Name || (method != "" && target == resource.Module+"."+method) {
				addCand(&exactCandidates, resource.Module, resource.Address)
			} else if target == "operation."+resource.Name || target == resource.Name {
				addCand(&shortCandidates, resource.Module, resource.Address)
			}
		case "scenery.event":
			ext := inspectString(resource.Spec["external_name"])
			if ext != "" && target == ext {
				addCand(&exactCandidates, resource.Module, resource.Address)
			} else if target == "event."+resource.Name {
				addCand(&shortCandidates, resource.Module, resource.Address)
			}
		case "scenery.record", "scenery.enum", "scenery.union":
			kindShort := strings.TrimPrefix(resource.Kind, "scenery.")
			if target == kindShort+"."+resource.Name || target == cp.GoName(resource.Name) {
				addCand(&shortCandidates, resource.Module, resource.Address)
			}
		case "scenery.binding":
			if inspectString(resource.Spec["protocol"]) != "http" {
				continue
			}
			route := g.route(resource)
			if target == route.Path || target == route.Method+" "+route.Path {
				focus := firstNonEmpty(route.Operation, resource.Address)
				addCand(&exactCandidates, resource.Module, focus)
			}
		}
	}

	pickSingleModule := func(cands []candidate) (agentModule, string, bool) {
		if len(cands) == 0 {
			return agentModule{}, "", false
		}
		mods := map[string]bool{}
		for _, c := range cands {
			mods[c.module] = true
		}
		if len(mods) != 1 {
			return agentModule{}, "", false
		}
		mod := moduleByName[cands[0].module]
		if len(cands) == 1 {
			return mod, cands[0].address, true
		}
		return mod, "", true
	}

	if mod, focus, ok := pickSingleModule(exactCandidates); ok {
		return mod, focus, nil
	}
	if len(exactCandidates) == 0 {
		if mod, focus, ok := pickSingleModule(shortCandidates); ok {
			return mod, focus, nil
		}
	}

	// 3. File or file:line selector.
	rawFile, line := splitTargetFileLine(target)
	file := rawFile
	if filepath.IsAbs(file) {
		file, _ = filepath.Rel(g.Root, file)
	}
	cleanFile := filepath.ToSlash(filepath.Clean(file))
	var matches []agentModule
	if _, err := fs.Stat(os.DirFS(g.Root), cleanFile); err == nil {
		best := -1
		for _, module := range modules {
			if !pathUnder(module.Directory, file) || len(module.Directory) < best {
				continue
			}
			if len(module.Directory) > best {
				matches, best = nil, len(module.Directory)
			}
			matches = append(matches, module)
		}
	}
	if len(matches) == 1 {
		selected := matches[0]
		focus := ""
		if line > 0 {
			focus = g.focusAtFileLine(selected, cleanFile, line)
		}
		return selected, focus, nil
	}

	matchedCount := len(matches)
	if matchedCount == 0 {
		matchedMods := map[string]bool{}
		for _, c := range append(exactCandidates, shortCandidates...) {
			matchedMods[c.module] = true
		}
		matchedCount = len(matchedMods)
	}
	return agentModule{}, "", usageErrorf("target %q must identify exactly one module (matched %d)", target, matchedCount)
}

func (g agentGraph) owningModuleForAppResource(appAddr string, modules []agentModule) string {
	for _, res := range g.Manifest.Resources {
		if res.Module == "app" {
			continue
		}
		switch res.Kind {
		case "scenery.event":
			if slices.Contains(g.referencedNamedTypes(res.Module, res.Spec["payload"]), appAddr) {
				return res.Module
			}
		case "scenery.operation":
			if slices.Contains(g.referencedNamedTypes(res.Module, res.Spec["input"]), appAddr) {
				return res.Module
			}
			for _, kind := range []string{"result", "error"} {
				for _, v := range cp.NamedChildren(res.Spec, kind) {
					if slices.Contains(g.referencedNamedTypes(res.Module, v["type"]), appAddr) {
						return res.Module
					}
				}
			}
		}
	}
	if len(modules) == 1 {
		return modules[0].Name
	}
	return ""
}

func (g agentGraph) focusAtFileLine(module agentModule, relFile string, line int) string {
	for _, res := range g.Manifest.Resources {
		if res.Module != module.Name {
			continue
		}
		decl := g.declarationLocation(res)
		if decl != nil && decl.File == relFile && decl.Line <= line && (decl.EndLine == 0 && decl.Line == line || line <= decl.EndLine) {
			if res.Kind == "scenery.binding" || res.Kind == "scenery.execution" {
				if op := g.ref(res, "operation", "operation"); op.Address != "" {
					return op.Address
				}
			}
			return res.Address
		}
	}
	symbols := g.buildModuleSymbolIndex(module.Directory, module.Name, module.Runtime)
	bestOp := ""
	bestLine := 0
	for _, res := range g.Manifest.Resources {
		if res.Module != module.Name || res.Kind != "scenery.operation" {
			continue
		}
		h := g.operationHandlerContext(res, symbols)
		if h.Found && h.File == relFile && h.Line <= line && h.Line > bestLine {
			bestOp = res.Address
			bestLine = h.Line
		}
	}
	return bestOp
}

func (g agentGraph) contextData(module agentModule, rawTarget, focusedAddr string, cfg appcfg.Config) (map[string]any, error) {
	options := configFrameworkOptions(cfg)
	generated, err := compiler.ManagedGeneratedRoots(g.Result)
	if err != nil {
		return nil, err
	}
	sources := []string{}
	scope := workerInputScope{root: g.Root, generated: generated}
	exts := map[string][]string{"go": {".go"}, "rust": {".rs"}, "ts": {".ts", ".tsx", ".mts", ".cts", ".js", ".mjs", ".cjs"}, "js": {".js", ".jsx", ".mjs", ".cjs"}, "python": {".py", ".pyi"}}
	if err := filepath.WalkDir(filepath.Join(g.Root, module.Directory), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if scope.skip(path) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type().IsRegular() && (filepath.Ext(path) == ".scn" || slices.Contains(exts[module.Runtime], filepath.Ext(path))) {
			rel, _ := filepath.Rel(g.Root, path)
			sources = append(sources, filepath.ToSlash(rel))
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Collect the resource addresses belonging to or referenced by this module
	// so blast-radius and frontend scans stay scoped to the requested module.
	targetAddrs := map[string]bool{}
	for _, resource := range g.Manifest.Resources {
		if resource.Module != module.Name {
			continue
		}
		targetAddrs[resource.Address] = true
		switch resource.Kind {
		case "scenery.service":
			for _, publisher := range cp.NamedChildren(resource.Spec, "publisher") {
				if ev := workerReference(resource, publisher["event"], "event"); ev != "" {
					targetAddrs[ev] = true
				}
			}
		case "scenery.operation":
			for _, addr := range g.referencedNamedTypes(resource.Module, resource.Spec["input"]) {
				targetAddrs[addr] = true
			}
			for _, k := range []string{"result", "error"} {
				for _, v := range cp.NamedChildren(resource.Spec, k) {
					for _, addr := range g.referencedNamedTypes(resource.Module, v["type"]) {
						targetAddrs[addr] = true
					}
				}
			}
		case "scenery.event":
			for _, addr := range g.referencedNamedTypes(resource.Module, resource.Spec["payload"]) {
				targetAddrs[addr] = true
			}
		case "scenery.subscription":
			if ev := workerReference(resource, resource.Spec["event"], "event"); ev != "" {
				targetAddrs[ev] = true
			}
		}
	}
	for addr := range slices.Values(slices.Collect(func(yield func(string) bool) {
		for k := range targetAddrs {
			if !yield(k) {
				return
			}
		}
	})) {
		if ev, ok := g.resources[addr]; ok && ev.Kind == "scenery.event" {
			for _, typeAddr := range g.referencedNamedTypes(ev.Module, ev.Spec["payload"]) {
				targetAddrs[typeAddr] = true
			}
		}
	}

	blast := g.buildBlastRadiusFor(cfg, targetAddrs)
	symbols := g.buildModuleSymbolIndex(module.Directory, module.Name, module.Runtime)
	edgesFor := func(addr string) []agentUsageEdge {
		if list := blast[addr]; len(list) > 0 {
			return list
		}
		return []agentUsageEdge{}
	}

	owned := map[string]bool{}
	services := []agentServiceResource{}
	operations := []agentOperationResource{}
	bindings := []agentResource{}
	durable, schedules, policies := []agentResource{}, []agentResource{}, []agentResource{}
	types := []agentTrackedResource{}
	seenTypes := map[string]bool{}
	referencedSharedTypes := []string{}
	addSharedTypes := func(mod string, raw any) {
		for _, addr := range g.referencedNamedTypes(mod, raw) {
			if !slices.Contains(referencedSharedTypes, addr) {
				referencedSharedTypes = append(referencedSharedTypes, addr)
			}
		}
	}

	routes := []agentRoute{}
	clients := []map[string]string{}
	publishers := []map[string]string{}
	referencedEvents := map[string]bool{}
	events := []agentTrackedResource{}
	subscriptions := []agentResource{}
	auth := map[string]bool{}
	commands := []string{"scenery test " + module.Name + " -o json", "scenery check -o json"}

	for _, resource := range g.Manifest.Resources {
		if resource.Module != module.Name {
			continue
		}
		owned[resource.Address] = true
		switch resource.Kind {
		case "scenery.service":
			services = append(services, agentServiceResource{
				Address:     resource.Address,
				Kind:        resource.Kind,
				Spec:        resource.Spec,
				Declaration: g.declarationLocation(resource),
				Constructor: g.constructorContext(resource, symbols),
				UsedBy:      edgesFor(resource.Address),
			})
			for _, publisher := range cp.NamedChildren(resource.Spec, "publisher") {
				event := workerReference(resource, publisher["event"], "event")
				referencedEvents[event] = true
				publishers = append(publishers, map[string]string{"service": resource.Address, "name": inspectString(publisher["name"]), "event": event})
			}
			for _, client := range cp.NamedChildren(resource.Spec, "client") {
				binding := g.resources[workerReference(resource, client["binding"], "binding")]
				operation := g.ref(binding, "operation", "operation")
				service := g.ref(operation, "service", "service")
				clients = append(clients, map[string]string{"service": resource.Address, "name": inspectString(client["name"]),
					"binding": binding.Address, "callee": service.Address, "runtime": firstNonEmpty(inspectString(service.Spec["runtime"]), "go")})
			}
		case "scenery.operation":
			addSharedTypes(resource.Module, resource.Spec["input"])
			for _, k := range []string{"result", "error"} {
				for _, v := range cp.NamedChildren(resource.Spec, k) {
					addSharedTypes(resource.Module, v["type"])
				}
			}
			operations = append(operations, agentOperationResource{
				Address:     resource.Address,
				Kind:        resource.Kind,
				Spec:        resource.Spec,
				Declaration: g.declarationLocation(resource),
				Handler:     g.operationHandlerContext(resource, symbols),
				Effective:   g.effectiveOperation(resource),
				UsedBy:      edgesFor(resource.Address),
			})
		case "scenery.binding":
			for _, key := range []string{"authentication", "authorization"} {
				auth[workerReference(resource, resource.Spec[key], key)] = true
			}
			switch inspectString(resource.Spec["protocol"]) {
			case "http":
				routes = append(routes, g.route(resource))
				commands = append(commands, "scenery call "+resource.Address+" -o json")
			case "internal":
				bindings = append(bindings, g.resourceBrief(resource))
				commands = append(commands, "scenery call "+resource.Address+" -o json")
			}
		case "scenery.execution":
			if resource.Spec["mode"] == "durable" {
				durable = append(durable, g.resourceBrief(resource))
			}
		case "scenery.record", "scenery.alias", "scenery.enum", "scenery.union", "scenery.scalar":
			seenTypes[resource.Address] = true
			types = append(types, agentTrackedResource{
				Address:     resource.Address,
				Kind:        resource.Kind,
				Spec:        resource.Spec,
				Declaration: g.declarationLocation(resource),
				UsedBy:      edgesFor(resource.Address),
			})
		case "scenery.event":
			referencedEvents[resource.Address] = true
			addSharedTypes(resource.Module, resource.Spec["payload"])
		case "scenery.subscription":
			referencedEvents[workerReference(resource, resource.Spec["event"], "event")] = true
			invoke, _ := resource.Spec["invoke"].(map[string]any)
			auth[workerReference(resource, invoke["authorization"], "authorization")] = true
		case "scenery.schedule":
			schedules = append(schedules, g.resourceBrief(resource))
		}
	}

	for _, resource := range g.Manifest.Resources {
		switch resource.Kind {
		case "scenery.event":
			if referencedEvents[resource.Address] {
				addSharedTypes(resource.Module, resource.Spec["payload"])
				events = append(events, agentTrackedResource{
					Address:     resource.Address,
					Kind:        resource.Kind,
					Spec:        resource.Spec,
					Declaration: g.declarationLocation(resource),
					UsedBy:      edgesFor(resource.Address),
				})
			}
		case "scenery.subscription":
			event := workerReference(resource, resource.Spec["event"], "event")
			if referencedEvents[event] {
				subscriptions = append(subscriptions, g.resourceBrief(resource))
			}
		}
	}

	for _, sharedAddr := range referencedSharedTypes {
		if seenTypes[sharedAddr] {
			continue
		}
		if sharedRes, ok := g.resources[sharedAddr]; ok {
			seenTypes[sharedAddr] = true
			types = append(types, agentTrackedResource{
				Address:     sharedRes.Address,
				Kind:        sharedRes.Kind,
				Spec:        sharedRes.Spec,
				Declaration: g.declarationLocation(sharedRes),
				UsedBy:      edgesFor(sharedRes.Address),
			})
		}
	}

	for _, resource := range inspectProjectionResources(g.Result) {
		if auth[resource.Address] {
			policies = append(policies, g.resourceBrief(resource))
		}
	}
	sql := []map[string]any{}
	for _, requirement := range g.SQLRequirements {
		if slices.ContainsFunc(requirement.Consumers, func(address string) bool { return owned[address] }) {
			sql = append(sql, map[string]any{"kind": requirement.Kind, "address": requirement.Address,
				"schema": requirement.Schema, "name": requirement.Name, "provider": requirement.Provider})
		}
	}
	catalog, err := appconfig.BuildCatalog(g.Manifest, options)
	if err != nil {
		return nil, err
	}
	inputs := []string{}
	for _, input := range catalog.Inputs {
		if slices.ContainsFunc(input.Consumers, func(consumer appconfig.Consumer) bool { return owned[consumer.Service] }) {
			inputs = append(inputs, input.Key)
		}
	}

	payload := map[string]any{
		"module": module.Name, "directory": filepath.Join(g.Root, module.Directory), "runtime": module.Runtime,
		"sources": sources, "generated_contract_root": filepath.Join(g.Root, module.Directory, "scenerycontract"),
		"services": services, "operations": operations, "types": types, "routes": routes, "internal_bindings": bindings, "durable_executions": durable, "schedules": schedules,
		"events": events, "publishers": publishers, "subscriptions": subscriptions,
		"dependencies": map[string]any{"clients": clients, "sql": sql, "config_inputs": inputs, "auth_policies": policies},
		"commands":     commands,
	}
	if focusedAddr != "" {
		if focusedRes, ok := g.resources[focusedAddr]; ok {
			focus := &agentFocusContext{
				Target:      rawTarget,
				Address:     focusedRes.Address,
				Kind:        focusedRes.Kind,
				Declaration: g.declarationLocation(focusedRes),
				UsedBy:      edgesFor(focusedRes.Address),
			}
			if focusedRes.Kind == "scenery.operation" {
				h := g.operationHandlerContext(focusedRes, symbols)
				eff := g.effectiveOperation(focusedRes)
				focus.Handler = &h
				focus.Effective = &eff
			}
			payload["focus"] = focus
		}
	}
	return withCLIPayloadIdentity("scenery.context", payload), nil
}
