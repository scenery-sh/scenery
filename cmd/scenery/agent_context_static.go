package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/generate"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/scn"
)

type agentSourceLocation struct {
	File     string `json:"file"`
	Line     int    `json:"line,omitempty"`
	EndLine  int    `json:"end_line,omitempty"`
	Location string `json:"location"`
}

type agentConstructorContext struct {
	Name      string `json:"name"`
	File      string `json:"file"`
	Line      int    `json:"line,omitempty"`
	Location  string `json:"location"`
	Found     bool   `json:"found"`
	Signature string `json:"signature"`
}

type agentHandlerContext struct {
	Service       string                            `json:"service"`
	Runtime       string                            `json:"runtime"`
	Method        string                            `json:"method"`
	File          string                            `json:"file"`
	Line          int                               `json:"line,omitempty"`
	Location      string                            `json:"location"`
	Found         bool                              `json:"found"`
	Signature     string                            `json:"signature"`
	ContractTypes generate.OperationContractSummary `json:"contract_types"`
}

type agentEffectiveHTTPBinding struct {
	Binding         string           `json:"binding"`
	Gateway         string           `json:"gateway"`
	Method          string           `json:"method"`
	Path            string           `json:"path"`
	EffectivePath   string           `json:"effective_path"`
	Exposure        string           `json:"exposure,omitempty"`
	Delivery        string           `json:"delivery,omitempty"`
	Execution       string           `json:"execution,omitempty"`
	Authentication  string           `json:"authentication,omitempty"`
	Authorization   string           `json:"authorization,omitempty"`
	Pipeline        string           `json:"pipeline,omitempty"`
	CodecProfile    string           `json:"codec_profile,omitempty"`
	Guarantee       string           `json:"guarantee,omitempty"`
	AutoBind        bool             `json:"auto_bind"`
	TenantParam     string           `json:"tenant_param,omitempty"`
	RateLimit       map[string]any   `json:"rate_limit,omitempty"`
	Timeouts        map[string]any   `json:"timeouts,omitempty"`
	RequestLimit    map[string]any   `json:"request_limit,omitempty"`
	ResponseLimit   map[string]any   `json:"response_limit,omitempty"`
	PathParameters  []map[string]any `json:"path_parameters,omitempty"`
	PathTail        []map[string]any `json:"path_tail,omitempty"`
	QueryParameters []map[string]any `json:"query_parameters,omitempty"`
	Headers         []map[string]any `json:"headers,omitempty"`
	Cookies         []map[string]any `json:"cookies,omitempty"`
	Context         []map[string]any `json:"context,omitempty"`
	Body            map[string]any   `json:"body,omitempty"`
	Responses       []map[string]any `json:"responses,omitempty"`
}

type agentEffectiveTrigger struct {
	Kind      string `json:"kind"`
	Address   string `json:"address"`
	Module    string `json:"module"`
	Event     string `json:"event,omitempty"`
	Every     string `json:"every,omitempty"`
	Execution string `json:"execution,omitempty"`
}

type agentEffectiveOperation struct {
	Service             string                      `json:"service"`
	Input               string                      `json:"input"`
	Results             []map[string]any            `json:"results"`
	Errors              []map[string]any            `json:"errors"`
	Problems            []string                    `json:"problems,omitempty"`
	Idempotency         map[string]any              `json:"idempotency,omitempty"`
	Entities            []string                    `json:"entities,omitempty"`
	Invalidates         []string                    `json:"invalidates,omitempty"`
	InvalidatesEntities []string                    `json:"invalidates_entities,omitempty"`
	Updates             []map[string]any            `json:"updates,omitempty"`
	Audit               map[string]any              `json:"audit,omitempty"`
	Executions          []map[string]any            `json:"executions"`
	HTTPBindings        []agentEffectiveHTTPBinding `json:"http_bindings"`
	InternalBindings    []map[string]any            `json:"internal_bindings,omitempty"`
	MCPBindings         []map[string]any            `json:"mcp_bindings,omitempty"`
	Triggers            []agentEffectiveTrigger     `json:"triggers,omitempty"`
}

