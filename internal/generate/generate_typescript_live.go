package generate

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type liveEventFieldSpec struct {
	WireName string
	TSType   string
	Optional bool
}

type liveEventSpec struct {
	Name   string
	Fields []liveEventFieldSpec
}

func clientVisibleEvents(resources []Resource) []liveEventSpec {
	byAddress := make(map[string]Resource, len(resources))
	for _, r := range resources {
		byAddress[r.Address] = r
	}
	seen := map[string]bool{}
	var out []liveEventSpec
	for _, r := range resources {
		if r.Kind != "scenery.event" {
			continue
		}
		visible, _ := r.Spec["client_visible"].(bool)
		if !visible {
			continue
		}
		name := strings.TrimSpace(stringValue(r.Spec["external_name"]))
		if name == "" {
			name = r.Address
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, liveEventSpec{
			Name:   name,
			Fields: clientVisibleEventFieldSpecs(byAddress, r),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func clientVisibleEventFieldSpecs(byAddress map[string]Resource, event Resource) []liveEventFieldSpec {
	rawFields, ok := event.Spec["client_visible_fields"].([]any)
	if !ok || len(rawFields) == 0 {
		return nil
	}
	payloadExpr := typeExpression(event.Spec["payload"])
	payloadAddr := resolveResourceRef(event, payloadExpr, "record")
	record, exists := byAddress[payloadAddr]
	if !exists || record.Kind != "scenery.record" {
		// Fall back to app-level shared record resolution when local module doesn't own it.
		if kind, name, ok := strings.Cut(strings.TrimSpace(payloadExpr), "."); ok && kind == "record" {
			record = byAddress["app/record/"+name]
		}
	}
	fieldsByName := map[string]map[string]any{}
	if record.Kind == "scenery.record" {
		for _, field := range namedChildren(record.Spec, "field") {
			fieldsByName[stringValue(field["name"])] = field
		}
	}
	seen := map[string]bool{}
	var out []liveEventFieldSpec
	for _, item := range rawFields {
		name := strings.TrimSpace(stringValue(item))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		field, found := fieldsByName[name]
		if !found {
			out = append(out, liveEventFieldSpec{WireName: name, TSType: "unknown", Optional: true})
			continue
		}
		wireName := strings.TrimSpace(stringValue(field["wire_name"]))
		if wireName == "" {
			wireName = name
		}
		tsTypeExpr, optional := tsLiveWireType(byAddress, record, typeExpression(field["type"]))
		out = append(out, liveEventFieldSpec{
			WireName: wireName,
			TSType:   tsTypeExpr,
			Optional: optional,
		})
	}
	return out
}

func tsLiveWireType(byAddress map[string]Resource, owner Resource, raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "optional(") && strings.HasSuffix(raw, ")") {
		inner, _ := tsLiveWireType(byAddress, owner, strings.TrimSuffix(strings.TrimPrefix(raw, "optional("), ")"))
		return inner, true
	}
	if strings.HasPrefix(raw, "nullable(") && strings.HasSuffix(raw, ")") {
		inner, opt := tsLiveWireType(byAddress, owner, strings.TrimSuffix(strings.TrimPrefix(raw, "nullable("), ")"))
		return inner + " | null", opt
	}
	if (strings.HasPrefix(raw, "list(") || strings.HasPrefix(raw, "set(")) && strings.HasSuffix(raw, ")") {
		open := strings.IndexByte(raw, '(')
		inner, _ := tsLiveWireType(byAddress, owner, raw[open+1:len(raw)-1])
		if strings.Contains(inner, " | ") {
			return "readonly (" + inner + ")[]", false
		}
		return "readonly " + inner + "[]", false
	}
	if strings.HasPrefix(raw, "map(") && strings.HasSuffix(raw, ")") {
		inner, _ := tsLiveWireType(byAddress, owner, strings.TrimSuffix(strings.TrimPrefix(raw, "map("), ")"))
		return "Readonly<Record<string, " + inner + ">>", false
	}
	switch raw {
	case "bool":
		return "boolean", false
	case "int", "int32", "int64", "uint32", "uint64", "size", "float32", "float64":
		return "number", false
	case "string", "uuid", "date", "datetime", "duration", "decimal", "url", "relative_path", "bytes":
		return "string", false
	}
	addr := resolveResourceRef(owner, raw, "")
	if target, ok := byAddress[addr]; ok && target.Kind == "scenery.enum" {
		values := namedChildren(target.Spec, "value")
		if len(values) > 0 {
			quoted := make([]string, 0, len(values))
			for _, v := range values {
				wire := strings.TrimSpace(stringValue(v["wire_value"]))
				if wire == "" {
					wire = stringValue(v["name"])
				}
				if wire != "" {
					quoted = append(quoted, strconv.Quote(wire))
				}
			}
			if len(quoted) > 0 {
				return strings.Join(quoted, " | "), false
			}
		}
		return "string", false
	}
	return "unknown", false
}

func renderTSLiveClient(resources []Resource) string {
	events := clientVisibleEvents(resources)
	eventUnion := "string"
	if len(events) > 0 {
		quoted := make([]string, len(events))
		for i, ev := range events {
			quoted[i] = strconv.Quote(ev.Name)
		}
		eventUnion = strings.Join(quoted, " | ")
	}
	var b strings.Builder
	b.WriteString("// Code generated for the application. DO NOT EDIT.\n\n")
	fmt.Fprintf(&b, "export type ClientVisibleEventName = %s;\n\n", eventUnion)

	hasPayloads := false
	for _, ev := range events {
		if len(ev.Fields) > 0 {
			hasPayloads = true
			break
		}
	}
	if hasPayloads {
		b.WriteString("export type ClientVisibleEventPayloads = {\n")
		for _, ev := range events {
			if len(ev.Fields) == 0 {
				continue
			}
			fmt.Fprintf(&b, "  readonly %s: Readonly<{\n", strconv.Quote(ev.Name))
			for _, field := range ev.Fields {
				opt := ""
				if field.Optional {
					opt = "?"
				}
				fmt.Fprintf(&b, "    readonly %s%s: %s;\n", strconv.Quote(field.WireName), opt, field.TSType)
			}
			b.WriteString("  }>;\n")
		}
		b.WriteString("};\n\n")
	} else {
		b.WriteString("export type ClientVisibleEventPayloads = Readonly<Record<never, never>>;\n\n")
	}

	b.WriteString(`export type LiveTenantEventPayload<Name extends string = ClientVisibleEventName> =
  Name extends keyof ClientVisibleEventPayloads
    ? ClientVisibleEventPayloads[Name]
    : Readonly<Record<string, unknown>>;

export type LiveFetch = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

export type LiveJobEvent = Readonly<{
  execution_id: string;
  service: string;
  tenant_id?: string;
  state: "queued" | "running" | "succeeded" | "failed" | "canceled" | string;
  stage?: string;
  progress: number;
  meta?: unknown;
}>;

export type LiveTenantEvent<Name extends string = ClientVisibleEventName> =
  Name extends string
    ? Readonly<{
        event_id: string;
        event: Name;
        payload?: LiveTenantEventPayload<Name>;
      }>
    : never;

export type LiveConnectionState = "idle" | "connecting" | "connected" | "reconnecting" | "closed";

export type LiveStreamBaseOptions = {
  baseUrl?: string;
  fetch?: LiveFetch;
  getToken?: () => Promise<string | null> | string | null;
  credentials?: RequestCredentials;
  maxRetries?: number;
  reconnectDelayMs?: number;
  onOpen?: () => void;
  onReconnect?: () => void;
  onDisconnect?: (error?: unknown) => void;
  onStateChange?: (state: LiveConnectionState) => void;
  onError?: (error: unknown) => void;
};

export type LiveJobSubscriptionOptions = LiveStreamBaseOptions & {
  onEvent?: (event: LiveJobEvent) => void;
  onTerminal?: (event: LiveJobEvent) => void;
};

export type LiveJobWaitOptions = LiveStreamBaseOptions & {
  timeoutMs?: number;
  signal?: AbortSignal;
  onEvent?: (event: LiveJobEvent) => void;
};

export type LiveEventsSubscriptionOptions<Name extends string = ClientVisibleEventName> = LiveStreamBaseOptions & {
  events?: readonly Name[];
  onEvent?: (event: LiveTenantEvent<Name>) => void;
};

export function isTerminalLiveJobState(state: string): boolean {
  return state === "succeeded" || state === "failed" || state === "canceled";
}

function liveUrl(baseUrl: string | undefined, path: string): string {
  const base = (baseUrl ?? "").replace(/\/+$/, "");
  return base ? base + path : path;
}

function parseSseFrame(rawFrame: string): { event: string; data: string } | null {
  let eventName = "message";
  const dataLines: string[] = [];
  for (const line of rawFrame.split(/\r?\n/)) {
    if (!line || line.startsWith(":")) continue;
    if (line.startsWith("event:")) {
      eventName = line.slice("event:".length).trim();
    } else if (line.startsWith("data:")) {
      dataLines.push(line.slice("data:".length).trimStart());
    }
  }
  if (dataLines.length === 0) return null;
  return { event: eventName, data: dataLines.join("\n") };
}

function parseLiveJobEvent(rawFrame: string): LiveJobEvent | null {
  const frame = parseSseFrame(rawFrame);
  if (!frame || (frame.event !== "progress" && frame.event !== "message")) return null;
  try {
    const parsed = JSON.parse(frame.data) as Partial<LiveJobEvent>;
    if (!parsed || typeof parsed.execution_id !== "string" || typeof parsed.state !== "string") {
      return null;
    }
    return {
      execution_id: parsed.execution_id,
      service: typeof parsed.service === "string" ? parsed.service : "",
      ...(typeof parsed.tenant_id === "string" ? { tenant_id: parsed.tenant_id } : {}),
      state: parsed.state,
      ...(typeof parsed.stage === "string" ? { stage: parsed.stage } : {}),
      progress: typeof parsed.progress === "number" ? parsed.progress : 0,
      ...(parsed.meta !== undefined ? { meta: parsed.meta } : {}),
    };
  } catch {
    return null;
  }
}

function parseLiveTenantEvent<Name extends string>(rawFrame: string): LiveTenantEvent<Name> | null {
  const frame = parseSseFrame(rawFrame);
  if (!frame) return null;
  try {
    const parsed = JSON.parse(frame.data) as Partial<{ event_id: string; event: string; payload?: unknown }>;
    if (!parsed || typeof parsed.event_id !== "string" || typeof parsed.event !== "string") {
      return null;
    }
    if (frame.event !== "event" && frame.event !== "message" && frame.event !== parsed.event) {
      return null;
    }
    const payload =
      parsed.payload && typeof parsed.payload === "object" && !Array.isArray(parsed.payload)
        ? (parsed.payload as LiveTenantEventPayload<Name>)
        : undefined;
    return {
      event_id: parsed.event_id,
      event: parsed.event as Name,
      ...(payload !== undefined ? { payload } : {}),
    } as LiveTenantEvent<Name>;
  } catch {
    return null;
  }
}

function waitDelay(ms: number, signal: AbortSignal): Promise<boolean> {
  return new Promise((resolve) => {
    if (signal.aborted) {
      resolve(false);
      return;
    }
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve(true);
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      resolve(false);
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

function openSseLoop(
  url: string,
  options: LiveStreamBaseOptions,
  handleFrame: (rawFrame: string) => boolean,
): () => void {
  const fetchImpl = options.fetch ?? (typeof globalThis.fetch === "function" ? globalThis.fetch.bind(globalThis) : undefined);
  if (!fetchImpl) return () => {};
  const controller = new AbortController();
  let closed = false;
  let state: LiveConnectionState = "idle";
  const setState = (next: LiveConnectionState) => {
    if (state === next) return;
    state = next;
    options.onStateChange?.(next);
  };
  const stop = () => {
    if (closed) return;
    closed = true;
    setState("closed");
    controller.abort();
  };
  const maxRetries = Math.max(0, options.maxRetries ?? 0);
  const baseDelayMs = Math.max(100, options.reconnectDelayMs ?? 1000);

  const run = async () => {
    let attempt = 0;
    let hasConnected = false;
    while (!closed) {
      setState(hasConnected ? "reconnecting" : "connecting");
      try {
        const headers: Record<string, string> = { Accept: "text/event-stream" };
        const token = options.getToken ? await options.getToken() : null;
        if (closed) return;
        if (token) headers.Authorization = "Bearer " + token;
        const response = await fetchImpl(url, {
          method: "GET",
          headers,
          credentials: options.credentials ?? "same-origin",
          signal: controller.signal,
        });
        if (closed) return;
        if (!response.ok || !response.body) {
          const fatal = response.status === 401 || response.status === 403 || response.status === 404;
          const err = new Error("Live stream failed with status " + String(response.status));
          options.onDisconnect?.(err);
          if (fatal || attempt >= maxRetries) {
            setState("closed");
            options.onError?.(err);
            return;
          }
          setState("reconnecting");
          attempt += 1;
          const delay = Math.min(baseDelayMs * Math.pow(2, attempt - 1), 15000);
          if (!(await waitDelay(delay, controller.signal))) return;
          continue;
        }
        attempt = 0;
        const reconnected = hasConnected;
        hasConnected = true;
        setState("connected");
        if (reconnected) {
          options.onReconnect?.();
        } else {
          options.onOpen?.();
        }
        const reader = response.body.getReader();
        const decoder = new TextDecoder();
        let buffer = "";
        while (!closed) {
          const { done, value } = await reader.read();
          if (done) break;
          buffer += decoder.decode(value, { stream: true });
          const parts = buffer.split(/\r?\n\r?\n/);
          buffer = parts.pop() ?? "";
          for (const part of parts) {
            if (handleFrame(part)) {
              stop();
              return;
            }
          }
        }
        if (closed) return;
        const endedErr = new Error("Live stream ended unexpectedly");
        options.onDisconnect?.(endedErr);
        if (attempt >= maxRetries) {
          setState("closed");
          options.onError?.(endedErr);
          return;
        }
      } catch (error) {
        if (closed) return;
        options.onDisconnect?.(error);
        if (attempt >= maxRetries) {
          setState("closed");
          options.onError?.(error);
          return;
        }
      }
      setState("reconnecting");
      attempt += 1;
      const delay = Math.min(baseDelayMs * Math.pow(2, attempt - 1), 15000);
      if (!(await waitDelay(delay, controller.signal))) return;
    }
  };
  void run();
  return stop;
}

export function subscribeLiveJob(executionId: string, options: LiveJobSubscriptionOptions = {}): () => void {
  const id = executionId.trim();
  if (!id) return () => {};
  const url = liveUrl(options.baseUrl, "/_live/jobs/" + encodeURIComponent(id));
  return openSseLoop(url, options, (rawFrame) => {
    const event = parseLiveJobEvent(rawFrame);
    if (!event) return false;
    options.onEvent?.(event);
    if (isTerminalLiveJobState(event.state)) {
      options.onTerminal?.(event);
      return true;
    }
    return false;
  });
}

export function waitForLiveJob(executionId: string, options: LiveJobWaitOptions = {}): Promise<LiveJobEvent | null> {
  return new Promise((resolve) => {
    if (!executionId.trim() || options.signal?.aborted) {
      resolve(null);
      return;
    }
    let settled = false;
    let timer: ReturnType<typeof setTimeout> | null = null;
    const finish = (value: LiveJobEvent | null) => {
      if (settled) return;
      settled = true;
      if (timer) clearTimeout(timer);
      options.signal?.removeEventListener("abort", onAbort);
      unsubscribe();
      resolve(value);
    };
    const onAbort = () => finish(null);
    options.signal?.addEventListener("abort", onAbort, { once: true });
    if (options.timeoutMs && options.timeoutMs > 0) {
      timer = setTimeout(() => finish(null), options.timeoutMs);
    }
    const unsubscribe = subscribeLiveJob(executionId, {
      ...options,
      onTerminal: (event) => finish(event),
      onError: (err) => {
        options.onError?.(err);
        finish(null);
      },
    });
  });
}

export function subscribeLiveEvents<Name extends string = ClientVisibleEventName>(
  options: LiveEventsSubscriptionOptions<Name> = {},
): () => void {
  const filter = options.events && options.events.length > 0 ? new Set<string>(options.events) : null;
  const query = options.events && options.events.length > 0
    ? "?events=" + encodeURIComponent(options.events.join(","))
    : "";
  const url = liveUrl(options.baseUrl, "/_live/events" + query);
  return openSseLoop(url, { maxRetries: 5, ...options }, (rawFrame) => {
    const event = parseLiveTenantEvent<Name>(rawFrame);
    if (!event) return false;
    if (filter && !filter.has(event.event)) return false;
    options.onEvent?.(event);
    return false;
  });
}
`)
	return b.String()
}
