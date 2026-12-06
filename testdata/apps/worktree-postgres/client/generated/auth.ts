// Code generated for the application. DO NOT EDIT.
import type { AuthorizationProvider, AuthorizationRequestOptions } from "./runtime.js";

export type BrowserAuthPayload = Readonly<Record<string, unknown>>;

export interface BrowserAuthPrincipal {
  readonly userId: string;
  readonly tenantId: string;
  readonly email?: string;
}

export type BrowserAuthPauseReason = "expired" | "changed" | "signed-out";

export interface BrowserAuthChangeEvent {
  readonly previous: BrowserAuthPrincipal;
  readonly current: BrowserAuthPrincipal | null;
  readonly reason: BrowserAuthPauseReason;
  readonly payload: BrowserAuthPayload | null;
}

export interface BrowserAuthChannel {
  post(message: unknown): void;
  listen(receive: (message: unknown) => void): () => void;
}

export type BrowserAuthLock = <T>(run: () => Promise<T>) => Promise<T>;

export type BrowserFetch = (
  input: RequestInfo | URL,
  init?: RequestInit,
) => Promise<Response>;

export interface BrowserAuthOptions {
  /** Base URL prefix for auth endpoints (e.g. "/api" or "https://app.example"). Defaults to "". */
  readonly baseUrl?: string;
  /** Standard cookie refresh endpoint path. Defaults to "/auth/refresh". */
  readonly refreshPath?: string;
  /** Tab-isolated operator refresh endpoint path. Defaults to "/auth/operator/refresh". */
  readonly operatorRefreshPath?: string;
  /** Underlying fetch implementation. Defaults to globalThis.fetch. */
  readonly fetch?: BrowserFetch;
  /** Cross-tab refresh lock. Defaults to navigator.locks when available. */
  readonly lock?: BrowserAuthLock;
  /** Lock name when using navigator.locks. Defaults to "app.auth.refresh". */
  readonly lockName?: string;
  /** Cross-tab token broadcast channel. Defaults to BroadcastChannel when available; null disables cross-tab sync. */
  readonly channel?: BrowserAuthChannel | null;
  /** BroadcastChannel name when using the browser default. Defaults to "app.auth.session". */
  readonly channelName?: string;
  /** Refresh this many milliseconds before token expiry. Defaults to 60_000. */
  readonly expiryMarginMs?: number;
  /** Wall clock in milliseconds. Defaults to Date.now. */
  readonly now?: () => number;
  /** Optional fallback after a denied refresh (e.g. local dev sign-in). */
  readonly bootstrap?: () => Promise<BrowserAuthPayload | null>;
  /** Custom token extractor. Defaults to reading payload.token or payload.access_token. */
  readonly extractToken?: (payload: BrowserAuthPayload) => string;
  /** Custom token lifetime extractor in milliseconds. Defaults to JWT exp/iat or payload.expires_in. */
  readonly extractLifetimeMs?: (payload: BrowserAuthPayload, token: string, now: number) => number | null;
  /** Custom principal extractor. Defaults to reading user.id/user_id, current_tenant_id/tenant_id, and user.email/email. */
  readonly extractPrincipal?: (payload: BrowserAuthPayload) => BrowserAuthPrincipal | null;
  /** Invoked whenever the active session payload changes in this tab. */
  readonly onSessionChange?: (payload: BrowserAuthPayload | null) => void;
  /** Invoked when a bound principal's session expires or changes to another user or organization. */
  readonly onPrincipalChange?: (event: BrowserAuthChangeEvent) => void;
}

export interface BrowserAuthSession {
  /** Single-flight, cross-tab coordinated session refresh and cache lookup. */
  getSession(options?: AuthorizationRequestOptions): Promise<BrowserAuthPayload | null>;
  /** Convenience helper returning the raw bearer token without the "Bearer " prefix. */
  getAccessToken(options?: AuthorizationRequestOptions): Promise<string | undefined>;
  /** AuthorizationProvider compatible with generated API clients (including automatic 401 forceRefresh). */
  readonly authorization: AuthorizationProvider;
  /** Wraps any fetch implementation with bearer authorization and single-retry 401 replay. */
  fetch(transport?: BrowserFetch): BrowserFetch;
  /** Forgets a rejected access token so the next call refreshes. */
  discard(token?: string): void;
  /** Installs a fresh session payload directly (e.g. after sign-in or organization switch) and shares non-elevated tokens with sibling tabs. */
  setSession(payload: BrowserAuthPayload): void;
  /** Installs a tab-isolated operator or impersonation session strictly in tab memory (never broadcast to sibling tabs). */
  setOperatorSession(payload: BrowserAuthPayload, refreshToken?: string): void;
  /** Drops the tab-isolated operator session and returns to the standard session. */
  clearOperatorSession(): void;
  /** The active tab-isolated operator refresh token, or empty string when not in operator mode. */
  readonly operatorRefreshToken: string;
  /** Binds this page to a principal so subsequent refreshes or broadcasts invoke onPrincipalChange on expiry or account switch. */
  bindPrincipal(principal: BrowserAuthPrincipal): void;
  /** The currently bound principal, or null if none is bound. */
  readonly principal: BrowserAuthPrincipal | null;
  /** Subscribes to refreshed or cleared session payloads in this tab. */
  subscribe(listener: (payload: BrowserAuthPayload | null) => void): () => void;
  /** Releases cross-tab channel listeners. */
  close(): void;
}