func formatAgentLocation(file string, line int) string {
	file = filepath.ToSlash(strings.TrimSpace(file))
	if file == "" {
		return ""
	}
	if line > 0 {
		return fmt.Sprintf("%s:%d", file, line)
	}
	return file
}

func (g agentGraph) sourcePathByID() map[string]string {
	out := map[string]string{}
	if g.Result == nil {
		return out
	}
	for _, src := range g.Sources {
		if src != nil && src.ID != "" && src.Relative != "" {
			out[src.ID] = filepath.ToSlash(src.Relative)
		}
	}
	if g.Manifest != nil {
		for id, rec := range g.Manifest.SourceMap {
			if out[id] == "" && rec.URI != "" {
				out[id] = filepath.ToSlash(rec.URI)
			}
		}
	}
	return out
}

func (g agentGraph) declarationLocation(resource graph.Resource) *agentSourceLocation {
	paths := g.sourcePathByID()
	rng := resource.Origin.DeclarationRange
	sourceID := resource.Origin.SourceID
	if rng != nil && rng.SourceID != "" {
		sourceID = rng.SourceID
	}
	file := paths[sourceID]
	if file == "" {
		return nil
	}
	line, endLine := 0, 0
	if rng != nil {
		line = rng.Start.Line
		endLine = rng.End.Line
	}
	return &agentSourceLocation{
		File:     file,
		Line:     line,
		EndLine:  endLine,
		Location: formatAgentLocation(file, line),
	}
}

type moduleSymbolIndex struct {
	runtime              string
	defaultFile          string
	receiver             string
	constructorReceivers map[string]string
	methodReceivers      map[string]string
	constructors         map[string]agentSourceLocation
	methods              map[string]agentSourceLocation
}

func (g agentGraph) buildModuleSymbolIndex(moduleDir, moduleName, runtime string) moduleSymbolIndex {
	idx := moduleSymbolIndex{
		runtime:              runtime,
		receiver:             "Service",
		constructorReceivers: map[string]string{},
		methodReceivers:      map[string]string{},
		constructors:         map[string]agentSourceLocation{},
		methods:              map[string]agentSourceLocation{},
	}
	cleanDir := filepath.ToSlash(filepath.Clean(moduleDir))
	if cleanDir == "." {
		cleanDir = ""
	}
	prefix := func(rel string) string {
		if cleanDir == "" {
			return filepath.ToSlash(rel)
		}
		return filepath.ToSlash(filepath.Join(cleanDir, rel))
	}

	var modResource graph.Resource
	if g.Manifest != nil {
		for _, res := range g.Manifest.Resources {
			if res.Kind == "scenery.module" && cp.ModuleInstancePath(res) == moduleName {
				modResource = res
				break
			}
		}
	}
	pkgMeta, _ := modResource.Spec["package"].(map[string]any)

	switch runtime {
	case "go":
		idx.defaultFile = prefix("service.go")
		g.indexGoModuleSymbols(moduleDir, &idx)
	case "rust":
		idx.defaultFile = prefix("src/lib.rs")
		g.indexRustModuleSymbols(moduleDir, &idx)
	case "ts", "js":
		jsContract, _ := pkgMeta["js_contract"].(map[string]any)
		entry := firstNonEmpty(inspectString(jsContract["entry"]), "service."+runtime)
		idx.defaultFile = prefix(entry)
		g.indexJSModuleSymbols(moduleDir, entry, &idx)
	case "python":
		pyContract, _ := pkgMeta["python_contract"].(map[string]any)
		entry := firstNonEmpty(inspectString(pyContract["entry"]), "service.py")
		idx.defaultFile = prefix(entry)
		g.indexPythonModuleSymbols(moduleDir, entry, &idx)
	}
	return idx
}

