import { describe, expect, test } from "bun:test";

import {
	createBrowserAuth,
	createReauthorizingFetch,
	extractJwtLifetimeMs,
	type BrowserAuthChangeEvent,
	type BrowserAuthChannel,
} from "../../compiler/testdata/house/clients/generated/public_api/auth.ts";
import {
	ClientError,
	decodeResponseBody,
	encodeTypedJSON,
	freezeMetadata,
	invoke,
	isJsonNumber,
	jsonNumber,
	type BindingCall,
	type TypeDescriptor,
	type TypeRegistry,
} from "../../compiler/testdata/house/clients/generated/public_api/runtime.ts";

describe("JSON ergonomics, exact_json, int32, and browser auth SDK", () => {
	test("json defaults to plain JS numbers and preserves empty arrays, while exact_json keeps JsonNumber", async () => {
		const mixedRegistry: TypeRegistry = freezeMetadata({
			"test/record/mixed": {
				kind: "record",
				fields: [
					{ property: "count", wire: "count", value: { kind: "primitive", name: "int32" }, optional: false },
					{ property: "plain", wire: "plain", value: { kind: "primitive", name: "json" }, optional: false },
					{ property: "exact", wire: "exact", value: { kind: "primitive", name: "exact_json" }, optional: false },
				],
				preserveUnknown: false,
			},
		}) as TypeRegistry;
		const descriptor: TypeDescriptor = { kind: "named", name: "test/record/mixed" };

		const encoded = encodeTypedJSON(
			{
				count: 42,
				plain: { ratio: 0.25, zero: -0, kinks: [], omitted: undefined },
				exact: { precise: jsonNumber("900719925474099312345", 2), empty: [] },
			},
			descriptor,
			mixedRegistry,
		);
		expect(encoded).toBe('{"count":42,"exact":{"empty":[],"precise":9007199254740993123.45},"plain":{"kinks":[],"ratio":0.25,"zero":0}}');

		// exact_json strictly rejects plain JavaScript numbers.
		expect(() =>
			encodeTypedJSON({ count: 1, plain: { a: 1 }, exact: { a: 1 } }, descriptor, mixedRegistry),
		).toThrow(ClientError);

		// json rejects non-finite numbers.
		expect(() =>
			encodeTypedJSON({ count: 1, plain: { a: Number.NaN }, exact: null }, descriptor, mixedRegistry),
		).toThrow(ClientError);

		const decoded = (await decodeResponseBody(
			new Response(encoded, { headers: { "content-type": "application/json" } }),
			"json",
			["application/json"],
			descriptor,
			mixedRegistry,
			"test/binding/mixed",
			1024,
		)) as { count: number; plain: { kinks: unknown[]; ratio: number; zero: number }; exact: { empty: unknown[]; precise: unknown } };

		expect(decoded.count).toBe(42);
		expect(decoded.plain.ratio).toBe(0.25);
		expect(decoded.plain.zero).toBe(0);
		expect(decoded.plain.kinks).toEqual([]);
		expect(Array.isArray(decoded.plain.kinks)).toBe(true);
		expect(isJsonNumber(decoded.exact.precise)).toBe(true);
		expect(decoded.exact.empty).toEqual([]);
	});

	test("invoke retries replayable requests once after 401 via AuthorizationProvider forceRefresh", async () => {
		const emptyRegistry: TypeRegistry = Object.freeze({});
		const binding: BindingCall = {
			address: "test/binding/echo",
			method: "POST",
			path: "/echo",
			body: { codec: "json", contentType: "application/json", value: { kind: "primitive", name: "json" } },
			responseLimitBytes: 1024,
			responses: [
				{ status: 200, role: "completion", kind: "result", name: "ok", body: { codec: "json", producedMediaTypes: ["application/json"], path: [], value: { kind: "primitive", name: "json" } } },
				{ status: 401, role: "failure", kind: "failure", name: "unauthenticated", problemCode: "unauthenticated", body: { codec: "problem_json", producedMediaTypes: ["application/problem+json"], path: [], value: { kind: "primitive", name: "problem" } } },
			],
		};

		const sentAuth: string[] = [];
		const sentBodies: string[] = [];
		const refreshFlags: boolean[] = [];
		let tokenVersion = 1;
		const outcome = await invoke(
			{
				baseUrl: "https://example.test",
				headers: {},
				authentication: {
					authorization: async (opts) => {
						const forced = opts?.forceRefresh === true;
						refreshFlags.push(forced);
						if (forced) tokenVersion++;
						return `Bearer tok-${tokenVersion}`;
					},
				},
				fetch: async (_url, init) => {
					sentAuth.push(new Headers(init?.headers).get("authorization") ?? "");
					sentBodies.push(String(init?.body ?? ""));
					if (sentAuth.length === 1) {
						return new Response(JSON.stringify({ code: "unauthenticated", message: "expired" }), {
							status: 401,
							headers: { "content-type": "application/problem+json" },
						});
					}
					return new Response(JSON.stringify({ ok: true }), {
						status: 200,
						headers: { "content-type": "application/json" },
					});
				},
			},
			binding,
			{ hello: "world" },
			{},
			emptyRegistry,
		);
		expect(outcome).toEqual({ kind: "result", name: "ok", value: { ok: true } });
		expect(refreshFlags).toEqual([false, true]);
		expect(sentAuth).toEqual(["Bearer tok-1", "Bearer tok-2"]);
		expect(sentBodies).toEqual(['{"hello":"world"}', '{"hello":"world"}']);

		// Stops without looping when refreshed token is unchanged.
		let sameTokenAttempts = 0;
		const rejected = await invoke(
			{
				baseUrl: "https://example.test",
				headers: {},
				authentication: { authorization: async () => "Bearer same" },
				fetch: async () => {
					sameTokenAttempts++;
					return new Response(JSON.stringify({ code: "unauthenticated", message: "still bad" }), {
						status: 401,
						headers: { "content-type": "application/problem+json" },
					});
				},
			},
			binding,
			{ hello: "world" },
			{},
			emptyRegistry,
		);
		expect(sameTokenAttempts).toBe(1);
		expect(rejected).toEqual({ kind: "failure", name: "unauthenticated", problem: { code: "unauthenticated", message: "still bad" } });
	});

	test("createBrowserAuth coordinates single-flight refresh, cross-tab sync, operator isolation, 401 replay, and principal hooks", async () => {
		const fakeJwt = (iatSec: number, expSec: number) => {
			const header = btoa(JSON.stringify({ alg: "HS256" })).replace(/=/g, "");
			const payload = btoa(JSON.stringify({ iat: iatSec, exp: expSec })).replace(/=/g, "");
			return `${header}.${payload}.sig`;
		};
		expect(extractJwtLifetimeMs(fakeJwt(1000, 1900))).toBe(900_000);

		const subscribers = new Set<(message: unknown) => void>();
		const makeChannel = (): BrowserAuthChannel => ({
			post: (message) => {
				for (const listener of subscribers) listener(message);
			},
			listen: (receive) => {
				subscribers.add(receive);
				return () => { subscribers.delete(receive); };
			},
		});

		let lockQueue = Promise.resolve();
		const sharedLock = <T>(run: () => Promise<T>): Promise<T> => {
			const next = lockQueue.then(run, run);
			lockQueue = next.then(() => undefined, () => undefined);
			return next;
		};

		let nowMs = 1_000_000;
		let refreshCalls = 0;
		const token1 = fakeJwt(1000, 1900);
		const token2 = fakeJwt(1100, 2000);
		const tokenOtherTenant = fakeJwt(1200, 2100);
		const changes: BrowserAuthChangeEvent[] = [];

		let nextRefreshPayload: Record<string, unknown> | null = {
			token: token1,
			current_tenant_id: "tenant-a",
			user: { id: "user-1", email: "a@example.test" },
		};

		const mockFetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
			const url = String(input);
			if (url.endsWith("/auth/refresh")) {
				refreshCalls++;
				if (!nextRefreshPayload) return new Response("denied", { status: 401 });
				return new Response(JSON.stringify(nextRefreshPayload), {
					status: 200,
					headers: { "content-type": "application/json" },
				});
			}
			if (url.endsWith("/auth/operator/refresh")) {
				return new Response(JSON.stringify({
					token: fakeJwt(1050, 1950),
					operator_refresh_token: "op-ref-2",
					current_tenant_id: "tenant-a",
					operator_mode: { active: true },
					user: { id: "user-1", email: "a@example.test" },
				}), { status: 200, headers: { "content-type": "application/json" } });
			}
			const auth = new Headers(init?.headers).get("authorization");
			if (auth === `Bearer ${token1}`) {
				return new Response("expired", { status: 401 });
			}
			return new Response(JSON.stringify({ auth }), {
				status: 200,
				headers: { "content-type": "application/json" },
			});
		};

		const tabA = createBrowserAuth({
			baseUrl: "/api",
			fetch: mockFetch,
			lock: sharedLock,
			channel: makeChannel(),
			now: () => nowMs,
			onPrincipalChange: (event) => changes.push(event),
		});
		const tabB = createBrowserAuth({
			baseUrl: "/api",
			fetch: mockFetch,
			lock: sharedLock,
			channel: makeChannel(),
			now: () => nowMs,
		});

		try {
			// Concurrent calls across two tabs coalesce via lock + BroadcastChannel into ONE refresh.
			const [a1, a2, b1] = await Promise.all([
				tabA.getAccessToken(),
				tabA.getAccessToken(),
				tabB.getAccessToken(),
			]);
			expect(a1).toBe(token1);
			expect(a2).toBe(token1);
			expect(b1).toBe(token1);
			expect(refreshCalls).toBe(1);

			tabA.bindPrincipal({ userId: "user-1", tenantId: "tenant-a", email: "a@example.test" });

			// Automatic 401 replay via auth.fetch() discards token1, refreshes to token2, and replays once.
			nextRefreshPayload = {
				token: token2,
				current_tenant_id: "tenant-a",
				user: { id: "user-1", email: "a@example.test" },
			};
			const authedFetch = tabA.fetch();
			const res = await authedFetch("/api/me", { method: "POST", body: JSON.stringify({ x: 1 }) });
			expect(res.status).toBe(200);
			expect(await res.json()).toEqual({ auth: `Bearer ${token2}` });
			expect(refreshCalls).toBe(2);

			// Non-replayable ReadableStream body keeps 401 without double-sending.
			let streamAttempts = 0;
			const reauthFetch = createReauthorizingFetch({
				getToken: async () => token1,
				fetch: async () => {
					streamAttempts++;
					return new Response("unauthorized", { status: 401 });
				},
			});
			const streamRes = await reauthFetch("/api/upload", {
				method: "POST",
				body: new ReadableStream({ start(c) { c.enqueue(new Uint8Array([1])); c.close(); } }),
			});
			expect(streamRes.status).toBe(401);
			expect(streamAttempts).toBe(1);

			// Operator session stays strictly tab-isolated and is NOT broadcast to tabB.
			const opToken = fakeJwt(1010, 1910);
			tabA.setOperatorSession({
				token: opToken,
				operator_refresh_token: "op-ref-1",
				current_tenant_id: "tenant-a",
				operator_mode: { active: true },
				user: { id: "user-1", email: "a@example.test" },
			});
			expect(await tabA.getAccessToken()).toBe(opToken);
			expect(await tabB.getAccessToken()).toBe(token2);
			tabA.clearOperatorSession();
			expect(await tabA.getAccessToken()).toBe(token2);

			// Principal change via sibling tab broadcast triggers onPrincipalChange("changed").
			tabB.setSession({
				token: tokenOtherTenant,
				current_tenant_id: "tenant-b",
				user: { id: "user-1", email: "a@example.test" },
			});
			expect(changes).toHaveLength(1);
			expect(changes[0]?.reason).toBe("changed");
			expect(changes[0]?.current?.tenantId).toBe("tenant-b");

			// Denied refresh triggers onPrincipalChange("expired").
			nextRefreshPayload = null;
			nowMs += 2_000_000;
			expect(await tabA.getAccessToken()).toBeUndefined();
			expect(changes).toHaveLength(2);
			expect(changes[1]?.reason).toBe("expired");
			expect(changes[1]?.current).toBeNull();
		} finally {
			tabA.close();
			tabB.close();
		}
	});
});