export interface ReauthorizingFetchOptions {
  readonly getToken: (forceRefresh?: boolean, signal?: AbortSignal) => Promise<string | undefined>;
  readonly discard?: (token: string) => void;
  readonly fetch?: BrowserFetch;
  readonly credentials?: RequestCredentials;
}

interface SharedAuthMessage {
  readonly kind: "auth.session";
  readonly token: string;
  readonly payload: BrowserAuthPayload;
  readonly reusableUntil: number;
}

interface OperatorSessionState {
  readonly token: string;
  readonly refreshToken: string;
  readonly payload: BrowserAuthPayload;
  readonly reusableUntil: number;
}

const DEFAULT_EXPIRY_MARGIN_MS = 60_000;

/**
 * Extracts a JWT access token's lifetime in milliseconds using (exp - iat) when
 * both claims are present (immune to client clock skew), or (exp - now) otherwise.
 */
export function extractJwtLifetimeMs(token: string, now = Date.now()): number | null {
  const parts = token.split(".");
  if (parts.length < 2 || !parts[1]) return null;
  try {
    const base64 = parts[1].replace(/-/g, "+").replace(/_/g, "/");
    const padded = base64.padEnd(Math.ceil(base64.length / 4) * 4, "=");
    const claims: unknown = JSON.parse(atob(padded));
    if (typeof claims !== "object" || claims === null) return null;
    const exp = (claims as { exp?: unknown }).exp;
    const iat = (claims as { iat?: unknown }).iat;
    if (typeof exp !== "number" || !Number.isFinite(exp)) return null;
    if (typeof iat === "number" && Number.isFinite(iat) && exp > iat) {
      return (exp - iat) * 1000;
    }
    const remaining = exp * 1000 - now;
    return remaining > 0 ? remaining : null;
  } catch {
    return null;
  }
}

/**
 * Wraps fetch with bearer authorization and one automatic 401 refresh + replay
 * for requests whose body can be sent twice.
 */
export function createReauthorizingFetch(options: ReauthorizingFetchOptions): BrowserFetch {
  const transport: BrowserFetch = options.fetch ?? ((input, init) => globalThis.fetch(input, init));
  return async (input, init) => {
    const signal = init?.signal ?? undefined;
    const existingAuth = new Headers(init?.headers).get("authorization");
    let token: string | undefined;
    const headers = new Headers(init?.headers);
    if (!existingAuth) {
      token = await options.getToken(false, signal);
      if (token) headers.set("authorization", `Bearer ${token}`);
    } else if (/^bearer\s+/i.test(existingAuth)) {
      token = existingAuth.replace(/^bearer\s+/i, "").trim();
    }
    const baseInit: RequestInit = {
      ...init,
      headers,
      ...(options.credentials !== undefined && init?.credentials === undefined ? { credentials: options.credentials } : {}),
    };
    const response = await transport(input, baseInit);
    if (response.status !== 401 || !token || !isReplayableFetchInput(input, init)) {
      return response;
    }
    options.discard?.(token);
    const fresh = await options.getToken(true, signal);
    if (!fresh || fresh === token) return response;
    try {
      await response.body?.cancel();
    } catch {
      // Ignore body cleanup failure on rejected 401 response.
    }
    const retryHeaders = new Headers(baseInit.headers);
    retryHeaders.set("authorization", `Bearer ${fresh}`);
    return transport(input, { ...baseInit, headers: retryHeaders });
  };
}

/**
 * Creates a browser authentication session controller with single-flight in-tab
 * refresh coalescing, cross-tab Web Locks + BroadcastChannel coordination,
 * automatic 401 replay, and principal-change hooks.
 */
