package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	appcfg "scenery.sh/internal/app"
	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
)

type agentUsageEdge struct {
	Kind     string `json:"kind"`
	Consumer string `json:"consumer"`
	Module   string `json:"module"`
	Via      string `json:"via,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Location string `json:"location,omitempty"`
}

func (g agentGraph) buildBlastRadiusFor(cfg appcfg.Config, targetAddrs map[string]bool) map[string][]agentUsageEdge {
	edges := map[string][]agentUsageEdge{}
	if targetAddrs != nil && len(targetAddrs) == 0 {
		return edges
	}
	seen := map[string]bool{}
	add := func(target string, edge agentUsageEdge) {
		if target == "" || edge.Consumer == "" {
			return
		}
		if targetAddrs != nil && !targetAddrs[target] {
			return
		}
		if edge.Location == "" && edge.File != "" {
			edge.Location = formatAgentLocation(edge.File, edge.Line)
		}
		key := strings.Join([]string{target, edge.Kind, edge.Consumer, edge.Via, edge.Symbol, edge.Location}, "\x00")
		if seen[key] {
			return
		}
		seen[key] = true
		edges[target] = append(edges[target], edge)
	}
	withDecl := func(res graph.Resource, edge agentUsageEdge) agentUsageEdge {
		if edge.File == "" {
			if decl := g.declarationLocation(res); decl != nil {
				edge.File = decl.File
				edge.Line = decl.Line
				edge.Location = decl.Location
			}
		}
		return edge
	}

	if g.Manifest == nil {
		return edges
	}

	tsMethodToOps := map[string][]string{}
	tsTypeToAddrs := map[string][]string{}
	tsEventLitToAddrs := map[string][]string{}

	addMapItem := func(m map[string][]string, k, addr string) {
		if k == "" || addr == "" {
			return
		}
		if !slices.Contains(m[k], addr) {
			m[k] = append(m[k], addr)
		}
	}

	assistantsByMCP := map[string][]graph.Resource{}
	for _, res := range g.Manifest.Resources {
		if res.Kind == "scenery.assistant" {
			mcpAddr := g.ref(res, "mcp_server", "mcp_server").Address
			if mcpAddr != "" {
				assistantsByMCP[mcpAddr] = append(assistantsByMCP[mcpAddr], res)
			}
		}
	}

	for _, res := range g.Manifest.Resources {
		switch res.Kind {
		case "scenery.service":
			for _, client := range cp.NamedChildren(res.Spec, "client") {
				binding := g.resources[workerReference(res, client["binding"], "binding")]
				op := g.ref(binding, "operation", "operation")
				svc := g.ref(op, "service", "service")
				clientName := inspectString(client["name"])
				e := withDecl(res, agentUsageEdge{
					Kind:     "service_client",
					Consumer: res.Address,
					Module:   res.Module,
					Via:      binding.Address,
					Symbol:   clientName,
				})
				add(op.Address, e)
				if svc.Address != "" && svc.Address != res.Address {
					add(svc.Address, e)
				}
			}
		case "scenery.subscription":
			ev := workerReference(res, res.Spec["event"], "event")
			invoke, _ := res.Spec["invoke"].(map[string]any)
			op := workerReference(res, invoke["operation"], "operation")
			add(ev, withDecl(res, agentUsageEdge{
				Kind:     "subscription",
				Consumer: res.Address,
				Module:   res.Module,
				Via:      op,
			}))
			add(op, withDecl(res, agentUsageEdge{
				Kind:     "subscription",
				Consumer: res.Address,
				Module:   res.Module,
				Via:      ev,
			}))
		case "scenery.schedule":
			invoke, _ := res.Spec["invoke"].(map[string]any)
			op := workerReference(res, invoke["operation"], "operation")
			add(op, withDecl(res, agentUsageEdge{
				Kind:     "schedule",
				Consumer: res.Address,
				Module:   res.Module,
			}))
		case "scenery.operation":
			for _, inv := range referenceListValues(res, res.Spec["invalidates"], "operation") {
				add(inv, withDecl(res, agentUsageEdge{
					Kind:     "cache_invalidation",
					Consumer: res.Address,
					Module:   res.Module,
				}))
			}
			for _, upd := range cp.NamedChildren(res.Spec, "updates") {
				targetOp := workerReference(res, upd["operation"], "operation")
				add(targetOp, withDecl(res, agentUsageEdge{
					Kind:     "cache_update",
					Consumer: res.Address,
					Module:   res.Module,
					Symbol:   inspectString(upd["name"]),
				}))
			}
			for _, typeAddr := range g.referencedNamedTypes(res.Module, res.Spec["input"]) {
				add(typeAddr, withDecl(res, agentUsageEdge{
					Kind:     "operation_input",
					Consumer: res.Address,
					Module:   res.Module,
				}))
			}
			for _, kind := range []string{"result", "error"} {
				for _, variant := range cp.NamedChildren(res.Spec, kind) {
					for _, typeAddr := range g.referencedNamedTypes(res.Module, variant["type"]) {
						add(typeAddr, withDecl(res, agentUsageEdge{
							Kind:     "operation_" + kind,
							Consumer: res.Address,
							Module:   res.Module,
							Symbol:   inspectString(variant["name"]),
						}))
					}
				}
			}
		case "scenery.event":
			for _, inv := range referenceListValues(res, res.Spec["invalidates"], "operation") {
				add(inv, withDecl(res, agentUsageEdge{
					Kind:     "cache_invalidation",
					Consumer: res.Address,
					Module:   res.Module,
				}))
			}
			for _, upd := range cp.NamedChildren(res.Spec, "updates") {
				targetOp := workerReference(res, upd["operation"], "operation")
				add(targetOp, withDecl(res, agentUsageEdge{
					Kind:     "cache_update",
					Consumer: res.Address,
					Module:   res.Module,
					Symbol:   inspectString(upd["name"]),
				}))
			}
			for _, typeAddr := range g.referencedNamedTypes(res.Module, res.Spec["payload"]) {
				add(typeAddr, withDecl(res, agentUsageEdge{
					Kind:     "event_payload",
					Consumer: res.Address,
					Module:   res.Module,
				}))
			}
		case "scenery.record":
			for _, f := range cp.NamedChildren(res.Spec, "field") {
				for _, typeAddr := range g.referencedNamedTypes(res.Module, f["type"]) {
					if typeAddr != res.Address {
						add(typeAddr, withDecl(res, agentUsageEdge{
							Kind:     "type_reference",
							Consumer: res.Address,
							Module:   res.Module,
							Symbol:   inspectString(f["name"]),
						}))
					}
				}
			}
		case "scenery.union":
			for _, v := range cp.NamedChildren(res.Spec, "variant") {
				for _, typeAddr := range g.referencedNamedTypes(res.Module, v["type"]) {
					if typeAddr != res.Address {
						add(typeAddr, withDecl(res, agentUsageEdge{
							Kind:     "type_reference",
							Consumer: res.Address,
							Module:   res.Module,
							Symbol:   inspectString(v["name"]),
						}))
					}
				}
			}
		case "scenery.authorization":
			if check, ok := res.Spec["check"].(map[string]any); ok {
				targetOp := workerReference(res, check["operation"], "operation")
				add(targetOp, withDecl(res, agentUsageEdge{
					Kind:     "authorization_check",
					Consumer: res.Address,
					Module:   res.Module,
				}))
			}
		case "scenery.mcp-server":
			for _, capSpec := range cp.NamedChildren(res.Spec, "capability") {
				binding := g.resources[workerReference(res, capSpec["binding"], "binding")]
				op := g.ref(binding, "operation", "operation")
				toolName := inspectString(capSpec["name"])
				add(op.Address, withDecl(res, agentUsageEdge{
					Kind:     "mcp_capability",
					Consumer: res.Address,
					Module:   res.Module,
					Via:      binding.Address,
					Symbol:   toolName,
				}))
				for _, assistant := range assistantsByMCP[res.Address] {
					add(op.Address, withDecl(assistant, agentUsageEdge{
						Kind:     "assistant",
						Consumer: assistant.Address,
						Module:   assistant.Module,
						Via:      res.Address,
						Symbol:   toolName,
					}))
				}
			}
		case "scenery.module":
			exports, _ := res.Spec["exports"].(map[string]any)
			modInstance := cp.ModuleInstancePath(res)
			for exportName, val := range exports {
				targetAddr := resolveExportTargetAddress(modInstance, val)
				if targetRes, ok := g.resources[targetAddr]; ok {
					add(targetRes.Address, withDecl(res, agentUsageEdge{
						Kind:     "module_export",
						Consumer: res.Address,
						Module:   res.Module,
						Symbol:   exportName,
					}))
					if targetRes.Kind == "scenery.binding" {
						if op := g.ref(targetRes, "operation", "operation"); op.Address != "" {
							add(op.Address, withDecl(res, agentUsageEdge{
								Kind:     "module_export",
								Consumer: res.Address,
								Module:   res.Module,
								Via:      targetRes.Address,
								Symbol:   exportName,
							}))
						}
					}
				}
			}
		case "scenery.typescript-client":
			g.collectTypeScriptClientUsages(res, targetAddrs, add, withDecl, tsMethodToOps, tsTypeToAddrs, tsEventLitToAddrs, addMapItem)
		}
	}

	g.scanFrontendConsumers(cfg, tsMethodToOps, tsTypeToAddrs, tsEventLitToAddrs, add)

	for addr := range edges {
		sort.Slice(edges[addr], func(i, j int) bool {
			a, b := edges[addr][i], edges[addr][j]
			if a.Kind != b.Kind {
				return a.Kind < b.Kind
			}
			if a.Consumer != b.Consumer {
				return a.Consumer < b.Consumer
			}
			if a.Location != b.Location {
				return a.Location < b.Location
			}
			return a.Symbol < b.Symbol
		})
	}
	return edges
}

func resolveExportTargetAddress(modInstance string, val any) string {
	ref := inspectReference(val)
	if ref == "" {
		return ""
	}
	if strings.Contains(ref, "/") {
		return ref
	}
	if parts := strings.Split(ref, "."); len(parts) == 2 {
		return graph.ResourceAddress(modInstance, parts[0], parts[1])
	}
	return ""
}

func (g agentGraph) collectTypeScriptClientUsages(
	target graph.Resource,
	targetAddrs map[string]bool,
	add func(string, agentUsageEdge),
	withDecl func(graph.Resource, agentUsageEdge) agentUsageEdge,
	tsMethodToOps, tsTypeToAddrs, tsEventLitToAddrs map[string][]string,
	addMapItem func(map[string][]string, string, string),
) {
	gateways := map[string]bool{}
	if items, ok := target.Spec["gateways"].([]any); ok {
		for _, item := range items {
			if gw := workerReference(target, item, "http_gateway"); gw != "" {
				gateways[gw] = true
			}
		}
	}
	var bindings []graph.Resource
	counts := map[string]int{}
	for _, b := range g.Manifest.Resources {
		if b.Kind != "scenery.binding" || inspectString(b.Spec["protocol"]) != "http" {
			continue
		}
		gw := g.ref(b, "gateway", "http_gateway").Address
		exposure := inspectString(b.Spec["exposure"])
		if !gateways[gw] || exposure == "package" || exposure == "application" {
			continue
		}
		bindings = append(bindings, b)
		op := g.ref(b, "operation", "operation")
		if op.Name != "" {
			counts[op.Name]++
		}
	}

	reachableTypes := map[string]bool{}
	queueTypeRefs := func(module string, raw any) {
		for _, addr := range g.referencedNamedTypes(module, raw) {
			reachableTypes[addr] = true
		}
	}

	for _, b := range bindings {
		op := g.ref(b, "operation", "operation")
		if op.Address == "" {
			continue
		}
		method := cp.TSName(op.Name)
		if counts[op.Name] > 1 {
			method += "Via" + cp.GoName(b.Name)
		}
		add(op.Address, withDecl(target, agentUsageEdge{
			Kind:     "typescript_client",
			Consumer: target.Address,
			Module:   target.Module,
			Via:      b.Address,
			Symbol:   method,
		}))
		if targetAddrs == nil || targetAddrs[op.Address] {
			addMapItem(tsMethodToOps, method, op.Address)
		}

		queueTypeRefs(op.Module, op.Spec["input"])
		for _, kind := range []string{"result", "error"} {
			for _, variant := range cp.NamedChildren(op.Spec, kind) {
				queueTypeRefs(op.Module, variant["type"])
			}
		}
	}

	for _, ev := range g.Manifest.Resources {
		if ev.Kind != "scenery.event" || ev.Spec["client_visible"] != true {
			continue
		}
		ext := firstNonEmpty(inspectString(ev.Spec["external_name"]), ev.Name)
		add(ev.Address, withDecl(target, agentUsageEdge{
			Kind:     "typescript_client",
			Consumer: target.Address,
			Module:   target.Module,
			Symbol:   ext,
		}))
		if targetAddrs == nil || targetAddrs[ev.Address] {
			addMapItem(tsEventLitToAddrs, ext, ev.Address)
			addMapItem(tsEventLitToAddrs, ev.Name, ev.Address)
		}
		queueTypeRefs(ev.Module, ev.Spec["payload"])
	}

	// Transitively close over nested record fields and union variants.
	for changed := true; changed; {
		changed = false
		for addr := range reachableTypes {
			res := g.resources[addr]
			for _, f := range cp.NamedChildren(res.Spec, "field") {
				for _, child := range g.referencedNamedTypes(res.Module, f["type"]) {
					if !reachableTypes[child] {
						reachableTypes[child] = true
						changed = true
					}
				}
			}
			for _, v := range cp.NamedChildren(res.Spec, "variant") {
				for _, child := range g.referencedNamedTypes(res.Module, v["type"]) {
					if !reachableTypes[child] {
						reachableTypes[child] = true
						changed = true
					}
				}
			}
		}
	}

	for addr := range reachableTypes {
		res, ok := g.resources[addr]
		if !ok {
			continue
		}
		tsTypeName := cp.GoName(res.Name)
		add(addr, withDecl(target, agentUsageEdge{
			Kind:     "typescript_client",
			Consumer: target.Address,
			Module:   target.Module,
			Symbol:   tsTypeName,
		}))
		if targetAddrs == nil || targetAddrs[addr] {
			addMapItem(tsTypeToAddrs, tsTypeName, addr)
		}
	}
}

func (g agentGraph) referencedNamedTypes(module string, value any) []string {
	expr := strings.TrimSpace(inspectTypeExpression(value))
	if expr == "" {
		return nil
	}
	var out []string
	var walk func(string)
	walk = func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if open := strings.IndexByte(raw, '('); open > 0 && strings.HasSuffix(raw, ")") {
			inner := raw[open+1 : len(raw)-1]
			depth := 0
			start := 0
			for i := 0; i < len(inner); i++ {
				switch inner[i] {
				case '(':
					depth++
				case ')':
					depth--
				case ',':
					if depth == 0 {
						walk(inner[start:i])
						start = i + 1
					}
				}
			}
			walk(inner[start:])
			return
		}
		if res, ok := g.resources[raw]; ok && isAgentNamedTypeKind(res.Kind) {
			if !slices.Contains(out, res.Address) {
				out = append(out, res.Address)
			}
			return
		}
		parts := strings.Split(raw, ".")
		if len(parts) == 2 && (parts[0] == "record" || parts[0] == "enum" || parts[0] == "union") {
			for _, cand := range []string{module + "/" + parts[0] + "/" + parts[1], "app/" + parts[0] + "/" + parts[1]} {
				if res, ok := g.resources[cand]; ok && isAgentNamedTypeKind(res.Kind) {
					if !slices.Contains(out, res.Address) {
						out = append(out, res.Address)
					}
					return
				}
			}
		} else if len(parts) == 4 && parts[0] == "module" && (parts[2] == "record" || parts[2] == "enum" || parts[2] == "union") {
			cand := parts[1] + "/" + parts[2] + "/" + parts[3]
			if res, ok := g.resources[cand]; ok && isAgentNamedTypeKind(res.Kind) {
				if !slices.Contains(out, res.Address) {
					out = append(out, res.Address)
				}
			}
		}
	}
	walk(expr)
	return out
}

func isAgentNamedTypeKind(kind string) bool {
	return kind == "scenery.record" || kind == "scenery.enum" || kind == "scenery.union"
}

func (g agentGraph) scanFrontendConsumers(
	cfg appcfg.Config,
	tsMethodToOps, tsTypeToAddrs, tsEventLitToAddrs map[string][]string,
	add func(string, agentUsageEdge),
) {
	if len(tsMethodToOps) == 0 && len(tsTypeToAddrs) == 0 && len(tsEventLitToAddrs) == 0 {
		return
	}
	roots := map[string]string{}
	for name, fe := range cfg.Frontends {
		r := strings.TrimSpace(fe.Root)
		if r != "" {
			roots[name] = filepath.Clean(r)
		}
	}
	if len(roots) == 0 && g.Manifest != nil {
		for _, res := range g.Manifest.Resources {
			if res.Kind != "scenery.typescript-client" {
				continue
			}
			outRoot := filepath.ToSlash(filepath.Clean(inspectString(res.Spec["output_root"])))
			if first, _, ok := strings.Cut(outRoot, "/"); ok && first != "" && first != "." && first != ".." {
				if info, err := os.Stat(filepath.Join(g.Root, first)); err == nil && info.IsDir() {
					roots[first] = first
				}
			}
		}
	}
	if len(roots) == 0 {
		return
	}
	generatedRoots, _ := compiler.ManagedGeneratedRoots(g.Result)
	scope := workerInputScope{root: g.Root, generated: generatedRoots}

	feNames := make([]string, 0, len(roots))
	for name := range roots {
		feNames = append(feNames, name)
	}
	sort.Strings(feNames)

	type frontendFile struct {
		feName string
		path   string
		rel    string
	}
	var candidates []frontendFile
	for _, feName := range feNames {
		absRoot := filepath.Join(g.Root, roots[feName])
		info, err := os.Stat(absRoot)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(absRoot, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if entry.IsDir() {
				base := entry.Name()
				if path != absRoot && strings.HasPrefix(base, ".") {
					return filepath.SkipDir
				}
				switch base {
				case "node_modules", "dist", "build", "out", "coverage", "__tests__", "generated",
					"test-results", "playwright-report", "target", "src-tauri", "public", "storybook-static", "vendor":
					return filepath.SkipDir
				}
				if scope.skip(path) {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() || scope.skip(path) {
				return nil
			}
			name := entry.Name()
			if strings.Contains(name, ".test.") || strings.Contains(name, ".spec.") || strings.HasSuffix(name, ".generated.ts") || strings.HasSuffix(name, ".generated.tsx") {
				return nil
			}
			switch filepath.Ext(name) {
			case ".ts", ".tsx", ".mts", ".js", ".jsx", ".mjs":
			default:
				return nil
			}
			if info, infoErr := entry.Info(); infoErr == nil && info.Size() > 512*1024 {
				return nil
			}
			rel, relErr := filepath.Rel(g.Root, path)
			if relErr != nil {
				return nil
			}
			candidates = append(candidates, frontendFile{
				feName: feName,
				path:   path,
				rel:    filepath.ToSlash(rel),
			})
			return nil
		})
	}
	if len(candidates) == 0 {
		return
	}
	type foundEdge struct {
		target string
		edge   agentUsageEdge
	}
	perFile := make([][]foundEdge, len(candidates))
	workers := min(16, max(4, runtime.GOMAXPROCS(0)), len(candidates))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(candidates) {
					return
				}
				file := candidates[i]
				data, readErr := os.ReadFile(file.path)
				if readErr != nil {
					continue
				}
				var local []foundEdge
				scanFrontendFileLines(file.feName, file.rel, string(data), tsMethodToOps, tsTypeToAddrs, tsEventLitToAddrs, func(target string, edge agentUsageEdge) {
					local = append(local, foundEdge{target: target, edge: edge})
				})
				perFile[i] = local
			}
		})
	}
	wg.Wait()
	for _, list := range perFile {
		for _, item := range list {
			add(item.target, item.edge)
		}
	}
}

func scanFrontendFileLines(
	feName, rel, content string,
	tsMethodToOps, tsTypeToAddrs, tsEventLitToAddrs map[string][]string,
	add func(string, agentUsageEdge),
) {
	lines := strings.Split(content, "\n")
	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		lineNo := idx + 1
		loc := formatAgentLocation(rel, lineNo)
		n := len(line)
		for i := 0; i < n; {
			ch := line[i]
			if ch == '"' || ch == '\'' {
				quote := ch
				start := i + 1
				i++
				for i < n && line[i] != quote {
					if line[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					i++
				}
				lit := line[start:i]
				if i < n {
					i++
				}
				for _, opAddr := range tsMethodToOps[lit] {
					add(opAddr, agentUsageEdge{
						Kind: "frontend", Consumer: feName, Module: "frontend:" + feName,
						Symbol: lit, File: rel, Line: lineNo, Location: loc,
					})
				}
				for _, evAddr := range tsEventLitToAddrs[lit] {
					add(evAddr, agentUsageEdge{
						Kind: "frontend", Consumer: feName, Module: "frontend:" + feName,
						Symbol: lit, File: rel, Line: lineNo, Location: loc,
					})
				}
				continue
			}
			if isJSIdentStart(ch) {
				prevIdx := i - 1
				for prevIdx >= 0 && (line[prevIdx] == ' ' || line[prevIdx] == '\t' || line[prevIdx] == '?') {
					prevIdx--
				}
				afterDot := prevIdx >= 0 && line[prevIdx] == '.'
				start := i
				i++
				for i < n && isJSIdentContinue(line[i]) {
					i++
				}
				ident := line[start:i]
				nextIdx := i
				for nextIdx < n && (line[nextIdx] == ' ' || line[nextIdx] == '\t') {
					nextIdx++
				}
				isCall := nextIdx < n && (line[nextIdx] == '(' || (line[nextIdx] == '?' && nextIdx+2 < n && line[nextIdx+1] == '.' && line[nextIdx+2] == '('))
				if afterDot && isCall {
					for _, opAddr := range tsMethodToOps[ident] {
						add(opAddr, agentUsageEdge{
							Kind: "frontend", Consumer: feName, Module: "frontend:" + feName,
							Symbol: ident, File: rel, Line: lineNo, Location: loc,
						})
					}
				}
				for _, typeAddr := range tsTypeToAddrs[ident] {
					add(typeAddr, agentUsageEdge{
						Kind: "frontend", Consumer: feName, Module: "frontend:" + feName,
						Symbol: ident, File: rel, Line: lineNo, Location: loc,
					})
				}
				continue
			}
			i++
		}
	}
}

func isJSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

func isJSIdentContinue(b byte) bool {
	return isJSIdentStart(b) || (b >= '0' && b <= '9')
}

// enrichCheckDiagnosticsWithStaticContext attaches blast-radius (used_by),
// exact file:line + contract-free handler signatures, and effective operation
// views to diagnostics returned by `scenery check -o json`.
func enrichCheckDiagnosticsWithStaticContext(root string, result *compiler.Result) {
	if result == nil || len(result.Diagnostics) == 0 {
		return
	}
	g, ok := partialOrFullGraph(result)
	if !ok {
		return
	}
	diagAddrs := map[string]bool{}
	for i := range result.Diagnostics {
		addr := result.Diagnostics[i].Address
		if addr == "" {
			continue
		}
		res, exists := g.resources[addr]
		if !exists {
			continue
		}
		diagAddrs[addr] = true
		if res.Kind == "scenery.binding" || res.Kind == "scenery.execution" {
			if op := g.ref(res, "operation", "operation"); op.Address != "" {
				diagAddrs[op.Address] = true
			}
		}
	}
	if len(diagAddrs) == 0 {
		return
	}
	var cfg appcfg.Config
	if _, loadedCfg, err := appcfg.DiscoverRoot(root); err == nil {
		cfg = loadedCfg
	}
	blast := g.buildBlastRadiusFor(cfg, diagAddrs)
	modules, _ := g.modules()
	moduleByName := map[string]agentModule{}
	for _, m := range modules {
		moduleByName[m.Name] = m
	}
	symbolCache := map[string]moduleSymbolIndex{}
	symbolsFor := func(modName string) (moduleSymbolIndex, bool) {
		if idx, exists := symbolCache[modName]; exists {
			return idx, true
		}
		m, exists := moduleByName[modName]
		if !exists {
			return moduleSymbolIndex{}, false
		}
		idx := g.buildModuleSymbolIndex(m.Directory, m.Name, m.Runtime)
		symbolCache[modName] = idx
		return idx, true
	}

	for i := range result.Diagnostics {
		diag := &result.Diagnostics[i]
		if diag.Address == "" {
			continue
		}
		res, exists := g.resources[diag.Address]
		if !exists {
			continue
		}
		if diag.Path == "" {
			if decl := g.declarationLocation(res); decl != nil {
				diag.Path = decl.File
			}
		}
		if diag.Details == nil {
			diag.Details = map[string]any{}
		}

		targetOp := graph.Resource{}
		switch res.Kind {
		case "scenery.operation":
			targetOp = res
		case "scenery.binding", "scenery.execution":
			targetOp = g.ref(res, "operation", "operation")
		}

		if used := blast[res.Address]; len(used) > 0 {
			diag.Details["used_by"] = used
		} else if targetOp.Address != "" {
			if usedOp := blast[targetOp.Address]; len(usedOp) > 0 {
				diag.Details["used_by"] = usedOp
			}
		}

		if targetOp.Address != "" {
			if sym, ok := symbolsFor(targetOp.Module); ok {
				h := g.operationHandlerContext(targetOp, sym)
				if _, already := diag.Details["handler"]; !already {
					diag.Details["handler"] = h
				}
				if _, already := diag.Details["signature"]; !already {
					diag.Details["signature"] = h.Signature
				}
				if _, already := diag.Details["location"]; !already && h.Location != "" {
					diag.Details["location"] = h.Location
				}
			}
			if _, already := diag.Details["effective"]; !already {
				diag.Details["effective"] = g.effectiveOperation(targetOp)
			}
		} else if res.Kind == "scenery.service" {
			if sym, ok := symbolsFor(res.Module); ok {
				ctor := g.constructorContext(res, sym)
				if _, already := diag.Details["constructor"]; !already {
					diag.Details["constructor"] = ctor
				}
			}
		}
	}
}
