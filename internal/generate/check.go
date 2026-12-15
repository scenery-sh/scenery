package generate

import (
	"maps"
	"slices"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/parse"
)

type CheckResult struct {
	// VerifiedOutputs holds the digests from artifact comparisons and SQLC
	// ownership receipts. A cache writer must match every path and digest.
	VerifiedOutputs       map[string]string              `json:"-"`
	VerifiedGoInputs      map[string]parse.AnalysisInput `json:"-"`
	Diagnostics           []Diagnostic
	ImplementationStatus  string
	ImplementationChecked bool
}

// Check verifies generated artifacts and native Go implementations without
// mutating the compiler result or the workspace.
func Check(result *compiler.Result) CheckResult {
	if result != nil && result.Valid() {
		defer beginArtifactCheckScope(result)()
	}
	check := checkGeneratedArtifacts(result)
	if result != nil && result.Valid() {
		finishImplementationCheck(&check, check.verifyImplementation(result))
	}
	return check
}

func checkGeneratedArtifacts(result *compiler.Result) CheckResult {
	checked := result != nil && result.Manifest != nil && usesGoImplementation(result.Manifest.Resources) && hasNativeGoHandlers(result.Manifest.Resources)
	check := CheckResult{ImplementationStatus: "not_requested", ImplementationChecked: checked}
	if result == nil || !result.Valid() {
		return check
	}
	// The check renders its projections from this one result and looks beneath
	// one root for each; it changes neither, so they share both observations.
	defer beginArtifactCheckScope(result)()
	check.VerifiedOutputs = make(map[string]string)
	// SQLC runs separately. Pin its published digests before Go verification
	// rather than accepting whatever output appears during cache capture.
	if receipt, err := compiler.ReadSQLCArtifactReceipt(result.Root); err == nil {
		maps.Copy(check.VerifiedOutputs, receipt.Files)
	}
	if usesGoImplementation(result.Manifest.Resources) || slices.ContainsFunc(result.Manifest.Resources, func(resource Resource) bool { return resource.Kind == "scenery.go-module" }) {
		if verified, err := GenerateGoContractsFromResult(result, true); err != nil {
			check.Diagnostics = append(check.Diagnostics, Diagnostic{Code: "SCN6204", Severity: "error", Message: err.Error(), Suggestions: []string{
				"Run `scenery check --fix -o json` in the app root to regenerate stale artifacts and re-check in one pass.",
				"Run `scenery generate --target contracts -o json` in the app root after resolving any output ownership conflicts.",
			}})
		} else {
			maps.Copy(check.VerifiedOutputs, verified.outputDigests)
		}
	}
	refresh := typescriptRefreshSuggestions(result)
	if files, err := renderTypeScriptClientFilesByMode(result, "", true); err != nil {
		check.Diagnostics = append(check.Diagnostics, Diagnostic{Code: "SCN6204", Severity: "error", Message: err.Error(), Suggestions: refresh})
	} else if err := verifyRenderedTypeScriptReact(result, sourceTypeScriptTargets(typescriptTargets(result.Manifest.Resources, "")), files); err != nil {
		check.Diagnostics = append(check.Diagnostics, Diagnostic{Code: "SCN6204", Severity: "error", Message: err.Error(), Suggestions: refresh})
	} else if verified, err := finishGeneratedFiles(result.Root, files, true, "generated TypeScript clients are stale"); err != nil {
		check.Diagnostics = append(check.Diagnostics, Diagnostic{Code: "SCN6204", Severity: "error", Message: err.Error(), Suggestions: refresh})
	} else {
		maps.Copy(check.VerifiedOutputs, verified.outputDigests)
	}
	return check
}

func finishImplementationCheck(check *CheckResult, diagnostics []Diagnostic) {
	check.Diagnostics = append(check.Diagnostics, diagnostics...)
	if check.ImplementationChecked {
		check.ImplementationStatus = "valid"
		for _, diagnostic := range check.Diagnostics {
			if diagnostic.Severity == "error" {
				check.ImplementationStatus = "invalid"
				break
			}
		}
	}
}

// typescriptRefreshSuggestions names the exact regeneration command for every
// declared TypeScript client target so stale-artifact diagnostics are
// actionable without reading generator internals.
func typescriptRefreshSuggestions(result *compiler.Result) []string {
	suggestions := []string{"Run `scenery check --fix -o json` in the app root to regenerate stale artifacts and re-check in one pass."}
	for _, target := range typescriptTargets(result.Manifest.Resources, "") {
		suggestions = append(suggestions, "Run `scenery generate --target typescript_client."+target.Name+" -o json` in the app root to refresh committed generated clients.")
	}
	return suggestions
}

// ApplyCheck records one generation/implementation check on the immutable
// compiler snapshot used to perform it.
func ApplyCheck(result *compiler.Result, check CheckResult) {
	if result == nil {
		return
	}
	result.Diagnostics = append(result.Diagnostics, check.Diagnostics...)
	result.ImplementationStatus = check.ImplementationStatus
	if result.Manifest != nil {
		result.Manifest.Diagnostics = append([]Diagnostic{}, result.Diagnostics...)
	}
}