export function createBrowserAuth(options: BrowserAuthOptions = {}): BrowserAuthSession {
  const baseUrl = (options.baseUrl ?? "").replace(/\/+$/, "");
  const refreshPath = options.refreshPath ?? "/auth/refresh";
  const operatorRefreshPath = options.operatorRefreshPath ?? "/auth/operator/refresh";
  const fetcher: BrowserFetch = options.fetch ?? ((input, init) => globalThis.fetch(input, init));
  const lock: BrowserAuthLock = options.lock ?? defaultBrowserLock(options.lockName ?? "app.auth.refresh");
  const channel: BrowserAuthChannel | null = options.channel === undefined
    ? defaultBrowserChannel(options.channelName ?? "app.auth.session")
    : options.channel;
  const expiryMarginMs = options.expiryMarginMs ?? DEFAULT_EXPIRY_MARGIN_MS;
  const now = options.now ?? Date.now;
  const extractToken = options.extractToken ?? defaultExtractToken;
  const extractLifetimeMs = options.extractLifetimeMs ?? defaultExtractLifetimeMs;
  const extractPrincipal = options.extractPrincipal ?? defaultExtractPrincipal;

  let reusable: SharedAuthMessage | null = null;
  let operator: OperatorSessionState | null = null;
  let pending: Promise<BrowserAuthPayload | null> | null = null;
  let operatorPending: Promise<BrowserAuthPayload | null> | null = null;
  let boundPrincipal: BrowserAuthPrincipal | null = null;
  let lastServedToken = "";
  const listeners = new Set<(payload: BrowserAuthPayload | null) => void>();
  if (options.onSessionChange) listeners.add(options.onSessionChange);

  const reuseWindowMs = (lifetimeMs: number): number => {
    const margin = Math.min(expiryMarginMs, Math.floor(lifetimeMs / 2));
    return Math.max(0, lifetimeMs - margin);
  };

  const currentReusable = (): SharedAuthMessage | null => {
    return reusable !== null && now() < reusable.reusableUntil ? reusable : null;
  };

  const notify = (payload: BrowserAuthPayload | null): void => {
    for (const listener of listeners) {
      try {
        listener(payload);
      } catch {
        // Subscriber errors must not break token management.
      }
    }
  };

  const checkPrincipal = (payload: BrowserAuthPayload | null): void => {
    if (!boundPrincipal || !options.onPrincipalChange) return;
    const current = payload ? extractPrincipal(payload) : null;
    if (!current) {
      options.onPrincipalChange({
        previous: boundPrincipal,
        current: null,
        reason: "expired",
        payload: null,
      });
      return;
    }
    if (current.userId !== boundPrincipal.userId || current.tenantId !== boundPrincipal.tenantId) {
      options.onPrincipalChange({
        previous: boundPrincipal,
        current,
        reason: "changed",
        payload,
      });
    }
  };

  const remember = (payload: BrowserAuthPayload, share: boolean): void => {
    const token = extractToken(payload);
    const currentNow = now();
    const lifetime = token ? extractLifetimeMs(payload, token, currentNow) : null;
    if (!lifetime) {
      reusable = null;
      if (!operator) notify(payload);
      checkPrincipal(payload);
      return;
    }
    const entry: SharedAuthMessage = {
      kind: "auth.session",
      token,
      payload,
      reusableUntil: currentNow + reuseWindowMs(lifetime),
    };
    reusable = entry;
    if (share && !isElevatedPayload(payload) && !isElevatedToken(token)) {
      channel?.post(entry);
    }
    if (!operator) notify(payload);
    checkPrincipal(payload);
  };

  const installOperator = (payload: BrowserAuthPayload, refreshToken: string): void => {
    const token = extractToken(payload);
    const currentNow = now();
    const lifetime = token ? extractLifetimeMs(payload, token, currentNow) : null;
    operator = {
      token,
      refreshToken,
      payload,
      reusableUntil: lifetime ? currentNow + reuseWindowMs(lifetime) : 0,
    };
    notify(payload);
  };

  const refreshStandard = async (): Promise<BrowserAuthPayload | null> => {
    const response = await fetcher(`${baseUrl}${refreshPath}`, {
      method: "POST",
      credentials: "include",
    });
    if (response.status === 401 || response.status === 403) {
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
      const bootstrapped = (await options.bootstrap?.()) ?? null;
      if (bootstrapped) {
        remember(bootstrapped, false);
        return bootstrapped;
      }
      reusable = null;
      notify(null);
      checkPrincipal(null);
      return null;
    }
    if (!response.ok) {
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
      throw new Error(`Could not refresh the session (${response.status}).`);
    }
    const payload = (await response.json()) as BrowserAuthPayload;
    remember(payload, true);
    return payload;
  };

  const standardSession = (): Promise<BrowserAuthPayload | null> => {
    const cached = currentReusable();
    if (cached) return Promise.resolve(cached.payload);
    pending ??= lock(async () => {
      // Another tab may have broadcast a fresh token while this tab waited on the lock.
      return currentReusable()?.payload ?? refreshStandard();
    }).finally(() => {
      pending = null;
    });
    return pending;
  };

  const refreshOperator = async (): Promise<BrowserAuthPayload | null> => {
    const active = operator;
    if (!active || !active.refreshToken) {
      operator = null;
      const fallback = await standardSession();
      notify(fallback);
      return fallback;
    }
    const response = await fetcher(`${baseUrl}${operatorRefreshPath}`, {
      method: "POST",
      credentials: "include",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ operator_refresh_token: active.refreshToken }),
    });
    if (response.status === 401 || response.status === 403) {
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
      operator = null;
      const fallback = await standardSession();
      notify(fallback);
      return fallback;
    }
    if (!response.ok) {
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
      throw new Error(`Could not refresh the operator session (${response.status}).`);
    }
    const payload = (await response.json()) as BrowserAuthPayload;
    const nextRefreshToken = defaultExtractOperatorRefreshToken(payload) || active.refreshToken;
    installOperator(payload, nextRefreshToken);
    return payload;
  };

  const discard = (token?: string): void => {
    if (!token) {
      reusable = null;
      if (operator) operator = { ...operator, reusableUntil: 0 };
      return;
    }
    if (operator?.token === token) {
      operator = { ...operator, reusableUntil: 0 };
    }
    if (reusable?.token === token) {
      reusable = null;
    }
  };

  const getSession = async (requestOptions?: AuthorizationRequestOptions): Promise<BrowserAuthPayload | null> => {
    if (requestOptions?.signal?.aborted) {
      throw new DOMException("The operation was aborted.", "AbortError");
    }
    if (requestOptions?.forceRefresh) {
      discard(lastServedToken || undefined);
    }
    if (operator) {
      if (now() < operator.reusableUntil) return operator.payload;
      operatorPending ??= refreshOperator().finally(() => {
        operatorPending = null;
      });
      return operatorPending;
    }
    return standardSession();
  };

  const getAccessToken = async (requestOptions?: AuthorizationRequestOptions): Promise<string | undefined> => {
    const payload = await getSession(requestOptions);
    const token = payload ? extractToken(payload) : "";
    if (token) lastServedToken = token;
    return token || undefined;
  };

  const authorization: AuthorizationProvider = async (requestOptions) => {
    const token = await getAccessToken(requestOptions);
    return token ? `Bearer ${token}` : undefined;
  };

  const unsubscribeChannel = channel?.listen((message) => {
    const shared = parseSharedAuthMessage(message);
    if (!shared || shared.reusableUntil <= now() || isElevatedPayload(shared.payload) || isElevatedToken(shared.token)) {
      return;
    }
    if (!reusable || shared.reusableUntil > reusable.reusableUntil || (shared.reusableUntil === reusable.reusableUntil && shared.token !== reusable.token)) {
      reusable = shared;
      if (!operator) notify(shared.payload);
    }
    checkPrincipal(shared.payload);
  });

  return {
    getSession,
    getAccessToken,
    authorization,
    fetch: (transport?: BrowserFetch) => createReauthorizingFetch({
      fetch: transport ?? fetcher,
      credentials: "include",
      getToken: (forceRefresh, signal) => getAccessToken({ forceRefresh, signal }),
      discard,
    }),
    discard,
    setSession: (payload) => {
      if (operator !== null || isElevatedPayload(payload) || isElevatedToken(extractToken(payload))) {
        installOperator(payload, defaultExtractOperatorRefreshToken(payload) || (operator?.refreshToken ?? ""));
        return;
      }
      remember(payload, true);
    },
    setOperatorSession: (payload, refreshToken) => installOperator(payload, refreshToken ?? defaultExtractOperatorRefreshToken(payload)),
    clearOperatorSession: () => {
      if (!operator) return;
      operator = null;
      notify(currentReusable()?.payload ?? null);
    },
    get operatorRefreshToken() {
      return operator?.refreshToken ?? "";
    },
    bindPrincipal: (principal) => {
      boundPrincipal = Object.freeze({ ...principal });
    },
    get principal() {
      return boundPrincipal;
    },
    subscribe: (listener) => {
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
    close: () => {
      unsubscribeChannel?.();
    },
  };
}

