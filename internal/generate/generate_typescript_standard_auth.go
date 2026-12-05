package generate

// tsStandardAuthTemplate emits the typed StandardAuthClient appended to auth.ts
// (session/me, organization membership, PKCE S256 operator step-up, tenant API
// key management, and HttpOnly media access cookie issuance).
const tsStandardAuthTemplate = `export interface StandardAuthUser {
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
    const response = await authedFetch(§${baseUrl}${path}§, requestInit);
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
      const response = await authedFetch(§${baseUrl}/auth/logout§, { method: "POST", credentials: "include" });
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
      const payload = await requestJson<unknown>(§/auth/organizations/${encodeURIComponent(tenantId)}/members§, {
        ...(reqOptions?.signal ? { signal: reqOptions.signal } : {}),
        fallbackError: "Could not load organization members.",
      });
      return extractMembers(payload);
    },
    createInvite: (tenantId, input) => requestJson<StandardAuthInviteResult>(§/auth/organizations/${encodeURIComponent(tenantId)}/invites§, {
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
      const payload = await requestJson<unknown>(§/auth/organizations/${encodeURIComponent(tenantId)}/members/${encodeURIComponent(userId)}§, {
        method: "PATCH",
        body: { role },
        fallbackError: "Could not update member role.",
      });
      return extractMembers(payload);
    },
    disableMember: async (tenantId, userId) => {
      const payload = await requestJson<unknown>(§/auth/organizations/${encodeURIComponent(tenantId)}/members/disable§, {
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
      const response = await authedFetch(§${baseUrl}/auth/api-keys/${encodeURIComponent(keyId)}§, {
        method: "DELETE",
        credentials: "include",
      });
      if (!response.ok) throw await parseStandardAuthError(response, "Could not revoke API key.");
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure. */ }
    },
    startOperatorMode: async (reqOptions) => {
      const redirectPath = reqOptions?.redirectPath
        ?? (typeof window !== "undefined" ? §${window.location.pathname}${window.location.search}§ : "/");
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
      const cleanUrl = §${window.location.pathname}${window.location.search}${nextHash ? §#${nextHash}§ : ""}§;
      try {
        window.history?.replaceState?.(null, "", cleanUrl);
      } catch {
        // Ignore history restrictions in sandboxed environments.
      }
      const verifier = takeSessionStorageValue(stepUpStorageKey);
      if (!code || !verifier) return null;
      const token = standardAccessToken ?? (await getToken(false));
      if (!token) return null;
      const response = await rawFetch(§${baseUrl}/auth/operator/exchange§, {
        method: "POST",
        credentials: "include",
        headers: {
          "content-type": "application/json",
          authorization: §Bearer ${token}§,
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
      const response = await authedFetch(§${baseUrl}/auth/operator/stop§, {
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
  let code = §http_${response.status}§;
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
`
