package main

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/tools/go/packages"

	"scenery.sh/internal/envpolicy"
)

const sceneryModulePath = "scenery.sh"

type deadSymbol struct {
	pkgPath string
	kind    string
	name    string
	file    string
	line    int
}

func runHarnessDeadCodeStep(ctx context.Context, repoRoot string) harnessStep {
	started := time.Now()
	step := harnessStep{
		Name:    "dead code",
		Command: harnessStaticCheckCommand(repoRoot),
	}
	findings, err := findDeadInternalSymbols(ctx, repoRoot, sceneryModulePath)
	step.DurationMS = time.Since(started).Milliseconds()
	if err != nil {
		step.Error = err.Error()
		step.Diagnostics = []checkDiagnostic{{
			Stage:           step.Name,
			Severity:        "error",
			Message:         err.Error(),
			SuggestedAction: "Ensure all Go packages compile, then rerun `go run ./scripts/verify --summary --write`.",
		}}
		return step
	}
	step.Summary = map[string]any{
		"unused_internal_exports": len(findings),
	}
	for _, f := range findings {
		rel := harnessRelPath(repoRoot, f.file)
		step.Diagnostics = append(step.Diagnostics, checkDiagnostic{
			Stage:           step.Name,
			Severity:        "error",
			File:            rel,
			Line:            f.line,
			Message:         fmt.Sprintf("unused internal %s %s.%s", f.kind, f.pkgPath, f.name),
			SuggestedAction: fmt.Sprintf("Remove unused %s %s or wire it into a live caller.", f.kind, f.name),
		})
	}
	step.OK = len(findings) == 0
	if !step.OK {
		step.Error = fmt.Sprintf("found %d unused exported symbol(s) under internal/", len(findings))
	}
	return step
}