function defaultExtractToken(payload: BrowserAuthPayload): string {
  if (typeof payload.token === "string") return payload.token;
  if (typeof payload.access_token === "string") return payload.access_token;
  return "";
}

function defaultExtractOperatorRefreshToken(payload: BrowserAuthPayload): string {
  return typeof payload.operator_refresh_token === "string" ? payload.operator_refresh_token.trim() : "";
}

function defaultExtractLifetimeMs(payload: BrowserAuthPayload, token: string, now: number): number | null {
  const jwtLifetime = extractJwtLifetimeMs(token, now);
  if (jwtLifetime !== null) return jwtLifetime;
  const expiresIn = payload.expires_in;
  if (typeof expiresIn === "number" && Number.isFinite(expiresIn) && expiresIn > 0) {
    return expiresIn * 1000;
  }
  return null;
}

function defaultExtractPrincipal(payload: BrowserAuthPayload): BrowserAuthPrincipal | null {
  const user = typeof payload.user === "object" && payload.user !== null ? payload.user as Record<string, unknown> : null;
  const userId = typeof user?.id === "string" ? user.id : typeof payload.user_id === "string" ? payload.user_id : "";
  const tenantId = typeof payload.current_tenant_id === "string"
    ? payload.current_tenant_id
    : typeof payload.tenant_id === "string"
      ? payload.tenant_id
      : "";
  if (!userId || !tenantId) return null;
  const email = typeof user?.email === "string" ? user.email : typeof payload.email === "string" ? payload.email : undefined;
  return Object.freeze(email ? { userId, tenantId, email } : { userId, tenantId });
}

function isElevatedPayload(payload: BrowserAuthPayload): boolean {
  const op = payload.operator_mode;
  if (typeof op === "object" && op !== null && (op as { active?: unknown }).active === true) return true;
  const imp = payload.impersonation;
  if (typeof imp === "object" && imp !== null && (imp as { active?: unknown }).active === true) return true;
  return false;
}