func (g agentGraph) indexGoModuleSymbols(moduleDir string, idx *moduleSymbolIndex) {
	absDir := filepath.Join(g.Root, filepath.FromSlash(moduleDir))
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return
	}
	fset := token.NewFileSet()
	type parsedGoFile struct {
		rel  string
		file *ast.File
	}
	var files []parsedGoFile
	structFiles := map[string]agentSourceLocation{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".gen.go") {
			continue
		}
		full := filepath.Join(absDir, name)
		parsed, parseErr := parser.ParseFile(fset, full, nil, parser.SkipObjectResolution)
		if parseErr != nil || parsed == nil {
			continue
		}
		rel, relErr := filepath.Rel(g.Root, full)
		if relErr != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		files = append(files, parsedGoFile{rel: rel, file: parsed})
		for _, decl := range parsed.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				if _, isStruct := ts.Type.(*ast.StructType); isStruct {
					line := fset.Position(ts.Pos()).Line
					structFiles[ts.Name.Name] = agentSourceLocation{File: rel, Line: line, Location: formatAgentLocation(rel, line)}
				}
			}
		}
	}
	for _, pf := range files {
		for _, decl := range pf.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil {
				continue
			}
			line := fset.Position(fn.Pos()).Line
			endLine := fset.Position(fn.End()).Line
			loc := agentSourceLocation{File: pf.rel, Line: line, EndLine: endLine, Location: formatAgentLocation(pf.rel, line)}
			if fn.Recv == nil || len(fn.Recv.List) == 0 {
				idx.constructors[fn.Name.Name] = loc
				if fn.Type != nil && fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
					if star, isPtr := fn.Type.Results.List[0].Type.(*ast.StarExpr); isPtr {
						if recv := goReceiverTypeName(star); recv != "" && token.IsExported(recv) {
							idx.constructorReceivers[fn.Name.Name] = recv
						}
					}
				}
				continue
			}
			recv := goReceiverTypeName(fn.Recv.List[0].Type)
			if recv != "" {
				idx.methods[recv+"."+fn.Name.Name] = loc
				if _, exists := idx.methodReceivers[fn.Name.Name]; !exists {
					idx.methodReceivers[fn.Name.Name] = recv
				}
				if idx.receiver == "Service" {
					idx.receiver = recv
				}
			}
			if _, exists := idx.methods[fn.Name.Name]; !exists {
				idx.methods[fn.Name.Name] = loc
			}
		}
	}
	if st, ok := structFiles[idx.receiver]; ok {
		idx.defaultFile = st.File
	} else if len(files) > 0 {
		idx.defaultFile = files[0].rel
	}
}

func goReceiverTypeName(expr ast.Expr) string {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

var (
	rustFnLinePattern = regexp.MustCompile(`\bfn\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:<[^>]*>)?\s*\(`)
	jsCtorLinePattern = regexp.MustCompile(`^\s*(?:export\s+)?(?:async\s+function|function|const|let)\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	jsMethLinePattern = regexp.MustCompile(`^\s*(?:async\s+)?([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:\(|:\s*(?:async\s*)?\()`)
	pyDefLinePattern  = regexp.MustCompile(`^(\s*)(?:async\s+)?def\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
)

func (g agentGraph) indexRustModuleSymbols(moduleDir string, idx *moduleSymbolIndex) {
	srcDir := filepath.Join(g.Root, filepath.FromSlash(moduleDir), "src")
	_ = filepath.WalkDir(srcDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".rs") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(g.Root, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		for i, rawLine := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(rawLine)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			m := rustFnLinePattern.FindStringSubmatch(rawLine)
			if len(m) != 2 {
				continue
			}
			name := m[1]
			loc := agentSourceLocation{File: rel, Line: i + 1, Location: formatAgentLocation(rel, i+1)}
			if strings.HasPrefix(trimmed, "pub fn ") || strings.HasPrefix(trimmed, "pub async fn ") {
				if _, exists := idx.constructors[name]; !exists {
					idx.constructors[name] = loc
				}
			}
			if _, exists := idx.methods[name]; !exists {
				idx.methods[name] = loc
			}
		}
		return nil
	})
}

func (g agentGraph) indexJSModuleSymbols(moduleDir, entryRel string, idx *moduleSymbolIndex) {
	absMod := filepath.Join(g.Root, filepath.FromSlash(moduleDir))
	candidates := []string{filepath.Join(absMod, filepath.FromSlash(entryRel))}
	if entries, err := os.ReadDir(absMod); err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.Contains(name, ".test.") || strings.Contains(name, ".spec.") {
				continue
			}
			ext := filepath.Ext(name)
			if ext == ".ts" || ext == ".mts" || ext == ".js" || ext == ".mjs" {
				p := filepath.Join(absMod, name)
				if !slices.Contains(candidates, p) {
					candidates = append(candidates, p)
				}
			}
		}
	}
	jsKeywords := map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true, "function": true}
	for _, full := range candidates {
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		rel, relErr := filepath.Rel(g.Root, full)
		if relErr != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		for i, rawLine := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(rawLine)
			if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
				continue
			}
			loc := agentSourceLocation{File: rel, Line: i + 1, Location: formatAgentLocation(rel, i+1)}
			if m := jsCtorLinePattern.FindStringSubmatch(rawLine); len(m) == 2 {
				if _, exists := idx.constructors[m[1]]; !exists {
					idx.constructors[m[1]] = loc
				}
			}
			if m := jsMethLinePattern.FindStringSubmatch(rawLine); len(m) == 2 && !jsKeywords[m[1]] {
				if _, exists := idx.methods[m[1]]; !exists {
					idx.methods[m[1]] = loc
				}
			}
		}
	}
}

