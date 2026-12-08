package generate

import (
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/model"
	"scenery.sh/internal/scn"
)

func nativeGoPackage(appModel *model.App, resources []Resource, module string) *model.Package {
	implementationImport := ""
	root := "."
	for _, resource := range resources {
		if resource.Kind != "scenery.module" || moduleInstancePath(resource) != module {
			continue
		}
		if contractImport, ok := moduleContractImportPath(resources, module); ok {
			implementationImport = strings.TrimSuffix(contractImport, "/scenerycontract")
		}
		root = stringValue(resource.Spec["workspace_package_root"])
		if root == "" {
			root = stringValue(resource.Spec["source"])
		}
		break
	}
	root = filepath.ToSlash(filepath.Clean(strings.TrimPrefix(root, "./")))
	for _, pkg := range appModel.Packages {
		if implementationImport != "" && pkg.ImportPath == implementationImport {
			return pkg
		}
		if filepath.ToSlash(filepath.Clean(pkg.RelDir)) == root {
			return pkg
		}
	}
	return nil
}

func nativeServiceNamedType(pkg *model.Package, constructor string) *types.Named {
	if pkg == nil || pkg.Analysis == nil {
		return nil
	}
	object := pkg.Analysis.Types.Scope().Lookup(constructor)
	signature, _ := objectTypeSignature(object)
	if signature == nil || signature.Results().Len() == 0 {
		return nil
	}
	pointer, _ := signature.Results().At(0).Type().(*types.Pointer)
	if pointer == nil {
		return nil
	}
	named, _ := pointer.Elem().(*types.Named)
	return named
}

func objectTypeSignature(object types.Object) (*types.Signature, bool) {
	if object == nil {
		return nil, false
	}
	signature, ok := object.Type().(*types.Signature)
	return signature, ok
}

func goObjectLocation(appModel *model.App, pkg *model.Package, pos token.Pos) (string, *scn.Range, int) {
	if pkg == nil || pkg.Analysis == nil || pkg.Analysis.Fset == nil || !pos.IsValid() {
		fallback := ""
		if pkg != nil && pkg.RelDir != "" && pkg.RelDir != "." {
			fallback = filepath.ToSlash(filepath.Join(pkg.RelDir, "service.go"))
		} else if pkg != nil {
			fallback = "service.go"
		}
		return fallback, nil, 0
	}
	position := pkg.Analysis.Fset.Position(pos)
	rel := position.Filename
	if appModel != nil && appModel.Root != "" && filepath.IsAbs(rel) {
		if resolvedRoot, err := filepath.EvalSymlinks(appModel.Root); err == nil {
			if resolvedFile, ferr := filepath.EvalSymlinks(rel); ferr == nil {
				if r, rerr := filepath.Rel(resolvedRoot, resolvedFile); rerr == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
					rel = r
				}
			}
		}
		if filepath.IsAbs(rel) {
			if r, rerr := filepath.Rel(appModel.Root, rel); rerr == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				rel = r
			}
		}
	}
	rel = filepath.ToSlash(rel)
	rng := &scn.Range{
		Start: scn.Position{Line: position.Line, Column: max(1, position.Column)},
		End:   scn.Position{Line: position.Line, Column: max(1, position.Column)},
	}
	return rel, rng, position.Line
}

func formatFileLine(file string, line int) string {
	if file == "" {
		return ""
	}
	if line > 0 {
		return fmt.Sprintf("%s:%d", file, line)
	}
	return file
}

func validateNativeGoServices(appModel *model.App, resources []Resource) []Diagnostic {
	return validateNativeGoServicesForModules(appModel, resources, nil)
}

