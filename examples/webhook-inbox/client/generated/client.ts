// Code generated for the application. DO NOT EDIT.
import * as Runtime from "./runtime.js";
import type * as Types from "./types.js";

export interface PublicApiClientOptions { readonly baseUrl: Types.URLString; readonly fetch?: typeof globalThis.fetch; readonly defaultHeaders?: Readonly<Record<string, string>>; readonly authentication?: Runtime.AuthenticationOptions; readonly onTrace?: Runtime.ClientTraceObserver }

const typeRegistry: Runtime.TypeRegistry = /* @__PURE__ */ Runtime.freezeMetadata({"inbox/record/event":{"fields":[{"constraints":{"max_length":"128","min_length":"1"},"optional":false,"property":"eventId","value":{"kind":"primitive","name":"string"},"wire":"event_id"},{"constraints":{"max_length":"4096"},"optional":false,"property":"payload","value":{"kind":"primitive","name":"string"},"wire":"payload"}],"kind":"record","preserveUnknown":false},"inbox/record/lookup":{"fields":[{"constraints":{"max_length":"128","min_length":"1"},"optional":false,"property":"eventId","value":{"kind":"primitive","name":"string"},"wire":"event_id"}],"kind":"record","preserveUnknown":false},"inbox/record/processed_event":{"fields":[{"optional":false,"property":"eventId","value":{"kind":"primitive","name":"string"},"wire":"event_id"},{"optional":false,"property":"payload","value":{"kind":"primitive","name":"string"},"wire":"payload"},{"optional":false,"property":"sha256","value":{"kind":"primitive","name":"string"},"wire":"sha256"}],"kind":"record","preserveUnknown":false}} as const);
const sharedResponses = {failure_400_invalidRequest:{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"invalid_request","problemCode":"transport.invalid_request","role":"failure","status":400},failure_406_notAcceptable:{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"not_acceptable","problemCode":"transport.not_acceptable","role":"failure","status":406},failure_429_rateLimited:{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"rate_limited","problemCode":"admission.rate_limited","role":"failure","status":429},failure_500_internal:{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"internal","problemCode":"system.internal","role":"failure","status":500,"throwOnMatch":true}} as const satisfies Record<string, Runtime.BindingResponseCase>;
const bindings = {"process":{"address":"inbox/binding/receive_http","body":{"codec":"json","contentType":"application/json","value":{"kind":"named","name":"inbox/record/event"}},"method":"POST","path":"/events","responseLimitBytes":16777216,"responses":[{"body":{"codec":"json","path":[],"producedMediaTypes":["application/json"],"value":{"kind":"primitive","name":"execution_receipt"}},"kind":"enqueue","name":"accepted","role":"completion","status":202},sharedResponses.failure_400_invalidRequest,sharedResponses.failure_406_notAcceptable,{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"payload_too_large","problemCode":"transport.payload_too_large","role":"failure","status":413},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"unsupported_media_type","problemCode":"transport.unsupported_media_type","role":"failure","status":415},sharedResponses.failure_429_rateLimited,sharedResponses.failure_500_internal,{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"rejected","problemCode":"dispatch.rejected","role":"failure","status":503}]},"status":{"address":"inbox/binding/status_http","method":"GET","path":"/events/{event_id}","pathParameters":[{"name":"event_id","property":"eventId","value":{"kind":"primitive","name":"string"}}],"responseLimitBytes":16777216,"responses":[{"body":{"codec":"json","path":[],"producedMediaTypes":["application/json"],"value":{"kind":"named","name":"inbox/record/processed_event"}},"kind":"result","name":"processed","role":"completion","status":200},sharedResponses.failure_400_invalidRequest,{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"unauthenticated","problemCode":"admission.unauthenticated","role":"failure","status":401},{"body":{"codec":"problem_json","path":[],"producedMediaTypes":["application/problem+json"],"value":{"kind":"primitive","name":"problem"}},"kind":"failure","name":"forbidden","problemCode":"admission.forbidden","role":"failure","status":403},{"body":{"codec":"json","path":[],"producedMediaTypes":["application/json"],"value":{"kind":"named","name":"inbox/record/lookup"}},"kind":"result","name":"missing","role":"completion","status":404},sharedResponses.failure_406_notAcceptable,sharedResponses.failure_429_rateLimited,sharedResponses.failure_500_internal]}} as const satisfies Record<string, Runtime.BindingCall>;
// Binding metadata for the generated testing.js helpers; the package index does not re-export it.
export { bindings, typeRegistry };

export interface PublicApiClientThrowing {
  readonly process: (input: Types.ProcessInput, options?: Runtime.CallOptions) => Promise<Runtime.OutcomeValue<Types.ProcessOutcome>>;
  readonly status: (input: Types.StatusInput, options?: Runtime.CallOptions) => Promise<Runtime.OutcomeValue<Types.StatusOutcome>>;
}

export class PublicApiClient {
  readonly #baseUrl: string;
  readonly #fetch: typeof globalThis.fetch;
  readonly #headers: Readonly<Record<string, string>>;
  readonly #authentication?: Runtime.AuthenticationOptions;
  readonly orThrow: PublicApiClientThrowing;
  readonly #transport: Runtime.InvokeTransport;
  constructor(options: PublicApiClientOptions) {
    if (!/^https?:\/\/[^/?#]+(?:\/[^?#]*)?$/.test(options.baseUrl)) throw new Runtime.ClientError("invalid_options", "", "baseUrl must be an absolute hierarchical HTTP URL without query or fragment");
    this.#baseUrl = options.baseUrl.replace(/\/$/, "");
    this.#fetch = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.#headers = Object.freeze({ ...(options.defaultHeaders ?? {}) });
    this.#authentication = options.authentication === undefined ? undefined : Object.freeze({ ...options.authentication });
    this.#transport = { baseUrl: this.#baseUrl, fetch: this.#fetch, headers: this.#headers, authentication: this.#authentication, onTrace: options.onTrace };
    this.orThrow = Runtime.createThrowingClient<PublicApiClient, PublicApiClientThrowing>(this, Object.keys(bindings));
  }
  async process(input: Types.ProcessInput, options: Runtime.CallOptions = {}): Promise<Types.ProcessOutcome> {
    return Runtime.invoke(this.#transport, bindings.process, input, options, typeRegistry) as Promise<Types.ProcessOutcome>;
  }
  async status(input: Types.StatusInput, options: Runtime.CallOptions = {}): Promise<Types.StatusOutcome> {
    return Runtime.invoke(this.#transport, bindings.status, input, options, typeRegistry) as Promise<Types.StatusOutcome>;
  }
}
