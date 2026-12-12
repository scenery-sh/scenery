package generate

func renderTSRuntimeInvoke() string {
	return `
let clientCallSequence = 0;

// The shared invocation path instruments every generated method and each fetch
// attempt. A failing observer cannot turn a successful application call into an error.
export async function invoke(
  transport: InvokeTransport,
  binding: BindingCall,
  input: unknown,
  options: CallOptions,
  registry: TypeRegistry,
): Promise<unknown> {
  const started = performance.now();
  const callId = String(++clientCallSequence);
  let attempt = 0;
  let traceId: string | undefined;
  const emit = (phase: ClientTraceEvent["phase"], extra: Partial<ClientTraceEvent> = {}): void => {
    try {
      const observation: unknown = transport.onTrace?.(Object.freeze({ callId, bindingAddress: binding.address, phase, elapsedMs: Math.max(0, performance.now() - started), attempt, ...(traceId ? { traceId } : {}), ...extra }));
      if (observation !== undefined) void Promise.resolve(observation).catch(() => {});
    } catch { /* Observation never changes the request outcome. */ }
  };
  emit("start");
  const fetch: InvokeTransport["fetch"] = async (url, init) => {
    attempt++;
    traceId = undefined;
    emit("attempt");
    try {
      const response = await transport.fetch(url, init);
      const received = response.headers.get("x-trace-id");
      if (received && /^[0-9a-f]{32}$/.test(received) && !/^0+$/.test(received)) traceId = received;
      emit("response", { status: response.status });
      return response;
    } catch (cause) {
      const errorCode = options.signal?.aborted
        ? "cancelled"
        : isTransportFetchError(cause)
          ? "network"
          : cause instanceof ClientError
            ? cause.code
            : "unknown";
      emit("attempt_error", { errorCode });
      throw cause;
    }
  };
  try {
    const result = await invokeRequest({ ...transport, fetch }, binding, input, options, registry);
    const kind = typeof result === "object" && result !== null && "kind" in result ? result.kind : undefined;
    emit("complete", { outcome: kind === "failure" || kind === "error" ? "failure" : "success" });
    return result;
  } catch (cause) {
    if (cause instanceof ClientError && traceId) cause.traceId = traceId;
    emit("complete", { outcome: options.signal?.aborted ? "cancelled" : "error", errorCode: cause instanceof ClientError ? cause.code : "unknown" });
    throw cause;
  }
}

async function invokeRequest(
  transport: InvokeTransport,
  binding: BindingCall,
  input: unknown,
  options: CallOptions,
  registry: TypeRegistry,
): Promise<unknown> {
  if (options.signal?.aborted) throw new ClientError("cancelled", binding.address, "request cancelled");
  if (options.keepalive !== undefined && typeof options.keepalive !== "boolean") throw new ClientError("invalid_options", binding.address, "keepalive must be a boolean");
  const path = buildBindingPath(binding, input, registry);
  const headers = mergeHeaders(transport.headers, options.headers, binding.address);
  const authorization = await resolveAuthorization(transport.authentication, binding.address, { forceRefresh: false, signal: options.signal });
/*__scenery_runtime_request_header_start__*/
  for (const mapping of binding.headers ?? []) {
    appendHeader(headers, mapping.name, bindingInputField(input, mapping.property), mapping.encoding, mapping.value, registry);
  }
/*__scenery_runtime_request_header_end__*/
/*__scenery_runtime_request_cookie_start__*/
  const cookies: string[] = [];
  for (const mapping of binding.cookies ?? []) {
    appendCookie(cookies, mapping.name, bindingInputField(input, mapping.property), mapping.value, registry);
  }
  if (cookies.length > 0) headers.set("cookie", cookies.join("; "));
/*__scenery_runtime_request_cookie_end__*/
  const body = encodeBindingBody(binding, input, headers, registry);
/*__scenery_runtime_sse_start__*/
  let streamAbort: AbortController | undefined;
  let onParentAbort: (() => void) | undefined;
  let fetchSignal = options.signal;
  if (binding.streamOut === true) {
    if (!headers.has("accept")) {
      const media = Array.from(new Set(binding.responses.flatMap((r) => r.body?.producedMediaTypes ?? [])));
      headers.set("accept", media.length > 0 ? media.join(", ") : "text/event-stream, application/problem+json");
    }
    streamAbort = new AbortController();
    fetchSignal = streamAbort.signal;
    if (options.signal !== undefined) {
      onParentAbort = () => streamAbort!.abort(options.signal!.reason);
      options.signal.addEventListener("abort", onParentAbort, { once: true });
    }
  }
  const cleanupStreamAbort = (): void => {
    if (onParentAbort !== undefined && options.signal !== undefined) {
      options.signal.removeEventListener("abort", onParentAbort);
      onParentAbort = undefined;
    }
  };
/*__scenery_runtime_sse_end__*/
  const sendRequest = async (authHeader: string | undefined): Promise<Response> => {
    const attemptHeaders = new Headers(headers);
    if (authHeader !== undefined) attemptHeaders.set("authorization", authHeader);
    else attemptHeaders.delete("authorization");
    let attemptBody = body;
    if (attemptBody instanceof ArrayBuffer) attemptBody = attemptBody.slice(0);
    else if (attemptBody instanceof Uint8Array) attemptBody = new Uint8Array(attemptBody);
    else if (attemptBody instanceof URLSearchParams) attemptBody = new URLSearchParams(attemptBody);
    const requestInit: RequestInit = {
      method: binding.method,
/*__scenery_runtime_sse_start__*/
      signal: fetchSignal,
/*__scenery_runtime_sse_end__*/
/*__scenery_runtime_no_sse_start__*/
      signal: options.signal,
/*__scenery_runtime_no_sse_end__*/
      headers: attemptHeaders,
      body: attemptBody,
      credentials: transport.authentication?.credentials,
      ...(options.keepalive === true ? { keepalive: true } : {}),
    };
/*__scenery_runtime_retry_start__*/
    if (transport.retry !== undefined && transport.retryRuntime !== undefined) {
      return fetchWithRetry(transport.fetch, transport.baseUrl + path, requestInit, options.signal, transport.retryRuntime, transport.retry);
    }
    return transport.fetch(transport.baseUrl + path, requestInit);
/*__scenery_runtime_retry_end__*/
/*__scenery_runtime_no_retry_start__*/
    return transport.fetch(transport.baseUrl + path, requestInit);
/*__scenery_runtime_no_retry_end__*/
  };
  let response: Response;
  try {
    response = await sendRequest(authorization);
  } catch (cause) {
/*__scenery_runtime_sse_start__*/
    cleanupStreamAbort();
/*__scenery_runtime_sse_end__*/
    if (options.signal?.aborted) throw new ClientError("cancelled", binding.address, "request failed", cause);
    if (!isTransportFetchError(cause)) throw cause;
    throw new ClientError("network", binding.address, "request failed", cause);
  }
  const canReplay401 = response.status === 401
    && typeof transport.authentication?.authorization === "function"
    && !(typeof ReadableStream !== "undefined" && body instanceof ReadableStream)
    && !options.signal?.aborted;
  if (canReplay401) {
    let refreshed: string | undefined;
    try {
      refreshed = await resolveAuthorization(transport.authentication, binding.address, { forceRefresh: true, signal: options.signal });
    } catch (cause) {
/*__scenery_runtime_sse_start__*/
      cleanupStreamAbort();
/*__scenery_runtime_sse_end__*/
      throw cause;
    }
    if (refreshed !== undefined && refreshed !== "" && refreshed !== authorization) {
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure on unauthorized response. */ }
      try {
        response = await sendRequest(refreshed);
      } catch (cause) {
/*__scenery_runtime_sse_start__*/
        cleanupStreamAbort();
/*__scenery_runtime_sse_end__*/
        if (options.signal?.aborted) throw new ClientError("cancelled", binding.address, "request failed", cause);
        if (!isTransportFetchError(cause)) throw cause;
        throw new ClientError("network", binding.address, "request failed", cause);
      }
    }
  }
/*__scenery_runtime_sse_start__*/
  let handedOff = false;
  try {
    const matched = await matchResponse(response, binding, registry, options.signal, () => {
      cleanupStreamAbort();
      streamAbort?.abort();
    });
    handedOff = typeof matched === "object" && matched !== null && "events" in matched;
    return matched;
  } finally {
    if (!handedOff) cleanupStreamAbort();
  }
/*__scenery_runtime_sse_end__*/
/*__scenery_runtime_no_sse_start__*/
  return matchResponse(response, binding, registry);
/*__scenery_runtime_no_sse_end__*/
}

export async function matchResponse(
  response: Response,
  binding: BindingCall,
  registry: TypeRegistry,
/*__scenery_runtime_sse_start__*/
  signal?: AbortSignal,
  onClose?: () => void,
/*__scenery_runtime_sse_end__*/
): Promise<unknown> {
  const cases = binding.responses.filter((candidate) => candidate.status === response.status);
  if (cases.length === 0) {
    if (response.status === 503) {
      throw new ClientError("unavailable", binding.address, "service is unavailable");
    }
    if (response.status === 504) {
      throw new ClientError("timeout", binding.address, "request deadline exceeded");
    }
    throw new ClientError("contract_violation", binding.address, §unexpected response ${response.status}§);
  }
/*__scenery_runtime_sse_start__*/
  for (const candidate of cases) {
    if (candidate.role === "completion" && candidate.body?.codec === "sse" && responseMatchesSSE(response, candidate.body.producedMediaTypes)) {
      return {
        kind: "result",
        name: candidate.name,
        events: decodeSSEStream(response, candidate.body.value, registry, binding.address, binding.responseLimitBytes, signal, onClose),
      };
    }
  }
/*__scenery_runtime_sse_end__*/
  // A single declared case for the status is unambiguous, so its decode error
  // (which carries the offending field path) is reported instead of a generic one.
  let violation: ClientError | undefined;
  for (const candidate of cases) {
    if (candidate.role !== "failure") continue;
    try {
      const payload = await decodeBindingResponse(response.clone(), candidate, binding, registry);
      if (candidate.problemCode === undefined || !isProblemCode(payload, candidate.problemCode)) continue;
      if (candidate.throwOnMatch) throw new ClientError("server", binding.address, §server returned ${candidate.problemCode}§);
      return { kind: "failure", name: candidate.name, problem: payload };
    } catch (cause) {
      if (!(cause instanceof ClientError) || cause.code !== "contract_violation") throw cause;
      violation = cause;
    }
  }
  const completionMatches: unknown[] = [];
  for (const candidate of cases) {
    if (candidate.role !== "completion") continue;
/*__scenery_runtime_sse_start__*/
    if (candidate.body?.codec === "sse") continue;
/*__scenery_runtime_sse_end__*/
    try {
      completionMatches.push(bindingCompletionOutcome(candidate, await decodeBindingResponse(response.clone(), candidate, binding, registry)));
    } catch (cause) {
      if (!(cause instanceof ClientError) || cause.code !== "contract_violation") throw cause;
      violation = cause;
    }
  }
  if (completionMatches.length === 1) return completionMatches[0];
  if (cases.length === 1 && violation !== undefined) throw violation;
  throw new ClientError("contract_violation", binding.address, "response body contradicts the contract");
}

function bindingInputField(input: unknown, property: string): unknown {
  if (!isObject(input) || Array.isArray(input)) return undefined;
  return input[property];
}

function buildBindingPath(binding: BindingCall, input: unknown, registry: TypeRegistry): string {
  let path = binding.path;
  for (const mapping of binding.pathParameters ?? []) {
    path = path.replace(§{${mapping.name}}§, encodeRFC3986(encodeHTTPValue(bindingInputField(input, mapping.property), mapping.value, registry)));
  }
  if (binding.pathTail !== undefined) {
    path = appendPathTail(path, bindingInputField(input, binding.pathTail.property), binding.pathTail.value, registry);
  }
/*__scenery_runtime_query_start__*/
  const query: string[] = [];
  for (const mapping of binding.query ?? []) {
    appendQuery(query, mapping.name, bindingInputField(input, mapping.property), mapping.encoding, mapping.value, registry);
  }
  if (query.length > 0) path += §?${query.join("&")}§;
/*__scenery_runtime_query_end__*/
  return path;
}

function encodeBindingBody(binding: BindingCall, input: unknown, headers: Headers, registry: TypeRegistry): BodyInit | undefined {
  const body = binding.body;
  if (body === undefined) return undefined;
  const value = bindingRequestValue(body, input);
/*__scenery_runtime_multipart_start__*/
  if (body.codec === "multipart") {
    if (body.multipart === undefined) throw new ClientError("invalid_options", binding.address, "multipart requires a declared part schema");
    const encoded = encodeMultipartRequestBody(value, body.multipart, registry);
    headers.set("content-type", encoded.contentType);
    return encoded.body;
  }
/*__scenery_runtime_multipart_end__*/
  if (body.contentType !== undefined && !headers.has("content-type")) headers.set("content-type", body.contentType);
  return encodeRequestBody(value, body.codec, body.value, registry);
}

// Fetch network/connection failures reject with TypeError (or plain Error in
// test stubs). Custom Error subclasses thrown by app-provided fetch wrappers
// (such as session-change fences or AbortError) propagate unwrapped.
function isTransportFetchError(cause: unknown): boolean {
  if (cause instanceof TypeError) return true;
  if (cause instanceof Error && cause.constructor === Error) return true;
  return !(cause instanceof Error);
}

function bindingRequestValue(body: BindingRequestBody, input: unknown): unknown {
  if (body.select !== undefined) {
    const record = isObject(input) && !Array.isArray(input) ? input : Object.create(null) as Record<string, unknown>;
    const selected: Record<string, unknown> = {};
    for (const property of body.select) selected[property] = record[property];
    return selected;
  }
  if (body.property !== undefined) return bindingInputField(input, body.property);
  return input;
}

async function decodeBindingResponse(
  response: Response,
  candidate: BindingResponseCase,
  binding: BindingCall,
  registry: TypeRegistry,
): Promise<unknown> {
  let payload: unknown = undefined;
  if (candidate.body === undefined) {
    await assertEmptyResponse(response, binding.address, binding.responseLimitBytes);
  } else {
    payload = mergeResponseValue(
      payload,
      candidate.body.path,
      await decodeResponseBody(
        response,
        candidate.body.codec,
        candidate.body.producedMediaTypes,
        candidate.body.value,
        registry,
        binding.address,
        binding.responseLimitBytes,
      ),
      binding.address,
    );
  }
/*__scenery_runtime_response_header_start__*/
  for (const header of candidate.headers ?? []) {
    payload = mergeResponseValue(
      payload,
      header.path,
      decodeResponseHeader(response, header.name, header.encoding, header.value, registry, binding.address),
      binding.address,
    );
  }
/*__scenery_runtime_response_header_end__*/
/*__scenery_runtime_response_cookie_start__*/
  for (const cookie of candidate.cookies ?? []) {
    payload = mergeResponseValue(
      payload,
      cookie.path,
      decodeResponseCookie(response, cookie.name, cookie.value, registry, binding.address),
      binding.address,
    );
  }
/*__scenery_runtime_response_cookie_end__*/
  return payload === undefined ? {} : payload;
}

function bindingCompletionOutcome(candidate: BindingResponseCase, payload: unknown): unknown {
  if (candidate.kind === "error") return { kind: "error", name: candidate.name, problem: payload };
  if (candidate.kind === "enqueue") return { kind: "enqueue", name: candidate.name, receipt: payload };
  if (candidate.kind === "failure") return { kind: "failure", name: candidate.name, problem: payload };
  return { kind: "result", name: candidate.name, value: payload };
}

export function createThrowingClient<T extends object, R>(client: T, methodNames: readonly string[]): R {
  const api: Record<string, (input: unknown, options?: CallOptions) => Promise<unknown>> = Object.create(null);
  const record = client as unknown as Record<string, (input: unknown, options?: CallOptions) => Promise<{ readonly kind: string; readonly name: string }>>;
  for (const name of methodNames) {
    api[name] = async (input: unknown, options?: CallOptions) => unwrap(await record[name].call(client, input, options));
  }
  return Object.freeze(api) as R;
}

`
}