func (g agentGraph) indexPythonModuleSymbols(moduleDir, entryRel string, idx *moduleSymbolIndex) {
	absMod := filepath.Join(g.Root, filepath.FromSlash(moduleDir))
	candidates := []string{filepath.Join(absMod, filepath.FromSlash(entryRel))}
	if entries, err := os.ReadDir(absMod); err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".py") || strings.HasPrefix(name, "test_") || strings.HasSuffix(name, "_test.py") {
				continue
			}
			p := filepath.Join(absMod, name)
			if !slices.Contains(candidates, p) {
				candidates = append(candidates, p)
			}
		}
	}
	for _, full := range candidates {
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		rel, relErr := filepath.Rel(g.Root, full)
		if relErr != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		for i, rawLine := range strings.Split(string(data), "\n") {
			m := pyDefLinePattern.FindStringSubmatch(rawLine)
			if len(m) != 3 {
				continue
			}
			loc := agentSourceLocation{File: rel, Line: i + 1, Location: formatAgentLocation(rel, i+1)}
			if len(m[1]) == 0 {
				if _, exists := idx.constructors[m[2]]; !exists {
					idx.constructors[m[2]] = loc
				}
			}
			if _, exists := idx.methods[m[2]]; !exists {
				idx.methods[m[2]] = loc
			}
		}
	}
}

