package generate

const tsSyncReactHooksTemplate = `export interface SyncReactRuntime<E = unknown> {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  readonly createContext: <T>(defaultValue: T) => any;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  readonly useContext: (context: any) => any;
  readonly useSyncExternalStore: <T>(
    subscribe: (onStoreChange: () => void) => () => void,
    getSnapshot: () => T,
    getServerSnapshot?: () => T,
  ) => T;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  readonly useCallback: <T extends (...args: any[]) => any>(callback: T, deps: readonly unknown[]) => T;
  readonly useEffect: (effect: () => void | (() => void), deps?: readonly unknown[]) => void;
  readonly useState: <T>(initialState: T | (() => T)) => [T, (next: T | ((prev: T) => T)) => void];
  readonly useRef: <T>(initialValue: T) => { current: T };
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  readonly createElement: (type: any, props: any, ...children: any[]) => E;
}

export interface UseQueryOptions {
  readonly client?: __SYNC_CLASS__;
  readonly enabled?: boolean;
}

export interface UseQueryResult<Name extends SyncOperationName> extends SyncQueryState<Name> {
  readonly refetch: () => Promise<SyncOperationOutcome<Name> | undefined>;
  readonly invalidate: () => void;
}

export interface UseMutationOptions<Name extends SyncOperationName> {
  readonly client?: __SYNC_CLASS__;
  readonly optimisticUpdate?: SyncMutateOptions<Name>["optimisticUpdate"];
  readonly update?: SyncMutateOptions<Name>["update"];
  readonly invalidate?: readonly SyncOperationName[];
  readonly invalidateEntities?: readonly SyncEntityName[];
  readonly onSuccess?: (value: SyncOperationValue<Name>, outcome: SyncOperationOutcome<Name>, input: SyncOperationInput<Name>) => void;
  readonly onError?: (error: unknown, input: SyncOperationInput<Name>) => void;
}

export interface UseMutationResult<Name extends SyncOperationName> {
  readonly mutate: (input: SyncOperationInput<Name>, callOptions?: SyncMutateOptions<Name>) => Promise<SyncOperationOutcome<Name>>;
  readonly mutateAsync: (input: SyncOperationInput<Name>, callOptions?: SyncMutateOptions<Name>) => Promise<SyncOperationValue<Name>>;
  readonly reset: () => void;
  readonly status: "idle" | "pending" | "success" | "error";
  readonly isPending: boolean;
  readonly data: SyncOperationValue<Name> | undefined;
  readonly outcome: SyncOperationOutcome<Name> | undefined;
  readonly error: unknown;
  readonly executionId: string | null;
}

export interface UseDurableJobOptions extends SyncJobOptions {
  readonly client?: __SYNC_CLASS__;
  readonly enabled?: boolean;
}

const SKIPPED_QUERY_STATE: InternalQueryState = Object.freeze({
  status: "idle",
  data: undefined,
  outcome: undefined,
  error: undefined,
  isLoading: false,
  isFetching: false,
  isStale: false,
  updatedAt: null,
});

export function createReactHooks<E>(react: SyncReactRuntime<E>) {
  const SyncContext = react.createContext<__SYNC_CLASS__ | null>(null);

  function SyncProvider(props: { readonly client: __SYNC_CLASS__; readonly children?: unknown }): E {
    return react.createElement(SyncContext.Provider, { value: props.client }, props.children);
  }

  function useSyncClient(override?: __SYNC_CLASS__): __SYNC_CLASS__ {
    const fromContext = react.useContext(SyncContext) as __SYNC_CLASS__ | null;
    const resolved = override ?? fromContext;
    if (!resolved) {
      throw new Error("useSyncClient must be used inside SyncProvider or passed an explicit client option");
    }
    return resolved;
  }

  function useQuery<Name extends SyncOperationName>(
    operation: Name,
    input: SyncOperationInput<Name> | "skip",
    options: UseQueryOptions = {},
  ): UseQueryResult<Name> {
    const sync = useSyncClient(options.client);
    const enabled = options.enabled !== false && input !== "skip";
    const key = enabled ? sync.queryKey(operation, input as SyncOperationInput<Name>) : "";
    const inputRef = react.useRef(input);
    inputRef.current = input;

    const subscribe = react.useCallback(
      (onStoreChange: () => void) => {
        if (!enabled) return () => {};
        return sync.subscribeQuery(operation, inputRef.current as SyncOperationInput<Name>, onStoreChange);
      },
      [sync, operation, key, enabled],
    );
    const getSnapshot = react.useCallback((): SyncQueryState<Name> => {
      if (!enabled) return SKIPPED_QUERY_STATE as SyncQueryState<Name>;
      return sync.getQueryState(operation, inputRef.current as SyncOperationInput<Name>);
    }, [sync, operation, key, enabled]);

    const state = react.useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
    const refetch = react.useCallback(() => {
      if (!enabled) return Promise.resolve(undefined);
      return sync.fetchQuery(operation, inputRef.current as SyncOperationInput<Name>);
    }, [sync, operation, key, enabled]);
    const invalidate = react.useCallback(() => {
      if (!enabled) return;
      sync.invalidateQuery(operation, inputRef.current as SyncOperationInput<Name>);
    }, [sync, operation, key, enabled]);
    return { ...state, refetch, invalidate };
  }

  function useMutation<Name extends SyncOperationName>(
    operation: Name,
    options: UseMutationOptions<Name> = {},
  ): UseMutationResult<Name> {
    const sync = useSyncClient(options.client);
    const optionsRef = react.useRef(options);
    optionsRef.current = options;

    type LocalState = {
      readonly status: "idle" | "pending" | "success" | "error";
      readonly data: SyncOperationValue<Name> | undefined;
      readonly outcome: SyncOperationOutcome<Name> | undefined;
      readonly error: unknown;
      readonly executionId: string | null;
    };

    const [state, setState] = react.useState<LocalState>({
      status: "idle",
      data: undefined,
      outcome: undefined,
      error: undefined,
      executionId: null,
    });

    const reset = () => {
      setState({ status: "idle", data: undefined, outcome: undefined, error: undefined, executionId: null });
    };

    const mutate = async (
      input: SyncOperationInput<Name>,
      callOptions?: SyncMutateOptions<Name>,
    ): Promise<SyncOperationOutcome<Name>> => {
      const opts = optionsRef.current;
      setState((prev) => ({ ...prev, status: "pending", error: undefined }));
      try {
        const merged: SyncMutateOptions<Name> = {
          optimisticUpdate: callOptions?.optimisticUpdate ?? opts.optimisticUpdate,
          update: callOptions?.update ?? opts.update,
          invalidate: [...(opts.invalidate ?? []), ...(callOptions?.invalidate ?? [])],
          invalidateEntities: [...(opts.invalidateEntities ?? []), ...(callOptions?.invalidateEntities ?? [])],
          callOptions: callOptions?.callOptions,
        };
        const outcome = await sync.mutate(operation, input, merged);
        const extracted = extractOutcomeValue(outcome);
        const executionId = extractExecutionId(outcome);
        if (extracted.ok) {
          const value = extracted.value as SyncOperationValue<Name>;
          setState({ status: "success", data: value, outcome, error: undefined, executionId });
          opts.onSuccess?.(value, outcome, input);
        } else {
          setState({ status: "error", data: undefined, outcome, error: extracted.error, executionId: null });
          opts.onError?.(extracted.error, input);
        }
        return outcome;
      } catch (error) {
        setState({ status: "error", data: undefined, outcome: undefined, error, executionId: null });
        opts.onError?.(error, input);
        throw error;
      }
    };

    const mutateAsync = async (
      input: SyncOperationInput<Name>,
      callOptions?: SyncMutateOptions<Name>,
    ): Promise<SyncOperationValue<Name>> => {
      const outcome = await mutate(input, callOptions);
      return Runtime.unwrap(outcome as { readonly kind: string; readonly name: string }) as SyncOperationValue<Name>;
    };

    return {
      mutate,
      mutateAsync,
      reset,
      status: state.status,
      isPending: state.status === "pending",
      data: state.data,
      outcome: state.outcome,
      error: state.error,
      executionId: state.executionId,
    };
  }

  function useDurableJob(
    executionId: string | null | undefined,
    options: UseDurableJobOptions = {},
  ): SyncJobState {
    const sync = useSyncClient(options.client);
    const enabled = options.enabled !== false && Boolean(executionId && executionId.trim());
    const id = enabled ? executionId!.trim() : null;
    const optionsRef = react.useRef(options);
    optionsRef.current = options;

    const subscribe = react.useCallback(
      (onStoreChange: () => void) => {
        if (!id) return () => {};
        return sync.subscribeJob(id, onStoreChange, {
          onEvent: (ev) => optionsRef.current.onEvent?.(ev),
          onTerminal: (ev) => optionsRef.current.onTerminal?.(ev),
          onError: (err) => optionsRef.current.onError?.(err),
          invalidateOnComplete: optionsRef.current.invalidateOnComplete,
          invalidateEntitiesOnComplete: optionsRef.current.invalidateEntitiesOnComplete,
        });
      },
      [sync, id],
    );
    const getSnapshot = react.useCallback((): SyncJobState => {
      if (!id) return IDLE_JOB_STATE;
      return sync.getJobState(id);
    }, [sync, id]);
    return react.useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  }

  function useLiveEvent<Name extends ClientVisibleEventName>(
    event: Name,
    handler: (event: LiveTenantEvent<Name>) => void,
    options: { readonly client?: __SYNC_CLASS__; readonly enabled?: boolean } = {},
  ): void {
    const sync = useSyncClient(options.client);
    const enabled = options.enabled !== false;
    const handlerRef = react.useRef(handler);
    handlerRef.current = handler;

    react.useEffect(() => {
      if (!enabled) return;
      return sync.onEvent(event, (ev) => handlerRef.current(ev));
    }, [sync, event, enabled]);
  }

  function useLiveConnectionState(options: { readonly client?: __SYNC_CLASS__ } = {}): LiveConnectionState {
    const sync = useSyncClient(options.client);
    const subscribe = react.useCallback((listener: () => void) => sync.subscribeConnectionState(listener), [sync]);
    const getSnapshot = react.useCallback(() => sync.connectionState, [sync]);
    return react.useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  }

  return {
    SyncProvider,
    useSyncClient,
    useQuery,
    useMutation,
    useDurableJob,
    useLiveEvent,
    useLiveConnectionState,
  };
}
`