function isElevatedToken(token: string): boolean {
  const parts = token.split(".");
  if (parts.length < 2 || !parts[1]) return false;
  try {
    const base64 = parts[1].replace(/-/g, "+").replace(/_/g, "/");
    const padded = base64.padEnd(Math.ceil(base64.length / 4) * 4, "=");
    const claims: unknown = JSON.parse(atob(padded));
    if (typeof claims !== "object" || claims === null) return false;
    const record = claims as Record<string, unknown>;
    if (record.operator_mode === true) return true;
    if (typeof record.actor === "string" && record.actor.trim() !== "") return true;
    if (typeof record.impersonation_id === "string" && record.impersonation_id.trim() !== "") return true;
    return false;
  } catch {
    return false;
  }
}

function parseSharedAuthMessage(value: unknown): SharedAuthMessage | null {
  if (typeof value !== "object" || value === null) return null;
  const record = value as Record<string, unknown>;
  if (record.kind !== "auth.session" || typeof record.token !== "string" || !record.token) return null;
  if (typeof record.reusableUntil !== "number" || !Number.isFinite(record.reusableUntil)) return null;
  if (typeof record.payload !== "object" || record.payload === null || Array.isArray(record.payload)) return null;
  return {
    kind: "auth.session",
    token: record.token,
    payload: record.payload as BrowserAuthPayload,
    reusableUntil: record.reusableUntil,
  };
}

function defaultBrowserLock(name: string): BrowserAuthLock {
  return <T>(run: () => Promise<T>): Promise<T> => {
    const locks = typeof navigator !== "undefined" ? (navigator as Navigator & { locks?: { request?: <R>(lockName: string, callback: () => Promise<R>) => Promise<R> } }).locks : undefined;
    if (locks && typeof locks.request === "function") {
      return locks.request(name, run);
    }
    return run();
  };
}

function defaultBrowserChannel(name: string): BrowserAuthChannel | null {
  if (typeof BroadcastChannel === "undefined") return null;
  try {
    const channel = new BroadcastChannel(name);
    return {
      post: (message) => {
        try { channel.postMessage(message); } catch { /* Ignore closed channel. */ }
      },
      listen: (receive) => {
        const handler = (event: MessageEvent) => receive(event.data);
        channel.addEventListener("message", handler);
        return () => {
          channel.removeEventListener("message", handler);
          channel.close();
        };
      },
    };
  } catch {
    return null;
  }
}

function isReplayableFetchInput(input: RequestInfo | URL, init: RequestInit | undefined): boolean {
  if (typeof Request !== "undefined" && input instanceof Request) return false;
  const body = init?.body;
  return (
    body === undefined ||
    body === null ||
    typeof body === "string" ||
    body instanceof ArrayBuffer ||
    ArrayBuffer.isView(body) ||
    (typeof Blob !== "undefined" && body instanceof Blob) ||
    body instanceof URLSearchParams ||
    (typeof FormData !== "undefined" && body instanceof FormData)
  );
}

export interface StandardAuthUser {
  readonly id: string;
  readonly email: string;
  readonly display_name: string;
  readonly avatar_url: string;
  readonly email_verified: boolean;
  readonly is_superadmin: boolean;
}

export interface StandardAuthOrganizationSummary {
  readonly tenant_id: string;
  readonly tenant_name: string;
  readonly role: string;
}

export interface StandardAuthOperatorModeState {
  readonly eligible: boolean;
  readonly active: boolean;
  readonly step_up_required: boolean;
  readonly expires_at?: string;
  readonly reason?: string;
}

export interface StandardAuthImpersonationState {
  readonly active?: boolean;
  readonly actor_user_id?: string;
  readonly impersonation_id?: string;
  readonly reason?: string;
}

export interface StandardAuthMeResponse {
  readonly token: string;
  readonly user: StandardAuthUser;
  readonly current_tenant_id: string;
  readonly organizations: readonly StandardAuthOrganizationSummary[];
  readonly operator_mode: StandardAuthOperatorModeState;
  readonly impersonation: StandardAuthImpersonationState;
}

export interface StandardAuthOrganizationMember {
  readonly user_id: string;
  readonly email: string;
  readonly display_name: string;
  readonly avatar_url: string;
  readonly role: string;
  readonly disabled: boolean;
}

export interface StandardAuthInviteResult {
  readonly ok: boolean;
  readonly email: string;
  readonly dev_invite_token?: string;
}

export interface StandardAuthApiKey {
  readonly id: string;
  readonly name: string;
  readonly key_prefix: string;
  readonly scopes: readonly string[];
  readonly created_by_user_id: string;
  readonly last_used_at: string | null;
  readonly expires_at: string | null;
  readonly revoked_at: string | null;
  readonly created_at: string;
}

export interface StandardAuthCreateApiKeyInput {
  readonly name: string;
  readonly scopes?: readonly string[];
  readonly expires_in_days?: number | null;
}

export interface StandardAuthCreateApiKeyResult {
  readonly api_key: StandardAuthApiKey;
  readonly key: string;
}

