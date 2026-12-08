package main

import (
	"errors"
	"path/filepath"
	"strings"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/generate"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/rustbuild"
)

func workerCheckDiagnostic(result *compiler.Result, err error) graph.Diagnostic {
	diagnostic := graph.Diagnostic{Code: "SCN6163", Severity: "error", Message: boundedOutput(err.Error())}
	var address, modDir, modName, runtime string
	g, hasGraph := partialOrFullGraph(result)
	var modules []agentModule
	if hasGraph {
		modules, _ = g.modules()
	}
	if failure, ok := errors.AsType[*workerJSBuildError](err); ok {
		diagnostic.Code = "SCN6167"
		address = failure.service
	}
	if failure, ok := errors.AsType[*workerPythonBuildError](err); ok {
		diagnostic.Code = "SCN6171"
		address = failure.service
	}
	if failure, ok := errors.AsType[*rustbuild.CommandError](err); ok {
		for _, module := range modules {
			if filepath.Clean(failure.Service.ModuleDirectory) == module.Directory {
				address = graph.ResourceAddress(module.Name, "service", failure.Service.ServiceName)
				break
			}
		}
	}
	if result == nil || result.Manifest == nil {
		return diagnostic
	}
	for _, resource := range result.Manifest.Resources {
		if resource.Address != address {
			continue
		}
		for _, m := range modules {
			if m.Name == resource.Module {
				modDir, modName, runtime = m.Directory, m.Name, m.Runtime
				break
			}
		}
		diagnostic.Address = address
		suggestions := []string{"Expected signatures:\n" + strings.Join(generate.WorkerSignatures(result.Manifest.Resources, resource), "\n")}

		var contracts []generate.OperationContractSummary
		for _, op := range result.Manifest.Resources {
			if op.Kind != "scenery.operation" || workerReference(op, op.Spec["service"], "service") != resource.Address {
				continue
			}
			c := generate.DescribeOperationContract(result.Manifest.Resources, resource, op, "Service")
			contracts = append(contracts, c)
			suggestions = append(suggestions, c.FormatText())
		}
		diagnostic.Suggestions = suggestions

		file, rng, line := parseDiagnosticFileLine(result.Root, err.Error(), modDir)
		if file == "" && hasGraph && modName != "" {
			sym := g.buildModuleSymbolIndex(modDir, modName, runtime)
			ctor := g.constructorContext(resource, sym)
			file = ctor.File
			line = ctor.Line
		}
		if file != "" {
			diagnostic.Path = file
			diagnostic.Range = rng
			diagnostic.Details = map[string]any{
				"file":           file,
				"line":           line,
				"location":       formatAgentLocation(file, line),
				"contract_types": contracts,
			}
		}
		break
	}
	return diagnostic
}
