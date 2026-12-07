package generate

const tsSyncRuntimeTemplate = `export interface SyncQueryState<Name extends SyncOperationName> {
  readonly status: "idle" | "loading" | "success" | "error";
  readonly data: SyncOperationValue<Name> | undefined;
  readonly outcome: SyncOperationOutcome<Name> | undefined;
  readonly error: unknown;
  readonly isLoading: boolean;
  readonly isFetching: boolean;
  readonly isStale: boolean;
  readonly updatedAt: number | null;
}

export interface SyncJobState {
  readonly executionId: string | null;
  readonly status: "idle" | "connecting" | "queued" | "running" | "succeeded" | "failed" | "canceled" | "error";
  readonly event: LiveJobEvent | null;
  readonly stage: string | undefined;
  readonly progress: number;
  readonly meta: unknown;
  readonly isRunning: boolean;
  readonly isTerminal: boolean;
  readonly error: unknown;
}

export interface SyncCacheWriter {
  getQueryData<Name extends SyncOperationName>(operation: Name, input: SyncOperationInput<Name>): SyncOperationValue<Name> | undefined;
  setQueryData<Name extends SyncOperationName>(operation: Name, input: SyncOperationInput<Name>, data: SyncOperationValue<Name>): void;
  updateQueryData<Name extends SyncOperationName>(
    operation: Name,
    input: SyncOperationInput<Name>,
    updater: (current: SyncOperationValue<Name> | undefined) => SyncOperationValue<Name> | undefined,
  ): void;
  updateOperationQueries<Name extends SyncOperationName>(
    operation: Name,
    updater: (current: SyncOperationValue<Name>, input: SyncOperationInput<Name>) => SyncOperationValue<Name>,
  ): void;
}

export interface SyncMutateOptions<Name extends SyncOperationName> {
  readonly callOptions?: Runtime.CallOptions;
  readonly optimisticUpdate?: (cache: SyncCacheWriter) => void;
  readonly update?: (cache: SyncCacheWriter, value: SyncOperationValue<Name>, input: SyncOperationInput<Name>) => void;
  readonly invalidate?: readonly SyncOperationName[];
  readonly invalidateEntities?: readonly SyncEntityName[];
}

export interface SyncJobOptions {
  readonly onEvent?: (event: LiveJobEvent) => void;
  readonly onTerminal?: (event: LiveJobEvent) => void;
  readonly onError?: (error: unknown) => void;
  readonly invalidateOnComplete?: readonly SyncOperationName[];
  readonly invalidateEntitiesOnComplete?: readonly SyncEntityName[];
}

export interface SyncClientOptions {
  readonly live?: LiveStreamBaseOptions;
  readonly liveEnabled?: boolean;
  readonly liveEvents?: readonly ClientVisibleEventName[];
  readonly revalidateOnReconnect?: boolean;
  readonly revalidateOnFocus?: boolean;
  readonly staleTimeMs?: number;
  readonly onLiveError?: (error: unknown) => void;
}

export type SyncClientCreateOptions = __CLIENT_CLASS__Options & SyncClientOptions;

type InternalQueryState = {
  readonly status: "idle" | "loading" | "success" | "error";
  readonly data: unknown;
  readonly outcome: unknown;
  readonly error: unknown;
  readonly isLoading: boolean;
  readonly isFetching: boolean;
  readonly isStale: boolean;
  readonly updatedAt: number | null;
};

type QueryEntry = {
  readonly key: string;
  readonly operation: string;
  readonly input: unknown;
  state: InternalQueryState;
  readonly listeners: Set<() => void>;
  inFlight: Promise<unknown> | null;
  requestSeq: number;
  pendingRefetch: boolean;
};

type JobSubscriber = {
  readonly listener: () => void;
  readonly options: SyncJobOptions;
  terminalFired: boolean;
};

type JobEntry = {
  readonly executionId: string;
  state: SyncJobState;
  readonly subscribers: Set<JobSubscriber>;
  unsubscribe: (() => void) | null;
};

type CallableClient = Readonly<Record<string, (input: unknown, options?: Runtime.CallOptions) => Promise<unknown>>>;

const IDLE_JOB_STATE: SyncJobState = Object.freeze({
  executionId: null,
  status: "idle",
  event: null,
  stage: undefined,
  progress: 0,
  meta: undefined,
  isRunning: false,
  isTerminal: false,
  error: undefined,
});

function canonicalValue(value: unknown): unknown {
  if (value === null || typeof value === "string" || typeof value === "number" || typeof value === "boolean") {
    return value;
  }
  if (typeof value === "bigint") {
    return { $bi: value.toString() };
  }
  if (value instanceof Date) {
    return { $date: value.toISOString() };
  }
  if (value instanceof Uint8Array) {
    return { $bytes: Array.from(value) };
  }
  if (Array.isArray(value)) {
    return value.map((item) => (item === undefined ? null : canonicalValue(item)));
  }
  if (typeof value === "object") {
    const record = value as Record<string, unknown>;
    const keys = Object.keys(record).sort();
    const out: Record<string, unknown> = {};
    for (const k of keys) {
      if (record[k] !== undefined) {
        out[k] = canonicalValue(record[k]);
      }
    }
    return out;
  }
  return String(value);
}

export function syncQueryKey(operation: string, input: unknown): string {
  return operation + ":" + JSON.stringify(canonicalValue(input ?? {}));
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value) && !(value instanceof Uint8Array) && !(value instanceof Date);
}

function mapEventFields(payload: unknown, fieldMap?: Readonly<Record<string, string>>): unknown {
  if (!isPlainObject(payload)) return payload;
  if (!fieldMap) return { ...payload };
  const mapped: Record<string, unknown> = {};
  for (const [wire, value] of Object.entries(payload)) {
    const prop = fieldMap[wire] ?? wire;
    mapped[prop] = value;
  }
  return mapped;
}

function extractOutcomeValue(outcome: unknown): { ok: true; value: unknown } | { ok: false; error: unknown } {
  if (!isPlainObject(outcome) || typeof outcome.kind !== "string" || typeof outcome.name !== "string") {
    return { ok: false, error: new Error("Invalid operation outcome") };
  }
  if (outcome.kind === "result" && "value" in outcome) {
    return { ok: true, value: outcome.value };
  }
  if (outcome.kind === "enqueue" && "receipt" in outcome) {
    return { ok: true, value: outcome.receipt };
  }
  try {
    Runtime.unwrap(outcome as { readonly kind: string; readonly name: string });
  } catch (err) {
    return { ok: false, error: err };
  }
  return { ok: false, error: new Error(String(outcome.name)) };
}

function extractExecutionId(outcome: unknown): string | null {
  if (isPlainObject(outcome) && outcome.kind === "enqueue" && isPlainObject(outcome.receipt) && typeof outcome.receipt.executionId === "string") {
    return outcome.receipt.executionId;
  }
  return null;
}

function deriveLiveOptions(options: __CLIENT_CLASS__Options, overrides?: LiveStreamBaseOptions): LiveStreamBaseOptions {
  const auth = options.authentication?.authorization;
  const derivedGetToken = auth === undefined
    ? undefined
    : async (): Promise<string | null> => {
        const raw = typeof auth === "function" ? await auth() : auth;
        if (!raw) return null;
        return raw.startsWith("Bearer ") ? raw.slice("Bearer ".length) : raw;
      };
  return {
    baseUrl: options.baseUrl,
    ...(options.fetch ? { fetch: options.fetch } : {}),
    ...(options.authentication?.credentials ? { credentials: options.authentication.credentials } : {}),
    ...(derivedGetToken ? { getToken: derivedGetToken } : {}),
    ...overrides,
  };
}

function normalizeJobStatus(state: string): SyncJobState["status"] {
  if (state === "queued" || state === "running" || state === "succeeded" || state === "failed" || state === "canceled") {
    return state;
  }
  return "running";
}

export class __SYNC_CLASS__ {
  readonly client: __CLIENT_CLASS__;
  readonly #liveOptions: LiveStreamBaseOptions;
  readonly #liveEnabled: boolean;
  readonly #liveEvents: readonly ClientVisibleEventName[];
  readonly #revalidateOnReconnect: boolean;
  readonly #revalidateOnFocus: boolean;
  readonly #staleTimeMs: number;
  readonly #onLiveError?: (error: unknown) => void;

  readonly #queries = new Map<string, QueryEntry>();
  readonly #jobs = new Map<string, JobEntry>();
  readonly #eventListeners = new Map<string, Set<(event: LiveTenantEvent<ClientVisibleEventName>) => void>>();
  readonly #connectionListeners = new Set<() => void>();
  readonly #pendingInvalidations = new Set<string>();

  #liveConnectionState: LiveConnectionState = "idle";
  #stopLive: (() => void) | null = null;
  #invalidationScheduled = false;
  #disposed = false;
  #wasHidden = false;
  #detachBrowserListeners: (() => void) | null = null;

  constructor(client: __CLIENT_CLASS__, options: SyncClientOptions = {}) {
    this.client = client;
    this.#liveOptions = options.live ?? {};
    this.#liveEnabled = options.liveEnabled !== false;
    this.#liveEvents = options.liveEvents ?? syncMetadata.liveEvents;
    this.#revalidateOnReconnect = options.revalidateOnReconnect !== false;
    this.#revalidateOnFocus = options.revalidateOnFocus !== false;
    this.#staleTimeMs = Math.max(0, options.staleTimeMs ?? 0);
    this.#onLiveError = options.onLiveError;
    this.#attachBrowserListeners();
  }

  get connectionState(): LiveConnectionState {
    return this.#liveConnectionState;
  }

  queryKey<Name extends SyncOperationName>(operation: Name, input: SyncOperationInput<Name>): string {
    return syncQueryKey(operation, input);
  }

  connect(): void {
    if (this.#disposed || !this.#liveEnabled || this.#stopLive) return;
    if (this.#liveEvents.length === 0 && this.#eventListeners.size === 0) return;
    this.#startLiveStream();
  }

  reconnectLive(): void {
    if (this.#disposed || !this.#liveEnabled) return;
    this.#stopLive?.();
    this.#stopLive = null;
    this.#startLiveStream();
  }

  dispose(): void {
    if (this.#disposed) return;
    this.#disposed = true;
    this.#stopLive?.();
    this.#stopLive = null;
    this.#setConnectionState("closed");
    for (const job of this.#jobs.values()) {
      job.unsubscribe?.();
      job.unsubscribe = null;
    }
    this.#jobs.clear();
    this.#queries.clear();
    this.#eventListeners.clear();
    this.#connectionListeners.clear();
    this.#detachBrowserListeners?.();
    this.#detachBrowserListeners = null;
  }

  subscribeConnectionState(listener: () => void): () => void {
    this.#connectionListeners.add(listener);
    return () => {
      this.#connectionListeners.delete(listener);
    };
  }

  getQueryState<Name extends SyncOperationName>(operation: Name, input: SyncOperationInput<Name>): SyncQueryState<Name> {
    return this.#getOrCreateQuery(operation, input).state as SyncQueryState<Name>;
  }

  getQueryData<Name extends SyncOperationName>(operation: Name, input: SyncOperationInput<Name>): SyncOperationValue<Name> | undefined {
    const entry = this.#queries.get(syncQueryKey(operation, input));
    return entry?.state.data as SyncOperationValue<Name> | undefined;
  }

  setQueryData<Name extends SyncOperationName>(operation: Name, input: SyncOperationInput<Name>, data: SyncOperationValue<Name>): void {
    const entry = this.#getOrCreateQuery(operation, input);
    entry.requestSeq += 1;
    this.#setQueryState(entry, {
      ...entry.state,
      status: "success",
      data,
      error: undefined,
      isLoading: false,
      isFetching: false,
      isStale: false,
      updatedAt: Date.now(),
    });
  }

  updateQueryData<Name extends SyncOperationName>(
    operation: Name,
    input: SyncOperationInput<Name>,
    updater: (current: SyncOperationValue<Name> | undefined) => SyncOperationValue<Name> | undefined,
  ): void {
    const entry = this.#getOrCreateQuery(operation, input);
    const next = updater(entry.state.data as SyncOperationValue<Name> | undefined);
    if (next === undefined) return;
    this.setQueryData(operation, input, next);
  }

  updateOperationQueries<Name extends SyncOperationName>(
    operation: Name,
    updater: (current: SyncOperationValue<Name>, input: SyncOperationInput<Name>) => SyncOperationValue<Name>,
  ): void {
    for (const entry of this.#queries.values()) {
      if (entry.operation !== operation || entry.state.data === undefined) continue;
      const next = updater(entry.state.data as SyncOperationValue<Name>, entry.input as SyncOperationInput<Name>);
      if (next !== entry.state.data) {
        entry.requestSeq += 1;
        this.#setQueryState(entry, {
          ...entry.state,
          status: "success",
          data: next,
          error: undefined,
          isLoading: false,
          isStale: false,
          updatedAt: Date.now(),
        });
      }
    }
  }

  subscribeQuery<Name extends SyncOperationName>(
    operation: Name,
    input: SyncOperationInput<Name>,
    listener: () => void,
    options: { readonly fetchIfStale?: boolean } = {},
  ): () => void {
    const entry = this.#getOrCreateQuery(operation, input);
    entry.listeners.add(listener);
    this.#ensureLiveConnected();
    const shouldFetch =
      options.fetchIfStale !== false &&
      (entry.state.status === "idle" ||
        entry.state.isStale ||
        (entry.state.updatedAt !== null && this.#staleTimeMs > 0 && Date.now() - entry.state.updatedAt >= this.#staleTimeMs));
    if (shouldFetch && !entry.inFlight) {
      void this.fetchQuery(operation, input);
    }
    return () => {
      entry.listeners.delete(listener);
    };
  }

  async fetchQuery<Name extends SyncOperationName>(
    operation: Name,
    input: SyncOperationInput<Name>,
    callOptions?: Runtime.CallOptions,
  ): Promise<SyncOperationOutcome<Name>> {
    const entry = this.#getOrCreateQuery(operation, input);
    if (entry.inFlight && !callOptions?.signal) {
      return entry.inFlight as Promise<SyncOperationOutcome<Name>>;
    }
    const seq = ++entry.requestSeq;
    entry.pendingRefetch = false;
    this.#setQueryState(entry, {
      ...entry.state,
      status: entry.state.data === undefined ? "loading" : entry.state.status,
      isLoading: entry.state.data === undefined,
      isFetching: true,
    });

    const fn = (this.client as unknown as CallableClient)[operation];
    let promise: Promise<unknown> | null = null;
    promise = (async () => {
      try {
        const outcome = await fn.call(this.client, input, callOptions);
        if (seq !== entry.requestSeq || this.#disposed) {
          return outcome;
        }
        const extracted = extractOutcomeValue(outcome);
        if (extracted.ok) {
          this.#setQueryState(entry, {
            status: "success",
            data: extracted.value,
            outcome,
            error: undefined,
            isLoading: false,
            isFetching: false,
            isStale: false,
            updatedAt: Date.now(),
          });
        } else {
          this.#setQueryState(entry, {
            ...entry.state,
            status: "error",
            outcome,
            error: extracted.error,
            isLoading: false,
            isFetching: false,
          });
        }
        return outcome;
      } catch (error) {
        if (seq === entry.requestSeq && !this.#disposed) {
          this.#setQueryState(entry, {
            ...entry.state,
            status: "error",
            error,
            isLoading: false,
            isFetching: false,
          });
        }
        throw error;
      } finally {
        if (entry.inFlight === promise) {
          entry.inFlight = null;
        }
        if (entry.pendingRefetch && entry.listeners.size > 0 && !this.#disposed) {
          entry.pendingRefetch = false;
          void this.fetchQuery(operation, input);
        }
      }
    })();

    entry.inFlight = promise;
    return promise as Promise<SyncOperationOutcome<Name>>;
  }

  invalidateOperations(operations: readonly string[]): void {
    for (const op of operations) {
      this.#pendingInvalidations.add(op);
    }
    this.#scheduleInvalidationFlush();
  }

  invalidateEntities(entities: readonly string[]): void {
    for (const entity of entities) {
      const ops = syncMetadata.entityOperations[entity];
      if (!ops) continue;
      for (const op of ops) {
        this.#pendingInvalidations.add(op);
      }
    }
    this.#scheduleInvalidationFlush();
  }

  invalidateQuery<Name extends SyncOperationName>(operation: Name, input: SyncOperationInput<Name>): void {
    const entry = this.#queries.get(syncQueryKey(operation, input));
    if (!entry) return;
    this.#invalidateEntry(entry);
  }

  invalidateAll(): void {
    for (const entry of this.#queries.values()) {
      this.#invalidateEntry(entry);
    }
  }

  async mutate<Name extends SyncOperationName>(
    operation: Name,
    input: SyncOperationInput<Name>,
    options: SyncMutateOptions<Name> = {},
  ): Promise<SyncOperationOutcome<Name>> {
    const rollbacks = new Map<QueryEntry, InternalQueryState>();
    if (options.optimisticUpdate) {
      const capture = (entry: QueryEntry) => {
        if (!rollbacks.has(entry)) {
          rollbacks.set(entry, entry.state);
        }
      };
      const writer: SyncCacheWriter = {
        getQueryData: (op, inp) => this.getQueryData(op, inp),
        setQueryData: (op, inp, data) => {
          capture(this.#getOrCreateQuery(op, inp));
          this.setQueryData(op, inp, data);
        },
        updateQueryData: (op, inp, updater) => {
          capture(this.#getOrCreateQuery(op, inp));
          this.updateQueryData(op, inp, updater);
        },
        updateOperationQueries: (op, updater) => {
          for (const entry of this.#queries.values()) {
            if (entry.operation === op && entry.state.data !== undefined) {
              capture(entry);
            }
          }
          this.updateOperationQueries(op, updater);
        },
      };
      options.optimisticUpdate(writer);
    }

    const rollback = () => {
      for (const [entry, previous] of rollbacks.entries()) {
        entry.requestSeq += 1;
        this.#setQueryState(entry, previous);
      }
    };

    const fn = (this.client as unknown as CallableClient)[operation];
    let outcome: unknown;
    try {
      outcome = await fn.call(this.client, input, options.callOptions);
    } catch (error) {
      rollback();
      throw error;
    }

    const extracted = extractOutcomeValue(outcome);
    if (!extracted.ok) {
      rollback();
      return outcome as SyncOperationOutcome<Name>;
    }

    const rules = syncMetadata.mutationUpdates[operation];
    if (rules && rules.length > 0) {
      this.#applyUpdateRules(rules, extracted.value, input, false);
    }
    if (options.update) {
      options.update(this, extracted.value as SyncOperationValue<Name>, input);
    }

    const toInvalidate: string[] = [];
    const declared = syncMetadata.mutationInvalidates[operation];
    if (declared) toInvalidate.push(...declared);
    if (options.invalidate) toInvalidate.push(...options.invalidate);
    if (toInvalidate.length > 0) {
      this.invalidateOperations(toInvalidate);
    }
    if (options.invalidateEntities && options.invalidateEntities.length > 0) {
      this.invalidateEntities(options.invalidateEntities);
    }

    return outcome as SyncOperationOutcome<Name>;
  }

  onEvent<Name extends ClientVisibleEventName>(
    event: Name,
    handler: (event: LiveTenantEvent<Name>) => void,
  ): () => void {
    let set = this.#eventListeners.get(event);
    if (!set) {
      set = new Set();
      this.#eventListeners.set(event, set);
    }
    const wrapped = handler as (event: LiveTenantEvent<ClientVisibleEventName>) => void;
    set.add(wrapped);
    this.#ensureLiveConnected();
    return () => {
      set?.delete(wrapped);
    };
  }

  getJobState(executionId: string | null | undefined): SyncJobState {
    const id = executionId?.trim() ?? "";
    if (!id) return IDLE_JOB_STATE;
    return this.#jobs.get(id)?.state ?? IDLE_JOB_STATE;
  }

  subscribeJob(
    executionId: string | null | undefined,
    listener: () => void,
    options: SyncJobOptions = {},
  ): () => void {
    const id = executionId?.trim() ?? "";
    if (!id || this.#disposed) return () => {};
    let entry = this.#jobs.get(id);
    if (!entry) {
      entry = {
        executionId: id,
        state: Object.freeze({
          executionId: id,
          status: "connecting",
          event: null,
          stage: undefined,
          progress: 0,
          meta: undefined,
          isRunning: true,
          isTerminal: false,
          error: undefined,
        }),
        subscribers: new Set(),
        unsubscribe: null,
      };
      this.#jobs.set(id, entry);
    }
    const sub: JobSubscriber = { listener, options, terminalFired: false };
    entry.subscribers.add(sub);

    if (!entry.unsubscribe && !entry.state.isTerminal) {
      const target = entry;
      target.unsubscribe = subscribeLiveJob(id, {
        ...this.#liveOptions,
        maxRetries: this.#liveOptions.maxRetries ?? Number.POSITIVE_INFINITY,
        onEvent: (event) => {
          const terminal = isTerminalLiveJobState(event.state);
          this.#setJobState(target, {
            executionId: id,
            status: normalizeJobStatus(event.state),
            event,
            stage: event.stage,
            progress: event.progress,
            meta: event.meta,
            isRunning: !terminal,
            isTerminal: terminal,
            error: undefined,
          });
          for (const s of Array.from(target.subscribers)) {
            s.options.onEvent?.(event);
          }
        },
        onTerminal: (event) => {
          target.unsubscribe = null;
          for (const s of Array.from(target.subscribers)) {
            if (s.terminalFired) continue;
            s.terminalFired = true;
            if (event.state === "succeeded") {
              if (s.options.invalidateOnComplete && s.options.invalidateOnComplete.length > 0) {
                this.invalidateOperations(s.options.invalidateOnComplete);
              }
              if (s.options.invalidateEntitiesOnComplete && s.options.invalidateEntitiesOnComplete.length > 0) {
                this.invalidateEntities(s.options.invalidateEntitiesOnComplete);
              }
            }
            s.options.onTerminal?.(event);
          }
        },
        onError: (error) => {
          target.unsubscribe = null;
          this.#setJobState(target, {
            ...target.state,
            status: "error",
            isRunning: false,
            error,
          });
          for (const s of Array.from(target.subscribers)) {
            s.options.onError?.(error);
          }
        },
      });
    }

    return () => {
      entry?.subscribers.delete(sub);
      if (entry && entry.subscribers.size === 0 && !entry.state.isTerminal) {
        entry.unsubscribe?.();
        entry.unsubscribe = null;
      }
    };
  }

  #getOrCreateQuery(operation: string, input: unknown): QueryEntry {
    const key = syncQueryKey(operation, input);
    let entry = this.#queries.get(key);
    if (!entry) {
      entry = {
        key,
        operation,
        input,
        state: Object.freeze({
          status: "idle",
          data: undefined,
          outcome: undefined,
          error: undefined,
          isLoading: false,
          isFetching: false,
          isStale: false,
          updatedAt: null,
        }),
        listeners: new Set(),
        inFlight: null,
        requestSeq: 0,
        pendingRefetch: false,
      };
      this.#queries.set(key, entry);
    }
    return entry;
  }

  #setQueryState(entry: QueryEntry, next: InternalQueryState): void {
    entry.state = Object.freeze(next);
    for (const listener of Array.from(entry.listeners)) {
      listener();
    }
  }

  #setJobState(entry: JobEntry, next: SyncJobState): void {
    entry.state = Object.freeze(next);
    for (const sub of Array.from(entry.subscribers)) {
      sub.listener();
    }
  }

  #setConnectionState(next: LiveConnectionState): void {
    if (this.#liveConnectionState === next) return;
    this.#liveConnectionState = next;
    for (const listener of Array.from(this.#connectionListeners)) {
      listener();
    }
  }

  #ensureLiveConnected(): void {
    if (this.#disposed || !this.#liveEnabled || this.#stopLive) return;
    if (this.#liveEvents.length === 0 && this.#eventListeners.size === 0) return;
    this.#startLiveStream();
  }

  #startLiveStream(): void {
    if (this.#disposed || this.#stopLive) return;
    const eventsFilter = this.#liveEvents.length > 0 ? this.#liveEvents : undefined;
    this.#stopLive = subscribeLiveEvents({
      ...this.#liveOptions,
      maxRetries: this.#liveOptions.maxRetries ?? Number.POSITIVE_INFINITY,
      ...(eventsFilter ? { events: eventsFilter } : {}),
      onStateChange: (state) => {
        this.#setConnectionState(state);
        this.#liveOptions.onStateChange?.(state);
      },
      onOpen: () => {
        this.#liveOptions.onOpen?.();
      },
      onReconnect: () => {
        this.#liveOptions.onReconnect?.();
        if (this.#revalidateOnReconnect) {
          this.invalidateAll();
        }
      },
      onDisconnect: (err) => {
        this.#liveOptions.onDisconnect?.(err);
      },
      onError: (err) => {
        this.#stopLive = null;
        this.#onLiveError?.(err);
        this.#liveOptions.onError?.(err);
      },
      onEvent: (event) => {
        this.#handleLiveEvent(event);
      },
    });
  }

  #handleLiveEvent(event: LiveTenantEvent<ClientVisibleEventName>): void {
    const rules = syncMetadata.eventUpdates[event.event];
    if (rules && rules.length > 0 && event.payload !== undefined) {
      this.#applyUpdateRules(rules, event.payload, undefined, true);
    }
    const invalidates = syncMetadata.eventInvalidates[event.event];
    if (invalidates && invalidates.length > 0) {
      this.invalidateOperations(invalidates);
    }
    const listeners = this.#eventListeners.get(event.event);
    if (listeners) {
      for (const listener of Array.from(listeners)) {
        listener(event);
      }
    }
  }

  #scheduleInvalidationFlush(): void {
    if (this.#invalidationScheduled || this.#disposed) return;
    this.#invalidationScheduled = true;
    queueMicrotask(() => {
      this.#invalidationScheduled = false;
      if (this.#disposed || this.#pendingInvalidations.size === 0) return;
      const operations = new Set(this.#pendingInvalidations);
      this.#pendingInvalidations.clear();
      for (const entry of this.#queries.values()) {
        if (operations.has(entry.operation)) {
          this.#invalidateEntry(entry);
        }
      }
    });
  }

  #invalidateEntry(entry: QueryEntry): void {
    if (entry.inFlight) {
      entry.pendingRefetch = true;
      if (!entry.state.isStale) {
        this.#setQueryState(entry, { ...entry.state, isStale: true });
      }
      return;
    }
    if (!entry.state.isStale) {
      this.#setQueryState(entry, { ...entry.state, isStale: true });
    }
    if (entry.listeners.size > 0 && !this.#disposed) {
      void this.fetchQuery(entry.operation as SyncOperationName, entry.input as SyncOperationInput<SyncOperationName>);
    }
  }

  #applyUpdateRules(
    rules: readonly SyncCacheUpdateRule[],
    source: unknown,
    fallbackInput: unknown,
    isEvent: boolean,
  ): void {
    for (const rule of rules) {
      const keyVal = rule.sourceKey
        ? (isPlainObject(source) && source[rule.sourceKey] !== undefined
            ? source[rule.sourceKey]
            : isPlainObject(fallbackInput)
              ? fallbackInput[rule.sourceKey]
              : undefined)
        : undefined;
      const mapped = isEvent ? mapEventFields(source, rule.fieldMap) : source;

      for (const entry of this.#queries.values()) {
        if (entry.operation !== rule.target) continue;
        if (rule.mode === "replace" || rule.mode === "merge") {
          if (rule.targetKey) {
            if (keyVal === undefined || !isPlainObject(entry.input) || entry.input[rule.targetKey] !== keyVal) {
              continue;
            }
          }
          if (rule.mode === "replace") {
            if (mapped === undefined) continue;
            entry.requestSeq += 1;
            this.#setQueryState(entry, {
              ...entry.state,
              status: "success",
              data: mapped,
              error: undefined,
              isLoading: false,
              isStale: false,
              updatedAt: Date.now(),
            });
          } else if (isPlainObject(entry.state.data) && isPlainObject(mapped)) {
            entry.requestSeq += 1;
            this.#setQueryState(entry, {
              ...entry.state,
              status: "success",
              data: { ...entry.state.data, ...mapped },
              error: undefined,
              isLoading: false,
              isStale: false,
              updatedAt: Date.now(),
            });
          }
          continue;
        }

        if (!rule.targetKey || keyVal === undefined || entry.state.data === undefined) continue;
        const container: unknown = entry.state.data;
        const list: unknown = rule.listField
          ? (isPlainObject(container) ? container[rule.listField] : undefined)
          : container;
        if (!Array.isArray(list)) continue;

        let nextList: unknown[] | null = null;
        if (rule.mode === "remove_item") {
          const filtered = list.filter((item: unknown) => !(isPlainObject(item) && item[rule.targetKey!] === keyVal));
          if (filtered.length !== list.length) {
            nextList = filtered;
          }
        } else {
          const index = list.findIndex((item: unknown) => isPlainObject(item) && item[rule.targetKey!] === keyVal);
          if (index >= 0) {
            const existing: unknown = list[index];
            const patched = isPlainObject(existing) && isPlainObject(mapped) ? { ...existing, ...mapped } : mapped;
            nextList = [...list];
            nextList[index] = patched;
          } else if (rule.mode === "upsert_item" && mapped !== undefined) {
            nextList = [mapped, ...list];
          }
        }

        if (nextList !== null) {
          const nextData = rule.listField && isPlainObject(container)
            ? { ...container, [rule.listField]: nextList }
            : nextList;
          entry.requestSeq += 1;
          this.#setQueryState(entry, {
            ...entry.state,
            status: "success",
            data: nextData,
            error: undefined,
            isLoading: false,
            isStale: false,
            updatedAt: Date.now(),
          });
        }
      }
    }
  }

  #attachBrowserListeners(): void {
    if (typeof globalThis.addEventListener !== "function") return;
    const onOnline = () => {
      if (this.#disposed) return;
      if (this.#liveEnabled && !this.#stopLive) {
        this.connect();
      }
      if (this.#revalidateOnReconnect) {
        this.invalidateAll();
      }
    };
    globalThis.addEventListener("online", onOnline);
    const doc = (globalThis as unknown as { document?: { visibilityState?: string; addEventListener?: (t: string, cb: () => void) => void; removeEventListener?: (t: string, cb: () => void) => void } }).document;
    const onVisibility = () => {
      if (!doc) return;
      if (doc.visibilityState === "hidden") {
        this.#wasHidden = true;
      } else if (doc.visibilityState === "visible" && this.#wasHidden) {
        this.#wasHidden = false;
        if (this.#revalidateOnFocus && !this.#disposed) {
          this.invalidateAll();
        }
      }
    };
    doc?.addEventListener?.("visibilitychange", onVisibility);
    this.#detachBrowserListeners = () => {
      globalThis.removeEventListener?.("online", onOnline);
      doc?.removeEventListener?.("visibilitychange", onVisibility);
    };
  }
}

export function createSyncClient(options: SyncClientCreateOptions): __SYNC_CLASS__;
export function createSyncClient(client: __CLIENT_CLASS__, options?: SyncClientOptions): __SYNC_CLASS__;
export function createSyncClient(
  clientOrOptions: __CLIENT_CLASS__ | SyncClientCreateOptions,
  options?: SyncClientOptions,
): __SYNC_CLASS__ {
  if (clientOrOptions instanceof __CLIENT_CLASS__) {
    return new __SYNC_CLASS__(clientOrOptions, options);
  }
  const client = new __CLIENT_CLASS__(clientOrOptions);
  const live = deriveLiveOptions(clientOrOptions, clientOrOptions.live);
  return new __SYNC_CLASS__(client, { ...clientOrOptions, live });
}
`