export interface StandardAuthMediaAccessResult {
  readonly expires_at: string;
}

export type StandardAuthOperatorStartResult =
  | { readonly mode: "step_up"; readonly authorizeUrl: string }
  | { readonly mode: "active"; readonly payload: BrowserAuthPayload };

export class StandardAuthError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "StandardAuthError";
    this.status = status;
    this.code = code;
  }
}

export interface StandardAuthClientOptions {
  /** Base URL prefix for auth endpoints (e.g. "/api" or "https://app.example"). Defaults to "". */
  readonly baseUrl?: string;
  /** BrowserAuthSession controller used for tokens, 401 replay, and operator session updates. */
  readonly session?: BrowserAuthSession;
  /** Underlying fetch implementation. Defaults to globalThis.fetch. */
  readonly fetch?: BrowserFetch;
  /** Custom token getter when not passing a BrowserAuthSession. */
  readonly getAccessToken?: (options?: AuthorizationRequestOptions) => Promise<string | undefined>;
  /** Custom token discard hook when not passing a BrowserAuthSession. */
  readonly discardToken?: (token: string) => void;
  /** sessionStorage key for ephemeral PKCE step-up verifier. Defaults to "app.auth.operator_step_up_verifier". */
  readonly stepUpStorageKey?: string;
}

export interface StandardAuthClient {
  me(options?: { readonly signal?: AbortSignal }): Promise<StandardAuthMeResponse>;
  logout(): Promise<void>;
  switchOrganization(tenantId: string): Promise<BrowserAuthPayload>;
  listMembers(tenantId: string, options?: { readonly signal?: AbortSignal }): Promise<readonly StandardAuthOrganizationMember[]>;
  createInvite(tenantId: string, input: { readonly email: string; readonly role: string }): Promise<StandardAuthInviteResult>;
  acceptInvite(token: string): Promise<BrowserAuthPayload>;
  updateMemberRole(tenantId: string, userId: string, role: string): Promise<readonly StandardAuthOrganizationMember[]>;
  disableMember(tenantId: string, userId: string): Promise<readonly StandardAuthOrganizationMember[]>;
  issueMediaAccess(options?: { readonly signal?: AbortSignal }): Promise<StandardAuthMediaAccessResult>;
  listApiKeys(options?: { readonly signal?: AbortSignal }): Promise<readonly StandardAuthApiKey[]>;
  createApiKey(input: StandardAuthCreateApiKeyInput): Promise<StandardAuthCreateApiKeyResult>;
  revokeApiKey(keyId: string): Promise<void>;
  startOperatorMode(options?: { readonly reason?: string; readonly redirectPath?: string }): Promise<StandardAuthOperatorStartResult>;
  completeOperatorStepUpFromHash(standardAccessToken?: string): Promise<BrowserAuthPayload | null>;
  stopOperatorMode(): Promise<BrowserAuthPayload | null>;
}

const DEFAULT_STEP_UP_STORAGE_KEY = "app.auth.operator_step_up_verifier";

/**
 * Creates a typed client for standard authentication, organization membership,
 * API keys, media access cookies, and tab-isolated PKCE S256 operator step-up.
 */