// findDeadInternalSymbols performs whole-module reachability over exported
// declarations in <modulePath>/internal/... (including generated files such as
// sqlc outputs). Roots are main/init/test entrypoints, exported declarations in
// public (non-internal, non-cmd, non-scripts) packages, public SDK type aliases
// to internal types, and symbols referenced from build-tag-excluded files.
func findDeadInternalSymbols(ctx context.Context, repoRoot, modulePath string) ([]deadSymbol, error) {
	cfg := &packages.Config{
		Context: ctx,
		Dir:     repoRoot,
		Env:     append(envpolicy.Environ(), "GOWORK=off"),
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedImports | packages.NeedDeps |
			packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo,
		Tests: true,
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("load Go packages for dead-code analysis: %w", err)
	}
	for _, pkg := range pkgs {
		for _, pkgErr := range pkg.Errors {
			return nil, fmt.Errorf("load package %s: %v", pkg.PkgPath, pkgErr)
		}
	}

	edges := map[string]map[string]struct{}{}
	addEdge := func(from, to string) {
		if from == "" || to == "" || from == to {
			return
		}
		m := edges[from]
		if m == nil {
			m = map[string]struct{}{}
			edges[from] = m
		}
		m[to] = struct{}{}
	}
	roots := map[string]struct{}{}
	addRoot := func(key string) {
		if key != "" {
			roots[key] = struct{}{}
		}
	}

	// Collect named interfaces and concrete named types across the module,
	// plus every non-empty exported interface from imported external/stdlib packages.
	var moduleIfaces []*types.Named
	var externalAndPublicIfaces []*types.Interface
	publicReexportedTypes := map[string]bool{} // "pkg::TypeName"
	concreteTypes := map[string]*types.Named{} // "pkg::TypeName" -> *types.Named
	seenIface := map[string]bool{}
	seenExtPkg := map[string]bool{}

	var collectExternalIfaces func(p *types.Package)
	collectExternalIfaces = func(p *types.Package) {
		if p == nil || seenExtPkg[p.Path()] || inModule(p.Path(), modulePath) {
			return
		}
		seenExtPkg[p.Path()] = true
		scope := p.Scope()
		for _, name := range scope.Names() {
			tn, ok := scope.Lookup(name).(*types.TypeName)
			if !ok || !tn.Exported() {
				continue
			}
			if iface, ok := tn.Type().Underlying().(*types.Interface); ok && iface.NumMethods() > 0 {
				externalAndPublicIfaces = append(externalAndPublicIfaces, iface)
			}
		}
		for _, imp := range p.Imports() {
			collectExternalIfaces(imp)
		}
	}

	for _, pkg := range pkgs {
		if pkg.Types == nil || strings.HasSuffix(pkg.ID, ".test") {
			continue
		}
		for _, imp := range pkg.Types.Imports() {
			collectExternalIfaces(imp)
		}
		bp := deadCodeBasePkgPath(pkg.Types)
		if !inModule(bp, modulePath) {
			continue
		}
		isPublic := isPublicModulePkg(bp, pkg.Name, modulePath)
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			tn, ok := obj.(*types.TypeName)
			if !ok {
				continue
			}
			// Public SDK type aliases to internal types keep those types' exported methods live.
			if isPublic && tn.Exported() && tn.IsAlias() {
				if named := unwrapNamedType(tn.Type()); named != nil && named.Obj().Pkg() != nil {
					tbp := deadCodeBasePkgPath(named.Obj().Pkg())
					if inModule(tbp, modulePath) {
						publicReexportedTypes[tbp+"::"+named.Obj().Name()] = true
					}
				}
			}
			named, ok := tn.Type().(*types.Named)
			if !ok || tn.IsAlias() {
				continue
			}
			tk := bp + "::" + name
			if iface, isIface := named.Underlying().(*types.Interface); isIface {
				if !seenIface[tk] {
					seenIface[tk] = true
					moduleIfaces = append(moduleIfaces, named)
					if isPublic && tn.Exported() && iface.NumMethods() > 0 {
						externalAndPublicIfaces = append(externalAndPublicIfaces, iface)
					}
				}
			} else if _, exists := concreteTypes[tk]; !exists {
				concreteTypes[tk] = named
			}
		}
	}

	// Scan build-tag-excluded .go files (e.g., other OSes or integration build tags)
	// so cross-OS and tagged references stay live.
	ignoredUsedKeys := scanIgnoredBuildFiles(pkgs, modulePath)
	for key := range ignoredUsedKeys {
		addRoot(key)
	}

	// Collect symbol-to-symbol edges from every top-level declaration.
	for _, pkg := range pkgs {
		if pkg.Types == nil || pkg.TypesInfo == nil || strings.HasSuffix(pkg.ID, ".test") {
			continue
		}
		bp := deadCodeBasePkgPath(pkg.Types)
		if !inModule(bp, modulePath) {
			continue
		}
		isPublic := isPublicModulePkg(bp, pkg.Name, modulePath)

		collectRefs := func(node ast.Node, fromKey string, asRoot bool) {
			if node == nil {
				return
			}
			ast.Inspect(node, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if sel, ok := pkg.TypesInfo.Selections[x]; ok {
						obj := sel.Obj()
						target := deadCodeObjKey(obj, modulePath)
						if target != "" {
							if asRoot {
								addRoot(target)
							} else {
								addEdge(fromKey, target)
							}
						}
						if _, isIface := sel.Recv().Underlying().(*types.Interface); isIface {
							if named, ok := sel.Recv().(*types.Named); ok && named.Obj().Pkg() != nil {
								ibp := deadCodeBasePkgPath(named.Obj().Pkg())
								if inModule(ibp, modulePath) {
									imKey := ibp + "::" + named.Obj().Name() + "." + obj.Name()
									if asRoot {
										addRoot(imKey)
									} else {
										addEdge(fromKey, imKey)
									}
								}
							} else {
								// Anonymous interface selection: conservatively mark matching method names.
								anonKey := "iface::*." + obj.Name()
								if asRoot {
									addRoot(anonKey)
								} else {
									addEdge(fromKey, anonKey)
								}
							}
						}
					} else if obj, ok := pkg.TypesInfo.Uses[x.Sel]; ok {
						if target := deadCodeObjKey(obj, modulePath); target != "" {
							if asRoot {
								addRoot(target)
							} else {
								addEdge(fromKey, target)
							}
						}
					}
				case *ast.Ident:
					if obj, ok := pkg.TypesInfo.Uses[x]; ok {
						if target := deadCodeObjKey(obj, modulePath); target != "" {
							if asRoot {
								addRoot(target)
							} else {
								addEdge(fromKey, target)
							}
						}
					}
				}
				return true
			})
		}

		for _, file := range pkg.Syntax {
			filename := pkg.Fset.Position(file.Pos()).Filename
			isTestFile := strings.HasSuffix(filename, "_test.go")

			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					name := d.Name.Name
					obj := pkg.TypesInfo.Defs[d.Name]
					key := deadCodeObjKey(obj, modulePath)
					isEntry := name == "init" ||
						(d.Recv == nil && pkg.Name == "main" && name == "main") ||
						(d.Recv == nil && isTestFile && isGoTestEntrypoint(name))
					if isEntry {
						if key != "" {
							addRoot(key)
						}
						collectRefs(d, key, key == "")
						continue
					}
					if isPublic && !isTestFile && d.Name.IsExported() && key != "" {
						// Exported top-level funcs and methods on exported public types are roots.
						if d.Recv == nil {
							addRoot(key)
						} else if recvNamed := recvNamedType(obj); recvNamed != nil && recvNamed.Obj().Exported() {
							addRoot(key)
						}
					}
					if key != "" {
						collectRefs(d, key, false)
					}

				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							obj := pkg.TypesInfo.Defs[s.Name]
							key := deadCodeObjKey(obj, modulePath)
							if isPublic && !isTestFile && s.Name.IsExported() {
								addRoot(key)
							}
							// For interface definitions, attach each method's signature refs to
							// its own `pkg::Iface.Method` node so referencing the interface type
							// alone does not keep uncalled methods' param/result types alive.
							if ifaceType, ok := s.Type.(*ast.InterfaceType); ok && ifaceType.Methods != nil {
								for _, field := range ifaceType.Methods.List {
									if len(field.Names) == 0 {
										collectRefs(field.Type, key, false)
										continue
									}
									for _, mname := range field.Names {
										mkey := key + "." + mname.Name
										collectRefs(field.Type, mkey, false)
										if isPublic && !isTestFile && s.Name.IsExported() && mname.IsExported() {
											addRoot(mkey)
										}
									}
								}
								continue
							}
							if s.TypeParams != nil {
								collectRefs(s.TypeParams, key, false)
							}
							if s.Type != nil {
								collectRefs(s.Type, key, false)
							}

						case *ast.ValueSpec:
							for i, ident := range s.Names {
								var val ast.Expr
								if i < len(s.Values) {
									val = s.Values[i]
								}
								if ident.Name == "_" {
									// Ignore `var _ SomeInterface = (*T)(nil)` compile assertions,
									// but keep side-effecting blank initializers like `var _ = register()`.
									if val != nil && containsCallExpr(val) {
										collectRefs(val, "", true)
									}
									continue
								}
								obj := pkg.TypesInfo.Defs[ident]
								key := deadCodeObjKey(obj, modulePath)
								if isPublic && !isTestFile && ident.IsExported() {
									addRoot(key)
								}
								if s.Type != nil {
									collectRefs(s.Type, key, false)
								}
								if val != nil {
									collectRefs(val, key, false)
								}
							}
						}
					}
				}
			}
		}
	}

	// Connect interface method nodes (`pkg::Iface.Method`) to every concrete type's
	// matching method, and attach external/public-SDK interface methods to concrete types.
	for tk, named := range concreteTypes {
		ptr := types.NewPointer(named)
		reexported := publicReexportedTypes[tk]
		for i := 0; i < named.NumMethods(); i++ {
			m := named.Method(i)
			if !m.Exported() {
				continue
			}
			mk := tk + "." + m.Name()
			// Methods on publicly aliased types, implicit stdlib interfaces, or any
			// implemented external/public-SDK interface (e.g. slog.Handler, http.Handler)
			// are kept live whenever the concrete type itself is live.
			if reexported || isImplicitStdlibMethod(m.Name()) || implementsInterfaceMethod(named, ptr, m.Name(), externalAndPublicIfaces) {
				addEdge(tk, mk)
			}
			// Anonymous interface method calls keep matching methods live when the type is live.
			addEdge("iface::*."+m.Name(), mk)
			for _, ifaceNamed := range moduleIfaces {
				iface := ifaceNamed.Underlying().(*types.Interface)
				if !interfaceHasMethod(iface, m.Name()) {
					continue
				}
				if types.Implements(named, iface) || types.Implements(ptr, iface) {
					imKey := deadCodeBasePkgPath(ifaceNamed.Obj().Pkg()) + "::" + ifaceNamed.Obj().Name() + "." + m.Name()
					addEdge(imKey, mk)
				}
			}
		}
	}

	// BFS reachability from all live roots.
	live := map[string]bool{}
	queue := make([]string, 0, len(roots))
	for k := range roots {
		if !live[k] {
			live[k] = true
			queue = append(queue, k)
		}
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for next := range edges[curr] {
			if !live[next] {
				live[next] = true
				queue = append(queue, next)
			}
		}
	}

	// Report every unreached exported declaration in <modulePath>/internal/...
	seen := map[string]bool{}
	var findings []deadSymbol
	internalPrefix := modulePath + "/internal/"

	for _, pkg := range pkgs {
		if pkg.Types == nil || strings.Contains(pkg.ID, " [") || strings.HasSuffix(pkg.ID, ".test") {
			continue
		}
		bp := deadCodeBasePkgPath(pkg.Types)
		if !strings.HasPrefix(bp, internalPrefix) {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			if !obj.Exported() {
				continue
			}
			pos := pkg.Fset.Position(obj.Pos())
			if strings.HasSuffix(pos.Filename, "_test.go") {
				continue
			}
			key := deadCodeObjKey(obj, modulePath)
			if seen[key] {
				continue
			}
			seen[key] = true

			kind := "symbol"
			switch x := obj.(type) {
			case *types.Func:
				kind = "func"
			case *types.TypeName:
				kind = "type"
				if named, ok := x.Type().(*types.Named); ok && !x.IsAlias() {
					for i := 0; i < named.NumMethods(); i++ {
						m := named.Method(i)
						if !m.Exported() {
							continue
						}
						mpos := pkg.Fset.Position(m.Pos())
						if strings.HasSuffix(mpos.Filename, "_test.go") {
							continue
						}
						mkey := deadCodeObjKey(m, modulePath)
						if seen[mkey] {
							continue
						}
						seen[mkey] = true
						if !live[mkey] {
							findings = append(findings, deadSymbol{
								pkgPath: bp,
								kind:    "method",
								name:    named.Obj().Name() + "." + m.Name(),
								file:    mpos.Filename,
								line:    mpos.Line,
							})
						}
					}
				}
			case *types.Const:
				kind = "const"
			case *types.Var:
				kind = "var"
			}

			if !live[key] {
				findings = append(findings, deadSymbol{
					pkgPath: bp,
					kind:    kind,
					name:    name,
					file:    pos.Filename,
					line:    pos.Line,
				})
			}
		}
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].file != findings[j].file {
			return findings[i].file < findings[j].file
		}
		if findings[i].line != findings[j].line {
			return findings[i].line < findings[j].line
		}
		return findings[i].name < findings[j].name
	})
	return findings, nil
}

