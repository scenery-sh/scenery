// Code generated for the application. DO NOT EDIT.
import * as Runtime from "./runtime.js";
import type * as Types from "./types.js";

import { createAssistantClients, type AssistantClients, type AssistantTransportOptions } from "./assistant.js";

export interface PublicApiClientOptions { readonly baseUrl: Types.URLString; readonly fetch?: typeof globalThis.fetch; readonly defaultHeaders?: Readonly<Record<string, string>>; readonly authentication?: Runtime.AuthenticationOptions; readonly onTrace?: Runtime.ClientTraceObserver }

const typeRegistry: Runtime.TypeRegistry = /* @__PURE__ */ Runtime.freezeMetadata({"house/record/process_scene_input":{"fields":[{"optional":false,"property":"sceneId","value":{"kind":"primitive","name":"string"},"wire":"scene_id"}],"kind":"record","preserveUnknown":false},"house/record/process_scene_result":{"fields":[{"optional":false,"property":"status","value":{"kind":"primitive","name":"string"},"wire":"status"}],"kind":"record","preserveUnknown":false}} as const);
const bindings = {"processScene":{"address":"house/binding/process_scene_http","body":{"codec":"json","contentType":"application/json","value":{"kind":"named","name":"house/record/process_scene_input"}},"method":"POST","path":"/api/house/process","responseLimitBytes":16777216,"responses":[{"body":{"codec":"json","path":[],"producedMediaTypes":["application/json"],"value":{"kind":"named","name":"house/record/process_scene_result"}},"kind":"result","name":"processed","role":"completion","status":200},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"invalid_request","problemCode":"transport.invalid_request","role":"failure","status":400},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"not_acceptable","problemCode":"transport.not_acceptable","role":"failure","status":406},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"payload_too_large","problemCode":"transport.payload_too_large","role":"failure","status":413},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"unsupported_media_type","problemCode":"transport.unsupported_media_type","role":"failure","status":415},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"rate_limited","problemCode":"admission.rate_limited","role":"failure","status":429},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"internal","problemCode":"system.internal","role":"failure","status":500,"throwOnMatch":true}]}} as const satisfies Record<string, Runtime.BindingCall>;
// Binding metadata for the generated testing.js helpers; the package index does not re-export it.
export { bindings, typeRegistry };

export interface PublicApiClientThrowing {
  readonly processScene: (input: Types.ProcessSceneInput, options?: Runtime.CallOptions) => Promise<Runtime.OutcomeValue<Types.ProcessSceneOutcome>>;
}

export class PublicApiClient {
  readonly #baseUrl: string;
  readonly #fetch: typeof globalThis.fetch;
  readonly #headers: Readonly<Record<string, string>>;
  readonly #authentication?: Runtime.AuthenticationOptions;
  readonly orThrow: PublicApiClientThrowing;
  readonly assistants: AssistantClients;
  readonly #transport: Runtime.InvokeTransport;
  constructor(options: PublicApiClientOptions) {
    if (!/^https?:\/\/[^/?#]+(?:\/[^?#]*)?$/.test(options.baseUrl)) throw new Runtime.ClientError("invalid_options", "", "baseUrl must be an absolute hierarchical HTTP URL without query or fragment");
    this.#baseUrl = options.baseUrl.replace(/\/$/, "");
    this.#fetch = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.#headers = Object.freeze({ ...(options.defaultHeaders ?? {}) });
    this.#authentication = options.authentication === undefined ? undefined : Object.freeze({ ...options.authentication });
    const assistantOptions: AssistantTransportOptions = { baseUrl: this.#baseUrl, fetch: this.#fetch, defaultHeaders: this.#headers, authentication: this.#authentication };
    this.assistants = createAssistantClients(assistantOptions);
    this.#transport = { baseUrl: this.#baseUrl, fetch: this.#fetch, headers: this.#headers, authentication: this.#authentication, onTrace: options.onTrace };
    this.orThrow = Runtime.createThrowingClient<PublicApiClient, PublicApiClientThrowing>(this, Object.keys(bindings));
  }
  async processScene(input: Types.ProcessSceneInput, options: Runtime.CallOptions = {}): Promise<Types.ProcessSceneOutcome> {
    return Runtime.invoke(this.#transport, bindings.processScene, input, options, typeRegistry) as Promise<Types.ProcessSceneOutcome>;
  }
}
