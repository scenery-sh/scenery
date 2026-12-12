package generate

import (
	"fmt"
	"strings"
)

const typeScriptTestingFileName = "testing.ts"

// renderTSTesting renders testing.ts: offline scenario helpers for one
// generated client. Typed outcomes are encoded with the client's own binding
// descriptors and codec, and every fixture is checked by decoding it through
// the same response matcher the client uses. The package index does not
// re-export the module, so application bundles never include it.
func renderTSTesting(target Resource, methods []tsClientMethod) string {
	className := goName(target.Name) + "Client"
	var b strings.Builder
	b.WriteString("// Code generated for the application. DO NOT EDIT.\n")
	b.WriteString("// Offline scenario helpers: no helper here performs network I/O.\n")
	b.WriteString("import * as Runtime from \"./runtime.js\";\n")
	fmt.Fprintf(&b, "import { %s, bindings, typeRegistry, type %sOptions } from \"./client.js\";\n", className, className)
	b.WriteString("import type * as Types from \"./types.js\";\n\n")
	b.WriteString("// Typed outcome of each client method, exactly as the client returns it.\n")
	b.WriteString("export interface ClientOutcomes {\n")
	for _, method := range methods {
		fmt.Fprintf(&b, "  readonly %s: Types.%sOutcome;\n", method.name, method.operationName)
	}
	b.WriteString("}\n")
	optionsParam := "options?: ScenarioClientOptions"
	if tsRetryTarget(target).Enabled {
		optionsParam = "options: ScenarioClientOptions"
	}
	b.WriteString(strings.NewReplacer("__CLIENT__", className, "__OPTIONS_PARAM__", optionsParam).Replace(tsTestingSource))
	return b.String()
}

