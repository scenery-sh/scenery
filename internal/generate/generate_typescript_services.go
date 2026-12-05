package generate

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// renderTSServiceClients emits one tree-shakeable TypeScript client module per
// Scenery module under `services/<module-slug>.ts`. Each module carries only
// its own operations and reachable `typeRegistry` slice, with no runtime import
// of the monolithic `client.ts`.
func renderTSServiceClients(target Resource, bindings, resources []Resource, root string) []generatedFile {
	grouped := map[string][]Resource{}
	for _, binding := range bindings {
		module := binding.Module
		if module == "" {
			module = "app"
		}
		grouped[module] = append(grouped[module], binding)
	}
	if len(grouped) == 0 {
		return nil
	}
	modules := make([]string, 0, len(grouped))
	for module := range grouped {
		modules = append(modules, module)
	}
	sort.Strings(modules)

	files := make([]generatedFile, 0, len(modules))
	for _, module := range modules {
		moduleBindings := grouped[module]
		sort.Slice(moduleBindings, func(i, j int) bool { return moduleBindings[i].Address < moduleBindings[j].Address })
		slug := tsServiceModuleSlug(module)
		files = append(files, generatedFile{
			Path:  filepath.Join(root, "services", slug+".ts"),
			Bytes: []byte(renderTSServiceClientModule(target, module, moduleBindings, resources)),
		})
	}
	return files
}

func tsServiceModuleSlug(module string) string {
	return strings.ReplaceAll(strings.Trim(module, "/"), "/", "-")
}

func tsServiceClientClassName(module string) string {
	return goName(strings.ReplaceAll(strings.Trim(module, "/"), "/", "_")) + "Client"
}

func renderTSServiceClientModule(target Resource, module string, moduleBindings, resources []Resource) string {
	className := tsServiceClientClassName(module)
	retry := tsRetryTarget(target)
	methods := tsClientMethods(moduleBindings, resources)
	var b strings.Builder
	b.WriteString("// Code generated for the application. DO NOT EDIT.\n")
	b.WriteString("import * as Runtime from \"../runtime.js\";\n")
	b.WriteString("import type * as Types from \"../types.js\";\n\n")
	fmt.Fprintf(&b, "export interface %sOptions { readonly baseUrl: Types.URLString; readonly fetch?: typeof globalThis.fetch; readonly defaultHeaders?: Readonly<Record<string, string>>; readonly authentication?: Runtime.AuthenticationOptions; readonly onTrace?: Runtime.ClientTraceObserver", className)
	if retry.Enabled {
		b.WriteString("; readonly retryRuntime: Runtime.RetryRuntime")
	}
	b.WriteString(" }\n\n")
	b.WriteString(renderTSRegistry(reachableResources(resources, moduleBindings)))
	if len(methods) > 0 {
		b.WriteString(renderTSBindingsTable(methods))
	}
	fmt.Fprintf(&b, "\nexport interface %sThrowing {\n", className)
	for _, method := range methods {
		fmt.Fprintf(&b, "  readonly %s: (%s: Types.%sInput, options?: Runtime.CallOptions) => Promise<Runtime.OutcomeValue<Types.%sOutcome>>;\n", method.name, method.inputName, method.operationName, method.operationName)
	}
	b.WriteString("}\n")
	fmt.Fprintf(&b, "\nexport class %s {\n", className)
	b.WriteString("  readonly #baseUrl: string;\n  readonly #fetch: typeof globalThis.fetch;\n  readonly #headers: Readonly<Record<string, string>>;\n  readonly #authentication?: Runtime.AuthenticationOptions;\n")
	fmt.Fprintf(&b, "  readonly orThrow: %sThrowing;\n", className)
	if retry.Enabled {
		b.WriteString("  readonly #retryRuntime: Runtime.RetryRuntime;\n")
	}
	if len(methods) > 0 {
		b.WriteString("  readonly #transport: Runtime.InvokeTransport;\n")
	}
	fmt.Fprintf(&b, "  constructor(options: %sOptions) {\n", className)
	b.WriteString("    if (!/^https?:\\/\\/[^/?#]+(?:\\/[^?#]*)?$/.test(options.baseUrl)) throw new Runtime.ClientError(\"invalid_options\", \"\", \"baseUrl must be an absolute hierarchical HTTP URL without query or fragment\");\n")
	b.WriteString("    this.#baseUrl = options.baseUrl.replace(/\\/$/, \"\");\n    this.#fetch = options.fetch ?? globalThis.fetch.bind(globalThis);\n    this.#headers = Object.freeze({ ...(options.defaultHeaders ?? {}) });\n    this.#authentication = options.authentication === undefined ? undefined : Object.freeze({ ...options.authentication });\n")
	if retry.Enabled {
		b.WriteString("    this.#retryRuntime = options.retryRuntime;\n")
	}
	if len(methods) > 0 {
		b.WriteString("    this.#transport = { baseUrl: this.#baseUrl, fetch: this.#fetch, headers: this.#headers, authentication: this.#authentication, onTrace: options.onTrace")
		if retry.Enabled {
			fmt.Fprintf(&b, ", retryRuntime: this.#retryRuntime, retry: { maximumAttempts: %d, statuses: %s, maximumDelayMilliseconds: %d }", retry.MaximumAttempts, retry.StatusesLiteral, retry.MaximumDelayMilliseconds)
		}
		b.WriteString(" };\n")
		fmt.Fprintf(&b, "    this.orThrow = Runtime.createThrowingClient<%s, %sThrowing>(this, Object.keys(bindings));\n", className, className)
	} else {
		fmt.Fprintf(&b, "    this.orThrow = Object.freeze({}) as %sThrowing;\n", className)
	}
	b.WriteString("  }\n")
	for _, method := range methods {
		fmt.Fprintf(&b, "  async %s(%s: Types.%sInput, options: Runtime.CallOptions = {}): Promise<Types.%sOutcome> {\n", method.name, method.inputName, method.operationName, method.operationName)
		fmt.Fprintf(&b, "    return Runtime.invoke(this.#transport, bindings.%s, %s, options, typeRegistry) as Promise<Types.%sOutcome>;\n  }\n", method.name, method.inputName, method.operationName)
	}
	b.WriteString("}\n\n")
	fmt.Fprintf(&b, "export function create%s(options: %sOptions): %s {\n  return new %s(options);\n}\n", className, className, className, className)
	return b.String()
}
