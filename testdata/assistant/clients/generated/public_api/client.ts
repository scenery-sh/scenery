// Code generated for the application. DO NOT EDIT.
import * as Runtime from "./runtime.js";
import type * as Types from "./types.js";

import { createAssistantClients, type AssistantClients, type AssistantTransportOptions } from "./assistant.js";

export interface PublicApiClientOptions { readonly baseUrl: Types.URLString; readonly fetch?: typeof globalThis.fetch; readonly defaultHeaders?: Readonly<Record<string, string>>; readonly authentication?: Runtime.AuthenticationOptions; readonly onTrace?: Runtime.ClientTraceObserver }

const typeRegistry: Runtime.TypeRegistry = /* @__PURE__ */ Runtime.freezeMetadata({} as const);

export interface PublicApiClientThrowing {
}

export class PublicApiClient {
  readonly #baseUrl: string;
  readonly #fetch: typeof globalThis.fetch;
  readonly #headers: Readonly<Record<string, string>>;
  readonly #authentication?: Runtime.AuthenticationOptions;
  readonly orThrow: PublicApiClientThrowing;
  readonly assistants: AssistantClients;
  constructor(options: PublicApiClientOptions) {
    if (!/^https?:\/\/[^/?#]+(?:\/[^?#]*)?$/.test(options.baseUrl)) throw new Runtime.ClientError("invalid_options", "", "baseUrl must be an absolute hierarchical HTTP URL without query or fragment");
    this.#baseUrl = options.baseUrl.replace(/\/$/, "");
    this.#fetch = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.#headers = Object.freeze({ ...(options.defaultHeaders ?? {}) });
    this.#authentication = options.authentication === undefined ? undefined : Object.freeze({ ...options.authentication });
    const assistantOptions: AssistantTransportOptions = { baseUrl: this.#baseUrl, fetch: this.#fetch, defaultHeaders: this.#headers, authentication: this.#authentication };
    this.assistants = createAssistantClients(assistantOptions);
    this.orThrow = Object.freeze({}) as PublicApiClientThrowing;
  }
}