func rustSnakeIdentifier(name string) string {
	var out strings.Builder
	for i, r := range name {
		if r >= 'A' && r <= 'Z' {
			if i > 0 && name[i-1] != '_' && (name[i-1] < 'A' || name[i-1] > 'Z') {
				out.WriteByte('_')
			}
			out.WriteRune(r + ('a' - 'A'))
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func (s moduleSymbolIndex) receiverFor(service graph.Resource, method string) string {
	impl, _ := service.Spec["implementation"].(map[string]any)
	ctor := inspectString(impl["constructor"])
	if recv := s.constructorReceivers[ctor]; recv != "" {
		return recv
	}
	if recv := s.methodReceivers[method]; recv != "" {
		return recv
	}
	if s.receiver != "" {
		return s.receiver
	}
	return "Service"
}

func (g agentGraph) constructorContext(service graph.Resource, symbols moduleSymbolIndex) agentConstructorContext {
	impl, _ := service.Spec["implementation"].(map[string]any)
	ctor := inspectString(impl["constructor"])
	lookup := ctor
	if symbols.runtime == "rust" {
		lookup = rustSnakeIdentifier(ctor)
	}
	loc, found := symbols.constructors[lookup]
	if !found && lookup != ctor {
		loc, found = symbols.constructors[ctor]
	}
	file := loc.File
	if file == "" {
		file = symbols.defaultFile
	}
	return agentConstructorContext{
		Name:      ctor,
		File:      file,
		Line:      loc.Line,
		Location:  formatAgentLocation(file, loc.Line),
		Found:     found,
		Signature: generate.ServiceConstructorSignature(g.Manifest.Resources, service, symbols.receiverFor(service, "")),
	}
}

func (g agentGraph) operationHandlerContext(operation graph.Resource, symbols moduleSymbolIndex) agentHandlerContext {
	service := g.ref(operation, "service", "service")
	runtime := firstNonEmpty(inspectString(service.Spec["runtime"]), symbols.runtime, "go")
	handler, _ := operation.Spec["handler"].(map[string]any)
	method := inspectString(handler["method"])
	receiver := symbols.receiverFor(service, method)

	var loc agentSourceLocation
	var found bool
	switch runtime {
	case "go":
		loc, found = symbols.methods[receiver+"."+method]
		if !found {
			loc, found = symbols.methods[method]
		}
	case "rust":
		snake := rustSnakeIdentifier(method)
		loc, found = symbols.methods[snake]
		if !found {
			loc, found = symbols.methods[method]
		}
	default:
		loc, found = symbols.methods[method]
	}
	file := loc.File
	if file == "" {
		file = symbols.defaultFile
	}
	contract := generate.DescribeOperationContract(g.Manifest.Resources, service, operation, receiver)
	return agentHandlerContext{
		Service:       service.Address,
		Runtime:       runtime,
		Method:        method,
		File:          file,
		Line:          loc.Line,
		Location:      formatAgentLocation(file, loc.Line),
		Found:         found,
		Signature:     contract.Signature,
		ContractTypes: contract,
	}
}

func (g agentGraph) effectiveOperation(operation graph.Resource) agentEffectiveOperation {
	service := g.ref(operation, "service", "service")
	eff := agentEffectiveOperation{
		Service:             service.Address,
		Input:               inspectTypeExpression(operation.Spec["input"]),
		Results:             cp.NamedChildren(operation.Spec, "result"),
		Errors:              cp.NamedChildren(operation.Spec, "error"),
		Problems:            cp.StringValues(operation.Spec["problems"]),
		Entities:            cp.StringValues(operation.Spec["entities"]),
		Invalidates:         referenceListValues(operation, operation.Spec["invalidates"], "operation"),
		InvalidatesEntities: cp.StringValues(operation.Spec["invalidates_entities"]),
		Updates:             cp.NamedChildren(operation.Spec, "updates"),
		Executions:          []map[string]any{},
		HTTPBindings:        []agentEffectiveHTTPBinding{},
	}
	if idem, ok := operation.Spec["idempotency"].(map[string]any); ok && len(idem) > 0 {
		eff.Idempotency = idem
	}
	if audit, ok := operation.Spec["audit"].(map[string]any); ok && len(audit) > 0 {
		eff.Audit = audit
	}

	for _, res := range g.Manifest.Resources {
		switch res.Kind {
		case "scenery.execution":
			if g.ref(res, "operation", "operation").Address != operation.Address {
				continue
			}
			item := map[string]any{
				"address": res.Address,
				"mode":    inspectString(res.Spec["mode"]),
			}
			for _, k := range []string{"timeout", "lease", "attempts", "revision", "external_name", "dedicated_worker", "retry", "concurrency", "retention", "deduplication", "on_failure"} {
				if v := res.Spec[k]; v != nil {
					item[k] = v
				}
			}
			if eng := workerReference(res, res.Spec["engine"], "execution_engine"); eng != "" {
				item["engine"] = eng
			}
			eff.Executions = append(eff.Executions, item)
		case "scenery.binding":
			if g.ref(res, "operation", "operation").Address != operation.Address {
				continue
			}
			switch inspectString(res.Spec["protocol"]) {
			case "http":
				eff.HTTPBindings = append(eff.HTTPBindings, g.effectiveHTTPBinding(res))
			case "internal":
				eff.InternalBindings = append(eff.InternalBindings, map[string]any{
					"binding":        res.Address,
					"execution":      g.ref(res, "execution", "execution").Address,
					"exposure":       inspectString(res.Spec["exposure"]),
					"delivery":       inspectString(res.Spec["delivery"]),
					"authentication": inspectReference(res.Spec["authentication"]),
					"authorization":  inspectReference(res.Spec["authorization"]),
					"pipeline":       inspectReference(res.Spec["pipeline"]),
					"internal":       res.Spec["internal"],
				})
			case "mcp":
				eff.MCPBindings = append(eff.MCPBindings, map[string]any{
					"binding":        res.Address,
					"execution":      g.ref(res, "execution", "execution").Address,
					"authentication": inspectReference(res.Spec["authentication"]),
					"authorization":  inspectReference(res.Spec["authorization"]),
					"pipeline":       inspectReference(res.Spec["pipeline"]),
					"mcp":            res.Spec["mcp"],
				})
			}
		case "scenery.subscription":
			invoke, _ := res.Spec["invoke"].(map[string]any)
			if workerReference(res, invoke["operation"], "operation") == operation.Address {
				eff.Triggers = append(eff.Triggers, agentEffectiveTrigger{
					Kind:      "subscription",
					Address:   res.Address,
					Module:    res.Module,
					Event:     workerReference(res, res.Spec["event"], "event"),
					Execution: workerReference(res, invoke["execution"], "execution"),
				})
			}
		case "scenery.schedule":
			invoke, _ := res.Spec["invoke"].(map[string]any)
			if workerReference(res, invoke["operation"], "operation") == operation.Address {
				trigger, _ := res.Spec["trigger"].(map[string]any)
				eff.Triggers = append(eff.Triggers, agentEffectiveTrigger{
					Kind:      "schedule",
					Address:   res.Address,
					Module:    res.Module,
					Every:     inspectString(trigger["every"]),
					Execution: workerReference(res, invoke["execution"], "execution"),
				})
			}
		}
	}
	return eff
}

func (g agentGraph) effectiveHTTPBinding(binding graph.Resource) agentEffectiveHTTPBinding {
	httpSpec, _ := binding.Spec["http"].(map[string]any)
	gateway := g.ref(binding, "gateway", "http_gateway")
	path := inspectString(httpSpec["path"])
	autoBind, _ := httpSpec["auto_bind"].(bool)
	out := agentEffectiveHTTPBinding{
		Binding:         binding.Address,
		Gateway:         gateway.Address,
		Method:          strings.ToUpper(inspectString(httpSpec["method"])),
		Path:            path,
		EffectivePath:   inspectJoinPath(inspectString(gateway.Spec["base_path"]), path),
		Exposure:        inspectString(binding.Spec["exposure"]),
		Delivery:        inspectString(binding.Spec["delivery"]),
		Execution:       g.ref(binding, "execution", "execution").Address,
		Authentication:  inspectReference(binding.Spec["authentication"]),
		Authorization:   inspectReference(binding.Spec["authorization"]),
		Pipeline:        inspectReference(binding.Spec["pipeline"]),
		CodecProfile:    inspectReference(httpSpec["codec_profile"]),
		Guarantee:       inspectString(httpSpec["guarantee"]),
		AutoBind:        autoBind,
		TenantParam:     inspectString(httpSpec["tenant_param"]),
		PathParameters:  cp.NamedChildren(httpSpec, "path_parameter"),
		PathTail:        cp.NamedChildren(httpSpec, "path_tail"),
		QueryParameters: cp.NamedChildren(httpSpec, "query_parameter"),
		Headers:         cp.NamedChildren(httpSpec, "header"),
		Cookies:         cp.NamedChildren(httpSpec, "cookie"),
		Context:         cp.NamedChildren(httpSpec, "context"),
		Responses:       cp.NamedChildren(httpSpec, "response"),
	}
	if rl, ok := httpSpec["rate_limit"].(map[string]any); ok {
		out.RateLimit = rl
	}
	if to, ok := httpSpec["timeouts"].(map[string]any); ok {
		out.Timeouts = to
	}
	if reqL, ok := httpSpec["request_limit"].(map[string]any); ok {
		out.RequestLimit = reqL
	}
	if resL, ok := httpSpec["response_limit"].(map[string]any); ok {
		out.ResponseLimit = resL
	}
	if body, ok := httpSpec["body"].(map[string]any); ok {
		out.Body = body
	}
	return out
}

func referenceListValues(owner graph.Resource, raw any, kind string) []string {
	items, _ := raw.([]any)
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if resolved := workerReference(owner, item, kind); resolved != "" {
			out = append(out, resolved)
		}
	}
	return out
}

func splitTargetFileLine(target string) (string, int) {
	idx := strings.LastIndexByte(target, ':')
	if idx <= 0 {
		return target, 0
	}
	// Handle optional :line:col suffix as well.
	tail := target[idx+1:]
	head := target[:idx]
	if n, err := strconv.Atoi(tail); err == nil && n > 0 {
		if idx2 := strings.LastIndexByte(head, ':'); idx2 > 0 {
			if line, err2 := strconv.Atoi(head[idx2+1:]); err2 == nil && line > 0 {
				return head[:idx2], line
			}
		}
		return head, n
	}
	return target, 0
}

func parseDiagnosticFileLine(root string, errText string, defaultDir string) (string, *scn.Range, int) {
	// Match common Rust (`--> dir/src/lib.rs:12:5`), TS/Bun (`dir/service.ts(12,5)` or `dir/service.ts:12:5`),
	// and Python (`File ".../service.py", line 12`) locations.
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`-->\s+([^\s:]+\.rs):(\d+)(?::(\d+))?`),
		regexp.MustCompile(`([^\s:(]+\.(?:ts|tsx|mts|js|mjs|rs|py|go))[:(](\d+)(?:[:,](\d+))?`),
		regexp.MustCompile(`File "([^"]+\.py)", line (\d+)`),
	}
	cleanFile := func(candidate string) string {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return ""
		}
		full := candidate
		if !filepath.IsAbs(full) {
			if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(candidate))); err == nil && !info.IsDir() {
				return filepath.ToSlash(filepath.Clean(candidate))
			}
			if defaultDir != "" {
				joined := filepath.Join(defaultDir, filepath.FromSlash(candidate))
				if info, err := os.Stat(filepath.Join(root, joined)); err == nil && !info.IsDir() {
					return filepath.ToSlash(filepath.Clean(joined))
				}
			}
			return ""
		}
		if rel, err := filepath.Rel(root, full); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
		if resolvedRoot, err := filepath.EvalSymlinks(root); err == nil {
			if resolvedFull, ferr := filepath.EvalSymlinks(full); ferr == nil {
				if rel, rerr := filepath.Rel(resolvedRoot, resolvedFull); rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return filepath.ToSlash(rel)
				}
			}
		}
		return ""
	}
	for _, pat := range patterns {
		for _, m := range pat.FindAllStringSubmatch(errText, -1) {
			rel := cleanFile(m[1])
			if rel == "" || strings.Contains(rel, "/scenerycontract/") || strings.HasPrefix(rel, ".scenery/") {
				continue
			}
			line, _ := strconv.Atoi(m[2])
			col := 1
			if len(m) > 3 && m[3] != "" {
				if c, err := strconv.Atoi(m[3]); err == nil && c > 0 {
					col = c
				}
			}
			if line > 0 {
				rng := &scn.Range{
					Start: scn.Position{Line: line, Column: col},
					End:   scn.Position{Line: line, Column: col},
				}
				return rel, rng, line
			}
		}
	}
	return "", nil, 0
}

func partialOrFullGraph(result *compiler.Result) (agentGraph, bool) {
	if result == nil {
		return agentGraph{}, false
	}
	manifest := result.Manifest
	if manifest == nil && result.PartialGraph != nil {
		manifest = &graph.Manifest{
			Application: result.PartialGraph.Application,
			Resources:   result.PartialGraph.Resources,
			SourceMap:   result.PartialGraph.SourceMap,
		}
	}
	if manifest == nil {
		return agentGraph{}, false
	}
	cloned := *result
	cloned.Manifest = manifest
	resources := make(map[string]graph.Resource, len(manifest.Resources))
	for _, r := range manifest.Resources {
		resources[r.Address] = r
	}
	return agentGraph{Result: &cloned, resources: resources}, true
}