const tsTestingSource = `
export type ScenarioMethod = keyof ClientOutcomes;

// One scripted exchange: a typed outcome the server sends for the method, or a
// raw Response for malformed and out-of-contract payloads.
export type Scenario = {
  readonly [M in ScenarioMethod]:
    | { readonly method: M; readonly outcome: ClientOutcomes[M] }
    | { readonly method: M; readonly response: Response };
}[ScenarioMethod];

export interface ScenarioCall {
  readonly method: ScenarioMethod;
  readonly request: Request;
}

export interface ScenarioClient {
  readonly client: __CLIENT__;
  readonly fetch: typeof globalThis.fetch;
  readonly calls: readonly ScenarioCall[];
  // Throws when a scripted scenario was not consumed.
  assertDone(): void;
}

export type ScenarioClientOptions = Omit<__CLIENT__Options, "baseUrl" | "fetch"> & { readonly baseUrl?: Types.URLString };

// Raised for scenario mistakes: unsupported outcomes, unexpected or misrouted
// requests, and fixtures the client would decode differently. The client
// propagates it unchanged instead of reporting a network failure.
export class ScenarioError extends Error {
  constructor(message: string, readonly cause?: unknown) {
    super(message);
    this.name = "ScenarioError";
  }
}

const scenarioBindings: Readonly<Record<ScenarioMethod, Runtime.BindingCall>> = bindings;

type OutcomeShape = {
  readonly kind: string;
  readonly name: string;
  readonly value?: unknown;
  readonly receipt?: unknown;
  readonly problem?: unknown;
  readonly events?: unknown;
};

// Encodes a typed outcome into the HTTP response the contract declares for it.
// The response is decoded once through the client's matcher, so a fixture that
// the client would reject or read as another outcome fails here.
export async function outcomeResponse<M extends ScenarioMethod>(method: M, outcome: ClientOutcomes[M]): Promise<Response> {
  const binding = scenarioBindings[method];
  const shape = outcome as unknown as OutcomeShape;
  const label = String(method) + " " + shape.kind + " " + shape.name;
  const candidates = binding.responses.filter((candidate) => candidate.kind === shape.kind && candidate.name === shape.name);
  if (candidates.length !== 1) throw new ScenarioError(label + ": expected one declared response, found " + candidates.length);
  const candidate = candidates[0]!;
  const metadata = candidate as { readonly headers?: readonly unknown[]; readonly cookies?: readonly unknown[] };
  if ((binding as { readonly streamOut?: true }).streamOut === true || candidate.body?.codec === "sse" || shape.events !== undefined) {
    throw new ScenarioError(label + ": event stream outcomes are not supported; script a raw response");
  }
  if ((metadata.headers?.length ?? 0) > 0 || (metadata.cookies?.length ?? 0) > 0 || (candidate.body?.path.length ?? 0) > 0) {
    throw new ScenarioError(label + ": outcomes mapped to response headers, cookies, or a body field are not supported; script a raw response");
  }
  if (candidate.throwOnMatch === true) throw new ScenarioError(label + ": the client throws for this response; script a raw response");
  const payload = shape.kind === "result" ? shape.value : shape.kind === "enqueue" ? shape.receipt : shape.problem;
  let response: Response;
  if (candidate.body === undefined) {
    if (payload !== undefined && (typeof payload !== "object" || payload === null || Object.keys(payload).length !== 0)) {
      throw new ScenarioError(label + ": the response has no body, so the outcome must be empty");
    }
    response = new Response(null, { status: candidate.status });
  } else {
    const media = candidate.body.producedMediaTypes[0];
    if (media === undefined || media.includes("*")) throw new ScenarioError(label + ": the response media type is not concrete");
    let body: BodyInit;
    if (candidate.body.codec === "json" || candidate.body.codec === "problem_json") {
      body = Runtime.encodeTypedJSON(payload, candidate.body.value, typeRegistry);
    } else if (candidate.body.codec === "text" && typeof payload === "string") {
      body = payload;
    } else if (candidate.body.codec === "bytes" && payload instanceof Uint8Array) {
      body = new Uint8Array(payload);
    } else {
      throw new ScenarioError(label + ": " + candidate.body.codec + " responses with this value are not supported; script a raw response");
    }
    response = new Response(body, { status: candidate.status, headers: { "content-type": media } });
  }
  let decoded: unknown;
  try {
    decoded = await Runtime.matchResponse(response.clone(), binding, typeRegistry);
  } catch (cause) {
    throw new ScenarioError(label + ": the client cannot decode this outcome", cause);
  }
  const matched = decoded as OutcomeShape;
  if (matched.kind !== shape.kind || matched.name !== shape.name) {
    throw new ScenarioError(label + ": the client decodes this response as " + matched.kind + " " + matched.name);
  }
  return response;
}

// Builds a real generated client whose fetch serves the scripted scenarios in
// order. Requests are checked against the scenario's binding method and path
// and recorded in calls; an unscripted request fails with ScenarioError.
export function createScenarioClient(scenarios: readonly Scenario[], __OPTIONS_PARAM__): ScenarioClient {
  const baseUrl = options?.baseUrl ?? ("https://scenario.invalid" as Types.URLString);
  const basePath = new URL(baseUrl).pathname.replace(/\/$/, "");
  const queue = [...scenarios];
  const calls: ScenarioCall[] = [];
  const fetch = (async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const request = new Request(input, init);
    const pathname = new URL(request.url).pathname;
    const scenario = queue[0];
    if (scenario === undefined) throw new ScenarioError("unexpected request " + request.method + " " + pathname + ": no scenario left");
    const binding = scenarioBindings[scenario.method];
    if (request.method !== binding.method || !pathname.startsWith(basePath) || !bindingPathPattern(binding).test(pathname.slice(basePath.length))) {
      throw new ScenarioError("scenario " + String(scenario.method) + " expects " + binding.method + " " + binding.path + ", got " + request.method + " " + pathname);
    }
    queue.shift();
    calls.push(Object.freeze({ method: scenario.method, request }));
    return "response" in scenario ? scenario.response : outcomeResponse(scenario.method, scenario.outcome as never);
  }) as typeof globalThis.fetch;
  const client = new __CLIENT__({ ...options, baseUrl, fetch } as __CLIENT__Options);
  return Object.freeze({
    client,
    fetch,
    calls,
    assertDone(): void {
      if (queue.length > 0) throw new ScenarioError(queue.length + " scenario(s) not consumed: " + queue.map((item) => String(item.method)).join(", "));
    },
  });
}

function bindingPathPattern(binding: Runtime.BindingCall): RegExp {
  const pattern = binding.path
    .split(/(\{[^}]+\})/)
    .map((part) => (/^\{[^}]+\}$/.test(part) ? "[^/]+" : part.replace(/[.*+?^$()|[\]\\]/g, "\\$&")))
    .join("");
  return new RegExp("^" + pattern + (binding.pathTail === undefined ? "" : "(?:/.*)?") + "$");
}
`