export function createStandardAuthClient(options: StandardAuthClientOptions = {}): StandardAuthClient {
  const baseUrl = (options.baseUrl ?? "").replace(/\/+$/, "");
  const rawFetch: BrowserFetch = options.fetch ?? ((input, init) => globalThis.fetch(input, init));
  const stepUpStorageKey = options.stepUpStorageKey ?? DEFAULT_STEP_UP_STORAGE_KEY;
  const getToken = (forceRefresh?: boolean, signal?: AbortSignal): Promise<string | undefined> => {
    if (options.getAccessToken) return options.getAccessToken({ forceRefresh, signal });
    if (options.session) return options.session.getAccessToken({ forceRefresh, signal });
    return Promise.resolve(undefined);
  };
  const discardToken = (token: string): void => {
    options.discardToken?.(token);
    options.session?.discard(token);
  };
  const authedFetch = createReauthorizingFetch({
    fetch: rawFetch,
    credentials: "include",
    getToken,
    discard: discardToken,
  });

  const applySessionPayload = (payload: BrowserAuthPayload): void => {
    if (!options.session) return;
    if (isElevatedPayload(payload) || options.session.operatorRefreshToken) {
      const nextOpRefresh = defaultExtractOperatorRefreshToken(payload) || options.session.operatorRefreshToken;
      options.session.setOperatorSession(payload, nextOpRefresh);
      return;
    }
    options.session.setSession(payload);
  };

  const requestJson = async <T>(
    path: string,
    init: { readonly method?: string; readonly body?: unknown; readonly signal?: AbortSignal; readonly fallbackError: string },
  ): Promise<T> => {
    const headers = new Headers();
    const requestInit: RequestInit = {
      method: init.method ?? "GET",
      headers,
      credentials: "include",
    };
    if (init.body !== undefined) {
      headers.set("content-type", "application/json");
      requestInit.body = JSON.stringify(init.body);
    }
    if (init.signal !== undefined) {
      requestInit.signal = init.signal;
    }
    const response = await authedFetch(`${baseUrl}${path}`, requestInit);
    if (!response.ok) {
      throw await parseStandardAuthError(response, init.fallbackError);
    }
    if (response.status === 204) {
      return undefined as T;
    }
    return (await response.json()) as T;
  };

  const extractMembers = (payload: unknown): readonly StandardAuthOrganizationMember[] => {
    if (Array.isArray(payload)) return payload as readonly StandardAuthOrganizationMember[];
    if (typeof payload === "object" && payload !== null && Array.isArray((payload as { members?: unknown }).members)) {
      return (payload as { members: readonly StandardAuthOrganizationMember[] }).members;
    }
    return [];
  };

  const extractApiKeys = (payload: unknown): readonly StandardAuthApiKey[] => {
    if (Array.isArray(payload)) return payload as readonly StandardAuthApiKey[];
    if (typeof payload === "object" && payload !== null && Array.isArray((payload as { api_keys?: unknown }).api_keys)) {
      return (payload as { api_keys: readonly StandardAuthApiKey[] }).api_keys;
    }
    return [];
  };

  return {
    me: (reqOptions) => requestJson<StandardAuthMeResponse>("/auth/me", { ...(reqOptions?.signal ? { signal: reqOptions.signal } : {}), fallbackError: "Could not load current session." }),
    logout: async () => {
      const response = await authedFetch(`${baseUrl}/auth/logout`, { method: "POST", credentials: "include" });
      if (!response.ok) throw await parseStandardAuthError(response, "Could not sign out.");
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
      options.session?.clearOperatorSession();
      options.session?.discard();
    },
    switchOrganization: async (tenantId) => {
      const payload = await requestJson<BrowserAuthPayload>("/auth/organizations/switch", {
        method: "POST",
        body: { tenant_id: tenantId },
        fallbackError: "Could not switch organization.",
      });
      applySessionPayload(payload);
      return payload;
    },
    listMembers: async (tenantId, reqOptions) => {
      const payload = await requestJson<unknown>(`/auth/organizations/${encodeURIComponent(tenantId)}/members`, {
        ...(reqOptions?.signal ? { signal: reqOptions.signal } : {}),
        fallbackError: "Could not load organization members.",
      });
      return extractMembers(payload);
    },
    createInvite: (tenantId, input) => requestJson<StandardAuthInviteResult>(`/auth/organizations/${encodeURIComponent(tenantId)}/invites`, {
      method: "POST",
      body: { email: input.email, role: input.role },
      fallbackError: "Could not create organization invite.",
    }),
    acceptInvite: async (token) => {
      const payload = await requestJson<BrowserAuthPayload>("/auth/invites/accept", {
        method: "POST",
        body: { token },
        fallbackError: "Could not accept organization invite.",
      });
      applySessionPayload(payload);
      return payload;
    },
    updateMemberRole: async (tenantId, userId, role) => {
      const payload = await requestJson<unknown>(`/auth/organizations/${encodeURIComponent(tenantId)}/members/${encodeURIComponent(userId)}`, {
        method: "PATCH",
        body: { role },
        fallbackError: "Could not update member role.",
      });
      return extractMembers(payload);
    },
    disableMember: async (tenantId, userId) => {
      const payload = await requestJson<unknown>(`/auth/organizations/${encodeURIComponent(tenantId)}/members/disable`, {
        method: "POST",
        body: { user_id: userId },
        fallbackError: "Could not disable organization member.",
      });
      return extractMembers(payload);
    },
    issueMediaAccess: (reqOptions) => requestJson<StandardAuthMediaAccessResult>("/auth/media-access", {
      method: "POST",
      ...(reqOptions?.signal ? { signal: reqOptions.signal } : {}),
      fallbackError: "Could not issue media access cookie.",
    }),
    listApiKeys: async (reqOptions) => {
      const payload = await requestJson<unknown>("/auth/api-keys", {
        ...(reqOptions?.signal ? { signal: reqOptions.signal } : {}),
        fallbackError: "Could not load API keys.",
      });
      return extractApiKeys(payload);
    },
    createApiKey: (input) => requestJson<StandardAuthCreateApiKeyResult>("/auth/api-keys", {
      method: "POST",
      body: {
        name: input.name,
        ...(input.scopes !== undefined ? { scopes: input.scopes } : {}),
        ...(input.expires_in_days !== undefined ? { expires_in_days: input.expires_in_days } : {}),
      },
      fallbackError: "Could not create API key.",
    }),
    revokeApiKey: async (keyId) => {
      const response = await authedFetch(`${baseUrl}/auth/api-keys/${encodeURIComponent(keyId)}`, {
        method: "DELETE",
        credentials: "include",
      });
      if (!response.ok) throw await parseStandardAuthError(response, "Could not revoke API key.");
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
    },
    startOperatorMode: async (reqOptions) => {
      const redirectPath = reqOptions?.redirectPath
        ?? (typeof window !== "undefined" ? `${window.location.pathname}${window.location.search}` : "/");
      const pkce = await createPkceS256Pair();
      const payload = await requestJson<BrowserAuthPayload>("/auth/operator/start", {
        method: "POST",
        body: {
          reason: reqOptions?.reason ?? "",
          redirect_path: redirectPath,
          ...(pkce ? { client_challenge: pkce.challenge } : {}),
        },
        fallbackError: "Could not start operator mode.",
      });
      if (payload.mode === "step_up") {
        const authorizeUrl = typeof payload.authorize_url === "string" ? payload.authorize_url.trim() : "";
        if (!authorizeUrl || !isSafeHttpUrl(authorizeUrl)) {
          throw new StandardAuthError(502, "invalid_response", "Step-up verification URL is missing or invalid.");
        }
        if (!pkce) {
          throw new StandardAuthError(500, "crypto_unavailable", "Secure browser crypto is required for operator step-up.");
        }
        storeSessionStorageValue(stepUpStorageKey, pkce.verifier);
        return { mode: "step_up", authorizeUrl };
      }
      options.session?.setOperatorSession(payload);
      return { mode: "active", payload };
    },
    completeOperatorStepUpFromHash: async (standardAccessToken) => {
      if (typeof window === "undefined") return null;
      const rawHash = window.location.hash ?? "";
      if (!rawHash.includes("operator_exchange=")) return null;
      const params = new URLSearchParams(rawHash.startsWith("#") ? rawHash.slice(1) : rawHash);
      const code = params.get("operator_exchange")?.trim() ?? "";
      params.delete("operator_exchange");
      const nextHash = params.toString();
      const cleanUrl = `${window.location.pathname}${window.location.search}${nextHash ? `#${nextHash}` : ""}`;
      try {
        window.history?.replaceState?.(null, "", cleanUrl);
      } catch {
        // Ignore history restrictions in sandboxed environments.
      }
      const verifier = takeSessionStorageValue(stepUpStorageKey);
      if (!code || !verifier) return null;
      const token = standardAccessToken ?? (await getToken(false));
      if (!token) return null;
      const response = await rawFetch(`${baseUrl}/auth/operator/exchange`, {
        method: "POST",
        credentials: "include",
        headers: {
          "content-type": "application/json",
          authorization: `Bearer ${token}`,
        },
        body: JSON.stringify({ code, code_verifier: verifier }),
      });
      if (!response.ok) {
        try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
        return null;
      }
      const payload = (await response.json()) as BrowserAuthPayload;
      options.session?.setOperatorSession(payload);
      return payload;
    },
    stopOperatorMode: async () => {
      const operatorRefreshToken = options.session?.operatorRefreshToken ?? "";
      const response = await authedFetch(`${baseUrl}/auth/operator/stop`, {
        method: "POST",
        credentials: "include",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ operator_refresh_token: operatorRefreshToken }),
      });
      if (!response.ok) {
        throw await parseStandardAuthError(response, "Could not exit operator mode.");
      }
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
      options.session?.clearOperatorSession();
      return options.session ? options.session.getSession() : null;
    },
  };
}