func validateNativeGoServicesForModules(appModel *model.App, resources []Resource, modules map[string]bool) []Diagnostic {
	var diagnostics []Diagnostic
	for _, resource := range resources {
		if resource.Kind != "scenery.service" || resource.Origin.Kind != "authored" || stringValue(resource.Spec["runtime"]) != "go" {
			continue
		}
		if modules != nil && !modules[resource.Module] {
			continue
		}
		implementation, _ := resource.Spec["implementation"].(map[string]any)
		constructor := stringValue(implementation["constructor"])
		if constructor == "" || !token.IsExported(constructor) {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN6110", Severity: "error", Message: "native Go service requires an exported constructor", Address: resource.Address})
			continue
		}
		pkg := nativeGoPackage(appModel, resources, resource.Module)
		if pkg == nil || pkg.Analysis == nil {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN6111", Severity: "error", Message: "native Go service package not found", Address: resource.Address})
			continue
		}
		object := pkg.Analysis.Types.Scope().Lookup(constructor)
		named := nativeServiceNamedType(pkg, constructor)
		receiver := "Service"
		if named != nil {
			receiver = named.Obj().Name()
		}
		sig := goConstructorSignature(constructor, resource.Name, receiver)
		expected := expectedSignature(sig)
		if object == nil {
			file, _, _ := goObjectLocation(appModel, pkg, token.NoPos)
			diagnostics = append(diagnostics, Diagnostic{
				Code:        "SCN6112",
				Severity:    "error",
				Message:     "native constructor " + constructor + " not found",
				Address:     resource.Address,
				Path:        file,
				Suggestions: []string{expected},
				Details: map[string]any{
					"file":      file,
					"location":  file,
					"signature": sig,
				},
			})
			continue
		}
		signature, ok := object.Type().(*types.Signature)
		want := goName(resource.Name) + "ConstructorInput"
		if !ok || signature.Params().Len() != 2 || signature.Results().Len() != 2 ||
			!isContextParameter(signature) || !contractTypeMatches(signature.Params().At(1).Type(), want) ||
			types.TypeString(signature.Results().At(1).Type(), packageQualifier) != "error" || named == nil {
			file, rng, line := goObjectLocation(appModel, pkg, object.Pos())
			diagnostics = append(diagnostics, Diagnostic{
				Code:        "SCN6113",
				Severity:    "error",
				Message:     "native constructor " + constructor + " has type " + types.TypeString(object.Type(), packageQualifier),
				Address:     resource.Address,
				Path:        file,
				Range:       rng,
				Suggestions: []string{expected},
				Details: map[string]any{
					"file":      file,
					"line":      line,
					"location":  formatFileLine(file, line),
					"signature": sig,
				},
			})
			continue
		}
		diagnostics = append(diagnostics, validateLifecycleMethods(appModel, pkg, resource, named)...)
	}
	return diagnostics
}

func validateLifecycleMethods(appModel *model.App, pkg *model.Package, resource Resource, named *types.Named) []Diagnostic {
	lifecycle, _ := resource.Spec["lifecycle"].(map[string]any)
	if lifecycle == nil || named == nil {
		return nil
	}
	var diagnostics []Diagnostic
	for _, phase := range []string{"start", "stop"} {
		method := stringValue(lifecycle[phase])
		if method == "" {
			continue
		}
		expectedSig := fmt.Sprintf("func (service *%s) %s(ctx context.Context) error", named.Obj().Name(), method)
		selection := types.NewMethodSet(types.NewPointer(named)).Lookup(nil, method)
		if selection == nil {
			file, rng, line := goObjectLocation(appModel, pkg, named.Obj().Pos())
			diagnostics = append(diagnostics, Diagnostic{
				Code:        "SCN6114",
				Severity:    "error",
				Message:     "lifecycle method " + method + " not found",
				Address:     resource.Address,
				Path:        file,
				Range:       rng,
				Suggestions: []string{expectedSignature(expectedSig)},
				Details: map[string]any{
					"file":      file,
					"line":      line,
					"location":  formatFileLine(file, line),
					"signature": expectedSig,
				},
			})
			continue
		}
		signature, ok := selection.Obj().Type().(*types.Signature)
		if !ok || signature.Params().Len() != 1 || signature.Results().Len() != 1 || types.TypeString(signature.Results().At(0).Type(), packageQualifier) != "error" {
			file, rng, line := goObjectLocation(appModel, pkg, selection.Obj().Pos())
			diagnostics = append(diagnostics, Diagnostic{
				Code:        "SCN6115",
				Severity:    "error",
				Message:     "lifecycle method " + method + " must accept context and return error",
				Address:     resource.Address,
				Path:        file,
				Range:       rng,
				Suggestions: []string{expectedSignature(expectedSig)},
				Details: map[string]any{
					"file":      file,
					"line":      line,
					"location":  formatFileLine(file, line),
					"signature": expectedSig,
				},
			})
		}
	}
	return diagnostics
}

func validateNativeGoHandlers(appModel *model.App, resources []Resource) []Diagnostic {
	return validateNativeGoHandlersForModules(appModel, resources, nil)
}

