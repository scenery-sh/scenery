package generate

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/parse"
)

// VerifyImplementation checks native Go services against artifacts rendered
// from the same immutable compiler result without writing them.
func VerifyImplementation(result *compiler.Result) []Diagnostic {
	var check CheckResult
	return check.verifyImplementation(result)
}

func (check *CheckResult) verifyImplementation(result *compiler.Result) []Diagnostic {
	if result == nil || result.Manifest == nil {
		return nil
	}
	if !usesGoImplementation(result.Manifest.Resources) || !hasNativeGoHandlers(result.Manifest.Resources) {
		return nil
	}
	if err := validateInvariantPackageABIs(result); err != nil {
		return []Diagnostic{{Code: "SCN6208", Severity: "error", Message: err.Error()}}
	}
	files, err := goVerificationFiles(result)
	if err != nil {
		return []Diagnostic{{Code: "SCN6207", Severity: "error", Message: err.Error()}}
	}
	overlay, err := generatedGoVerificationOverlay(files)
	if err != nil {
		return []Diagnostic{{Code: "SCN6207", Severity: "error", Message: err.Error()}}
	}
	targets, err := compiler.VerificationGoTargets(result)
	if err != nil {
		return []Diagnostic{{Code: "SCN6202", Severity: "error", Message: fmt.Sprintf("resolve Go verification targets: %v", err)}}
	}
	// An analysis that reported nothing leaves a proof named by everything it
	// consumed, so a later check of exactly those inputs, usually another
	// process, does not load and type-check the application again.
	proof, inputs := captureImplementationProof(result, overlay, targets)
	check.VerifiedGoInputs = inputs
	if implementationProven(proof) {
		return nil
	}
	diagnostics := verifyGoTargetsIncremental(context.Background(), result, result.Root, overlay, targets, inputs)
	if len(diagnostics) == 0 {
		recordImplementationProof(proof)
	}
	return diagnostics
}

func verifyGoTargets(ctx context.Context, result *compiler.Result, root string, overlay map[string][]byte, targets []compiler.GoBuildTarget) []Diagnostic {
	var diagnostics []Diagnostic
	for _, target := range targets {
		sourceContext := target.Context
		verificationContext := sourceContext
		verificationContext.Patterns = slices.Clone(sourceContext.Patterns)
		appModel, appModelErr := parse.AnalyzeTargetContext(ctx, root, result.Manifest.Application.Name, overlay, verificationContext)
		if appModelErr != nil {
			if ctx.Err() != nil {
				return diagnostics
			}
			if missing, err := parse.MissingHermeticModulePackages(sourceContext); err == nil && len(missing) > 0 {
				diagnostics = append(diagnostics, hermeticModuleCacheDiagnostic(target.Address, missing))
				continue
			}
			if abiDiags := diagnoseNativeGoMismatchWithoutAdapters(ctx, result, root, overlay, target); len(abiDiags) > 0 {
				diagnostics = append(diagnostics, abiDiags...)
				continue
			}
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN6202", Severity: "error", Message: fmt.Sprintf("staged Go implementation verification failed for %s: %v", target.Address, appModelErr), Address: target.Address})
			continue
		}
		if target.Role == "contract" {
			continue
		}
		diagnostics = append(diagnostics, validateNativeGoServices(appModel, result.Manifest.Resources)...)
		diagnostics = append(diagnostics, validateNativeGoHandlers(appModel, result.Manifest.Resources)...)
	}
	return diagnostics
}

func hermeticModuleCacheDiagnostic(address string, missing []string) Diagnostic {
	const previewLimit = 5
	preview := missing
	if len(preview) > previewLimit {
		preview = preview[:previewLimit]
	}
	summary := strings.Join(preview, ", ")
	if remaining := len(missing) - len(preview); remaining > 0 {
		summary += fmt.Sprintf(" (+%d more)", remaining)
	}
	return Diagnostic{
		Code:     "SCN6202",
		Severity: "error",
		Message: fmt.Sprintf(
			"staged Go implementation verification cannot run for %s: hermetic module cache is missing %d imported packages: %s",
			address,
			len(missing),
			summary,
		),
		Address: address,
		Suggestions: []string{
			"Run `go mod download` in the target Go module, then rerun `scenery check -o json`.",
		},
		Details: map[string]any{"missing_packages": slices.Clone(missing)},
	}
}

func diagnoseNativeGoMismatchWithoutAdapters(ctx context.Context, result *compiler.Result, root string, overlay map[string][]byte, target compiler.GoBuildTarget) []Diagnostic {
	if target.Role == "contract" || len(overlay) == 0 {
		return nil
	}
	contractsOnly := make(map[string][]byte, len(overlay))
	scenerygenPrefix := filepath.ToSlash(filepath.Join(root, "internal", "scenerygen")) + "/"
	filtered := false
	for path, data := range overlay {
		slash := filepath.ToSlash(path)
		if strings.HasPrefix(slash, scenerygenPrefix) || strings.Contains(slash, "/internal/scenerygen/") {
			filtered = true
			continue
		}
		contractsOnly[path] = data
	}
	if !filtered {
		return nil
	}
	verificationContext := target.Context
	verificationContext.Patterns = slices.Clone(target.Context.Patterns)
	appModel, err := parse.AnalyzeTargetContext(ctx, root, result.Manifest.Application.Name, contractsOnly, verificationContext)
	if err != nil || appModel == nil {
		return nil
	}
	var diagnostics []Diagnostic
	diagnostics = append(diagnostics, validateNativeGoServices(appModel, result.Manifest.Resources)...)
	diagnostics = append(diagnostics, validateNativeGoHandlers(appModel, result.Manifest.Resources)...)
	return diagnostics
}

func usesGoImplementation(resources []Resource) bool {
	for _, resource := range resources {
		if resource.Kind == "scenery.go-target" {
			return true
		}
	}
	return false
}

func hasNativeGoHandlers(resources []Resource) bool {
	for _, resource := range resources {
		if resource.Kind != "scenery.operation" || resource.Origin.Kind != "authored" {
			continue
		}
		handler, _ := resource.Spec["handler"].(map[string]any)
		if handler != nil {
			return true
		}
	}
	return false
}
