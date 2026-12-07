package generate

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

func clientVisibleEventNames(resources []Resource) []string {
	seen := map[string]bool{}
	var names []string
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
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func renderTSLiveClient(resources []Resource) string {
	events := clientVisibleEventNames(resources)
	eventUnion := "string"
	if len(events) > 0 {
		quoted := make([]string, len(events))
		for i, name := range events {
			quoted[i] = strconv.Quote(name)
		}
		eventUnion = strings.Join(quoted, " | ")
	}
	var b strings.Builder
	b.WriteString("// Code generated for the application. DO NOT EDIT.\n\n")
	fmt.Fprintf(&b, "export type ClientVisibleEventName = %s;\n\n", eventUnion)
	b.WriteString(`export type LiveFetch = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

export type LiveJobEvent = Readonly<{
  execution_id: string;
  service: string;
  tenant_id?: string;
  state: "queued" | "running" | "succeeded" | "failed" | "canceled" | string;
  stage?: string;
  progress: number;
  meta?: unknown;
}>;

export type LiveTenantEvent<Name extends string = ClientVisibleEventName> = Readonly<{
  event_id: string;
  event: Name;
}>;

export type LiveStreamBaseOptions = {
  baseUrl?: string;
  fetch?: LiveFetch;
  getToken?: () => Promise<string | null> | string | null;
  credentials?: RequestCredentials;
  maxRetries?: number;
  reconnectDelayMs?: number;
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
  if (!frame || (frame.event !== "event" && frame.event !== "message")) return null;
  try {
    const parsed = JSON.parse(frame.data) as Partial<{ event_id: string; event: string }>;
    if (!parsed || typeof parsed.event_id !== "string" || typeof parsed.event !== "string") {
      return null;
    }
    return { event_id: parsed.event_id, event: parsed.event as Name };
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
  const stop = () => {
    if (closed) return;
    closed = true;
    controller.abort();
  };
  const maxRetries = Math.max(0, options.maxRetries ?? 0);
  const baseDelayMs = Math.max(100, options.reconnectDelayMs ?? 1000);

  const run = async () => {
    let attempt = 0;
    while (!closed) {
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
          if (fatal || attempt >= maxRetries) {
            options.onError?.(err);
            return;
          }
          attempt += 1;
          const delay = Math.min(baseDelayMs * Math.pow(2, attempt - 1), 15000);
          if (!(await waitDelay(delay, controller.signal))) return;
          continue;
        }
        attempt = 0;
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
        if (attempt >= maxRetries) {
          options.onError?.(new Error("Live stream ended unexpectedly"));
          return;
        }
      } catch (error) {
        if (closed) return;
        if (attempt >= maxRetries) {
          options.onError?.(error);
          return;
        }
      }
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
  const url = liveUrl(options.baseUrl, "/_live/events");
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