func deadCodeBasePkgPath(p *types.Package) string {
	if p == nil {
		return ""
	}
	path := p.Path()
	if idx := strings.Index(path, " ["); idx >= 0 {
		path = path[:idx]
	}
	return path
}

func inModule(pkgPath, modulePath string) bool {
	return pkgPath == modulePath || strings.HasPrefix(pkgPath, modulePath+"/")
}

func isPublicModulePkg(pkgPath, pkgName, modulePath string) bool {
	if pkgName == "main" || strings.HasSuffix(pkgPath, "_test") {
		return false
	}
	if !inModule(pkgPath, modulePath) {
		return false
	}
	for _, prefix := range []string{modulePath + "/internal/", modulePath + "/cmd/", modulePath + "/scripts/"} {
		if strings.HasPrefix(pkgPath, prefix) {
			return false
		}
	}
	return true
}

func deadCodeObjKey(obj types.Object, modulePath string) string {
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	bp := deadCodeBasePkgPath(obj.Pkg())
	if !inModule(bp, modulePath) {
		return ""
	}
	if fn, ok := obj.(*types.Func); ok {
		if named := recvNamedType(fn); named != nil {
			return bp + "::" + named.Obj().Name() + "." + fn.Name()
		}
	}
	if v, ok := obj.(*types.Var); ok && v.IsField() {
		return ""
	}
	if obj.Parent() != nil && obj.Parent() != obj.Pkg().Scope() {
		return ""
	}
	return bp + "::" + obj.Name()
}

