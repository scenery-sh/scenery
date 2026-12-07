import * as React from "react";
import { createReactHooks, createSyncClient, url } from "../generated/index";

const DEMO_EMAIL = "demo@shortlink.local";
const DEMO_PASSWORD = "shortlink-demo-pass";

let cachedToken: string | null = null;
let sessionPromise: Promise<string | null> | null = null;

function extractToken(payload: unknown): string | null {
  if (!payload || typeof payload !== "object") return null;
  const obj = payload as Record<string, unknown>;
  if (typeof obj.token === "string") return obj.token;
  if (typeof obj.access_token === "string") return obj.access_token;
  return null;
}

async function resolveDemoToken(): Promise<string | null> {
  // 1. Reuse existing refresh cookie if present.
  const refreshed = await fetch("/api/auth/refresh", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: "{}",
  });
  if (refreshed.ok) {
    const token = extractToken(await refreshed.json());
    if (token) return token;
  }

  // 2. Sign in as the local demo account.
  const login = await fetch("/api/auth/login/email", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ email: DEMO_EMAIL, password: DEMO_PASSWORD }),
  });
  if (login.ok) {
    const token = extractToken(await login.json());
    if (token) return token;
  }

  // 3. First run: register and confirm via dev verification token.
  const signup = await fetch("/api/auth/signup/email", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      email: DEMO_EMAIL,
      password: DEMO_PASSWORD,
      display_name: "Demo User",
    }),
  });
  if (!signup.ok) return null;
  const signupBody = (await signup.json()) as { dev_verification_token?: unknown };
  if (typeof signupBody.dev_verification_token !== "string") return null;

  const verify = await fetch("/api/auth/email-verification/confirm", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ token: signupBody.dev_verification_token }),
  });
  if (!verify.ok) return null;
  return extractToken(await verify.json());
}

/** Ensures the local demo session is established once and caches its bearer token. */
export async function ensureDemoSession(): Promise<string | null> {
  if (cachedToken) return cachedToken;
  if (!sessionPromise) {
    sessionPromise = resolveDemoToken()
      .then((token) => {
        cachedToken = token;
        if (token) {
          sync.reconnectLive();
        }
        return token;
      })
      .finally(() => {
        sessionPromise = null;
      });
  }
  return sessionPromise;
}

const baseUrl = url(`${window.location.origin}/api`);

/** Shared reactive SyncClient backed by generated RPC bindings and LiveHub SSE. */
export const sync = createSyncClient({
  baseUrl,
  authentication: {
    credentials: "same-origin",
    authorization: async () => {
      const token = await ensureDemoSession();
      return token ? `Bearer ${token}` : undefined;
    },
  },
});

export const {
  SyncProvider,
  useSyncClient,
  useQuery,
  useMutation,
  useDurableJob,
  useLiveEvent,
  useLiveConnectionState,
} = createReactHooks(React);