func validateNativeGoHandlersForModules(appModel *model.App, resources []Resource, modules map[string]bool) []Diagnostic {
	var diagnostics []Diagnostic
	byAddress := resourcesByAddress(&Manifest{Resources: resources})
	for _, operation := range resources {
		if operation.Kind != "scenery.operation" || operation.Origin.Kind != "authored" {
			continue
		}
		if modules != nil && !modules[operation.Module] {
			continue
		}
		if refString(operation.Spec["library"]) != "" {
			continue
		}
		handler, _ := operation.Spec["handler"].(map[string]any)
		methodName := stringValue(handler["method"])
		if methodName == "" {
			continue
		}
		serviceResource := byAddress[resolveResourceRef(operation, refString(operation.Spec["service"]), "service")]
		if compiler.IsExternalWorkerRuntime(stringValue(serviceResource.Spec["runtime"])) {
			continue
		}
		implementation, _ := serviceResource.Spec["implementation"].(map[string]any)
		pkg := nativeGoPackage(appModel, resources, operation.Module)
		named := nativeServiceNamedType(pkg, stringValue(implementation["constructor"]))
		if pkg == nil || named == nil {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN6101", Severity: "error", Message: "native operation " + operation.Address + " has no Go service type", Address: operation.Address})
			continue
		}
		contract := DescribeOperationContract(resources, serviceResource, operation, named.Obj().Name())
		expected := expectedSignature(contract.Signature)
		suggestions := []string{expected, contract.FormatText()}
		related := []graph.Related{{Address: operation.Address}}

		selection := types.NewMethodSet(types.NewPointer(named)).Lookup(nil, methodName)
		if selection == nil {
			file, rng, line := goObjectLocation(appModel, pkg, named.Obj().Pos())
			diagnostics = append(diagnostics, Diagnostic{
				Code:        "SCN6103",
				Severity:    "error",
				Message:     "native handler method " + methodName + " not found",
				Address:     operation.Address,
				Path:        file,
				Range:       rng,
				Related:     related,
				Suggestions: suggestions,
				Details: map[string]any{
					"file":           file,
					"line":           line,
					"location":       formatFileLine(file, line),
					"signature":      contract.Signature,
					"contract_types": contract,
				},
			})
			continue
		}
		file, rng, line := goObjectLocation(appModel, pkg, selection.Obj().Pos())
		details := map[string]any{
			"file":           file,
			"line":           line,
			"location":       formatFileLine(file, line),
			"signature":      contract.Signature,
			"contract_types": contract,
		}
		wantResults := 2
		streaming := operationUsesHTTPStream(operation, resources)
		streamOut := operationUsesHTTPStreamOut(operation, resources)
		if streaming || streamOut {
			wantResults = 3
		}
		signature, ok := selection.Obj().Type().(*types.Signature)
		observed := "native handler " + methodName + " has type " + types.TypeString(selection.Obj().Type(), packageQualifier)
		if !ok || signature.Params().Len() != 2 || signature.Results().Len() != wantResults || !isContextParameter(signature) {
			diagnostics = append(diagnostics, Diagnostic{
				Code:        "SCN6104",
				Severity:    "error",
				Message:     observed,
				Address:     operation.Address,
				Path:        file,
				Range:       rng,
				Related:     related,
				Suggestions: suggestions,
				Details:     details,
			})
			continue
		}
		name := goName(operation.Name)
		valid := contractTypeMatches(signature.Params().At(1).Type(), name+"Input") &&
			contractTypeMatches(signature.Results().At(0).Type(), name+"Outcome") &&
			types.TypeString(signature.Results().At(wantResults-1).Type(), packageQualifier) == "error"
		if streaming {
			stream := types.TypeString(signature.Results().At(1).Type(), packageQualifier)
			valid = valid && (stream == "scenery.sh.ByteStream" || strings.HasSuffix(stream, "/runtime.ContractByteStream"))
		} else if streamOut {
			valid = valid && contractStreamTypeMatches(signature.Results().At(0).Type(), signature.Results().At(1).Type(), name+"Stream")
		}
		if !valid {
			diagnostics = append(diagnostics, Diagnostic{
				Code:        "SCN6105",
				Severity:    "error",
				Message:     observed,
				Address:     operation.Address,
				Path:        file,
				Range:       rng,
				Related:     related,
				Suggestions: suggestions,
				Details:     details,
			})
		}
	}
	return diagnostics
}

func isContextParameter(signature *types.Signature) bool {
	return types.TypeString(types.Unalias(signature.Params().At(0).Type()), packageQualifier) == "context.Context"
}

// contractTypeMatches accepts the generated contract type named want or any
// type identical to it. Generated contracts declare an operation's input as an
// alias when it reuses a shared record (`type FinishInput = SessionRef`); a
// handler may spell either name because Go treats them as the same type.
func contractTypeMatches(got types.Type, want string) bool {
	if strings.HasSuffix(types.TypeString(got, packageQualifier), "/scenerycontract."+want) {
		return true
	}
	named, ok := types.Unalias(got).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || !strings.HasSuffix(named.Obj().Pkg().Path(), "/scenerycontract") {
		return false
	}
	expected, ok := named.Obj().Pkg().Scope().Lookup(want).(*types.TypeName)
	return ok && types.Identical(types.Unalias(expected.Type()), types.Unalias(got))
}

func contractStreamTypeMatches(outcomeType, got types.Type, want string) bool {
	named, ok := types.Unalias(outcomeType).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || !strings.HasSuffix(named.Obj().Pkg().Path(), "/scenerycontract") {
		return false
	}
	expected, ok := named.Obj().Pkg().Scope().Lookup(want).(*types.TypeName)
	return ok && types.Identical(types.Unalias(expected.Type()), types.Unalias(got))
}

func packageQualifier(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	return pkg.Path()
}