func recvNamedType(obj types.Object) *types.Named {
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil
	}
	return unwrapNamedType(sig.Recv().Type())
}

func unwrapNamedType(t types.Type) *types.Named {
	for {
		switch x := t.(type) {
		case *types.Pointer:
			t = x.Elem()
		case *types.Alias:
			t = types.Unalias(x)
		case *types.Named:
			return x
		default:
			return nil
		}
	}
}

func isGoTestEntrypoint(name string) bool {
	for _, prefix := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func containsCallExpr(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if _, ok := n.(*ast.CallExpr); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

func interfaceHasMethod(iface *types.Interface, name string) bool {
	for i := 0; i < iface.NumMethods(); i++ {
		if iface.Method(i).Name() == name {
			return true
		}
	}
	return false
}

func implementsInterfaceMethod(named *types.Named, ptr *types.Pointer, methodName string, ifaces []*types.Interface) bool {
	for _, iface := range ifaces {
		if iface.NumMethods() == 0 || !interfaceHasMethod(iface, methodName) {
			continue
		}
		if types.Implements(named, iface) || types.Implements(ptr, iface) {
			return true
		}
	}
	return false
}

// isImplicitStdlibMethod covers stdlib hooks invoked via anonymous interfaces
// (errors.Unwrap/Is/As, encoding/*, fmt) that may not be named as a package-level
// interface type in every importing package.
func isImplicitStdlibMethod(name string) bool {
	switch name {
	case "Error", "Unwrap", "Is", "As",
		"String", "GoString", "Format",
		"MarshalJSON", "UnmarshalJSON", "MarshalText", "UnmarshalText",
		"MarshalBinary", "UnmarshalBinary", "MarshalYAML", "UnmarshalYAML",
		"LogValue":
		return true
	}
	return false
}

// scanIgnoredBuildFiles parses files skipped by the active build tags (such as
// other OS files or opt-in integration tests) and marks referenced exported
// identifiers in module packages as roots so dead-code results stay stable across OSes.
func scanIgnoredBuildFiles(pkgs []*packages.Package, modulePath string) map[string]struct{} {
	used := map[string]struct{}{}
	fset := token.NewFileSet()
	seenFiles := map[string]bool{}

	for _, pkg := range pkgs {
		if strings.HasSuffix(pkg.ID, ".test") {
			continue
		}
		bp := pkg.PkgPath
		if idx := strings.Index(bp, " ["); idx >= 0 {
			bp = bp[:idx]
		}
		if !inModule(bp, modulePath) {
			continue
		}
		for _, path := range pkg.IgnoredFiles {
			if !strings.HasSuffix(path, ".go") || seenFiles[path] {
				continue
			}
			seenFiles[path] = true
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				continue
			}
			imports := map[string]string{} // local alias -> full import path
			for _, imp := range file.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil || !inModule(impPath, modulePath) {
					continue
				}
				alias := filepath.Base(impPath)
				if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
					alias = imp.Name.Name
				}
				imports[alias] = impPath
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if id, ok := x.X.(*ast.Ident); ok {
						if impPath, ok := imports[id.Name]; ok {
							used[impPath+"::"+x.Sel.Name] = struct{}{}
							return true
						}
					}
					if x.Sel.IsExported() {
						used["iface::*."+x.Sel.Name] = struct{}{}
					}
				case *ast.Ident:
					if x.IsExported() {
						used[bp+"::"+x.Name] = struct{}{}
					}
				}
				return true
			})
		}
	}
	return used
}