async function parseStandardAuthError(response: Response, fallback: string): Promise<StandardAuthError> {
  let code = `http_${response.status}`;
  let message = fallback;
  try {
    const body = (await response.json()) as Record<string, unknown>;
    if (typeof body.code === "string" && body.code.trim()) code = body.code.trim();
    const detail = typeof body.message === "string" && body.message.trim()
      ? body.message.trim()
      : typeof body.detail === "string" && body.detail.trim()
        ? body.detail.trim()
        : "";
    if (detail) message = detail;
  } catch {
    // Non-JSON error body keeps fallback message.
  }
  return new StandardAuthError(response.status, code, message);
}

async function createPkceS256Pair(): Promise<{ readonly verifier: string; readonly challenge: string } | null> {
  const webCrypto = globalThis.crypto;
  if (!webCrypto?.getRandomValues || !webCrypto?.subtle) return null;
  const bytes = new Uint8Array(32);
  webCrypto.getRandomValues(bytes);
  const verifier = base64UrlEncodeBytes(bytes);
  const digest = await webCrypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier));
  return { verifier, challenge: base64UrlEncodeBytes(new Uint8Array(digest)) };
}

function base64UrlEncodeBytes(bytes: Uint8Array): string {
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function isSafeHttpUrl(raw: string): boolean {
  try {
    const parsed = new URL(raw);
    return parsed.protocol === "https:" || parsed.protocol === "http:";
  } catch {
    return false;
  }
}

function storeSessionStorageValue(key: string, value: string): void {
  try {
    window.sessionStorage.setItem(key, value);
  } catch {
    throw new StandardAuthError(500, "storage_unavailable", "Session storage is required for operator step-up.");
  }
}

function takeSessionStorageValue(key: string): string {
  try {
    const value = window.sessionStorage.getItem(key) ?? "";
    window.sessionStorage.removeItem(key);
    return value.trim();
  } catch {
    return "";
  }
}
