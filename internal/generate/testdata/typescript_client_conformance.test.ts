import { describe, expect, test } from "bun:test";

import { PublicApiClient } from "../../compiler/testdata/native/clients/generated/public_api/client.ts";
import { PublicApiClient as HouseClient } from "../../compiler/testdata/house/clients/generated/public_api/client.ts";
import { clientMetadata } from "../../compiler/testdata/house/clients/generated/public_api/metadata.ts";
import type { URLString } from "../../compiler/testdata/native/clients/generated/public_api/types.ts";

import {
	appendPathTail,
	appendHeader,
	appendQuery,
	decodeResponseCookie,
	decodeResponseHeader,
	decodeResponseBody,
  encodeJSON,
	encodeMultipartRequestBody,
	encodeRequestBody,
  encodeTypedJSON,
  freezeMetadata,
  isJsonNumber,
	jsonNumber,
	matchResponse,
	mergeResponseValue,
  parseExactJSON,
  ClientError,
  type BindingCall,
  type TypeDescriptor,
  type TypeRegistry,
} from "../../compiler/testdata/house/clients/generated/public_api/runtime.ts";

const registry: TypeRegistry = Object.freeze({
  "test/record/value": {
    kind: "record",
    fields: [
      { property: "count", wire: "count", value: { kind: "primitive", name: "int64" }, optional: false },
      {
        property: "note",
        wire: "note",
        value: { kind: "nullable", value: { kind: "primitive", name: "string" } },
        optional: true,
        constraints: { min_length: 2, max_length: 8, pattern: "^[a-z]+$" },
      },
    ],
    preserveUnknown: false,
  },
});

const valueDescriptor: TypeDescriptor = { kind: "named", name: "test/record/value" };

describe("Scenery TypeScript client exact codecs", () => {
 test("automatically correlates generated calls and isolates observer errors", async () => {
  const events: import("../../compiler/testdata/house/clients/generated/public_api/runtime.ts").ClientTraceEvent[] = [];
  const traceId = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
  const client = new HouseClient({
   baseUrl: "https://example.test" as URLString,
   fetch: (async () => Response.json({ status: "processed" }, { headers: { "x-trace-id": traceId } })) as typeof fetch,
   onTrace(event) { events.push(event); throw new Error("observer failure"); },
  });
  await expect(client.processScene({ sceneId: "scene-1" })).resolves.toMatchObject({ kind: "result" });
  expect(events.map(e => e.phase)).toEqual(["start", "attempt", "response", "complete"]);
  expect(events.at(-1)).toMatchObject({ traceId, attempt: 1, outcome: "success" });
  expect(new Set(events.map(e => e.callId)).size).toBe(1);
  expect(events.every(e => e.elapsedMs >= 0)).toBe(true);
  expect(JSON.stringify(events)).not.toContain("scene-1");
 });
 test("keeps backend trace identity on malformed responses and reports cancellation", async () => {
  const events: import("../../compiler/testdata/house/clients/generated/public_api/runtime.ts").ClientTraceEvent[] = [];
  const traceId = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
  const client = new HouseClient({ baseUrl: "https://example.test" as URLString,
   fetch: (async () => new Response("bad-json", { headers: { "content-type": "application/json", "x-trace-id": traceId } })) as typeof fetch,
   onTrace: async e => { events.push(e); throw new Error("async observer failure"); },
  });
  await expect(client.processScene({ sceneId: "scene-1" })).rejects.toMatchObject({ code: "contract_violation", traceId });
  expect(events.at(-1)).toMatchObject({ phase: "complete", outcome: "error", errorCode: "contract_violation", traceId });
  events.length = 0;
  await expect(client.processScene({ sceneId: "scene-1" }, { signal: AbortSignal.abort() })).rejects.toMatchObject({ code: "cancelled" });
  expect(events.map(e => e.phase)).toEqual(["start", "complete"]);
  expect(events.at(-1)).toMatchObject({ outcome: "cancelled", attempt: 0 });
 });

	test("keeps imported metadata frozen and removes unused metadata from barrel imports", async () => {
		expect(Object.isFrozen(clientMetadata)).toBe(true);
		expect(Object.isFrozen(clientMetadata.bindings)).toBe(true);
		expect(Object.isFrozen(clientMetadata.operationMethods)).toBe(true);
		for (const methods of Object.values(clientMetadata.operationMethods)) expect(Object.isFrozen(methods)).toBe(true);
		const root = new URL("../../compiler/testdata/house/clients/generated/public_api/", import.meta.url).pathname;
		async function bundle(exports: string): Promise<string> {
			const result = await Bun.build({
				entrypoints: ["virtual:client"],
				minify: true,
				write: false,
				plugins: [{ name: "named-client-import", setup(build) {
					build.onResolve({ filter: /^virtual:client$/ }, () => ({ path: "client", namespace: "virtual" }));
					build.onLoad({ filter: /.*/, namespace: "virtual" }, () => ({ contents: `export { ${exports} } from ${JSON.stringify(root + "index.ts")};`, loader: "ts" }));
				} }],
			});
			expect(result.success).toBe(true);
			return result.outputs[0].text();
		}
		expect(await bundle("PublicApiClient")).not.toContain("operationMethods:");
		expect(await bundle("PublicApiClient, clientMetadata")).toContain("operationMethods:");
	});

	test("encodes path tails one semantic segment at a time", () => {
		const stringTail: TypeDescriptor = { kind: "primitive", name: "string" };
		const relativeTail: TypeDescriptor = { kind: "primitive", name: "relative_path" };
		const optionalRelativeTail: TypeDescriptor = { kind: "optional", value: relativeTail };
		expect(appendPathTail("/drive", "", stringTail, registry)).toBe("/drive");
		expect(appendPathTail("/drive", undefined, optionalRelativeTail, registry)).toBe("/drive");
		expect(appendPathTail("/drive", "space here/a+b/café/%", stringTail, registry)).toBe(
			"/drive/space%20here/a%2Bb/caf%C3%A9/%25",
		);
		expect(appendPathTail("", "asset", stringTail, registry)).toBe("/asset");
		for (const value of ["/leading", "trailing/", "a//b", ".", "..", "a/../b", "a\\b", "a%2Fb", "%2e%2e", "%00"]) {
			expect(() => appendPathTail("/drive", value, stringTail, registry)).toThrow(ClientError);
		}
		expect(() => appendPathTail("/drive", "", relativeTail, registry)).toThrow(ClientError);
	});

  test("round-trips arbitrary precision JSON numbers without Number", () => {
    const parsed = parseExactJSON('{"large":9007199254740993123.4500,"tiny":1e-100}');
    expect(encodeJSON(parsed)).toBe('{"large":9007199254740993123.45,"tiny":0.' + "0".repeat(99) + "1}");
    expect(encodeJSON(jsonNumber("1234500", 4))).toBe("123.45");
  });

  test("rejects duplicate and prototype-polluting members", () => {
    for (const source of ['{"a":1,"a":2}', '{"__proto__":1}']) {
      expect(() => parseExactJSON(source)).toThrow(ClientError);
    }
  });

  test("keeps string fast paths and numeric scanning exact", () => {
    for (const value of ["", "plain field", "Čeština", "\uFEFFdata", "🐦", "a\"b\\c", "\n\t\u0000"]) {
      expect(parseExactJSON(JSON.stringify(value))).toBe(value);
    }
    expect(parseExactJSON('"\\ud83d\\udc26"')).toBe("🐦");
    for (const source of ["01", "-01", "00.1", "1.", "1e", "+1", "NaN", "1x", "truex", "\uFEFFnull", '"\u0000"', '"\\uD800"', '"\uDC00"', '"\\x00"', '{"a":1,"\\u0061":2}', "[1,]", "{\"a\":1,}"]) {
      expect(() => parseExactJSON(source)).toThrow(ClientError);
    }
    for (const token of ["0", "-0", "1E+3", "-12.50", "9007199254740993123", "1e-100"]) {
      expect(isJsonNumber(parseExactJSON(` \r\n\t${token} `))).toBe(true);
    }
    const parsed = parseExactJSON('{"rows":[{"value":1}]}') as { rows: readonly object[] };
    expect(Object.isFrozen(parsed)).toBe(true);
    expect(Object.isFrozen(parsed.rows)).toBe(true);
    expect(Object.isFrozen(parsed.rows[0])).toBe(true);
  });

  test("reuses immutable record metadata without caching mutable fields or registry resolutions", async () => {
    const decode = (source: string, descriptor: TypeDescriptor, types: TypeRegistry = {}) =>
      decodeResponseBody(new Response(source, { headers: { "content-type": "application/json" } }), "json", ["application/json"], descriptor, types, "test/cache", 1024);
    const field = { property: "value", wire: "before", value: { kind: "primitive", name: "string" } as TypeDescriptor, optional: false };
    const mutable: TypeDescriptor = Object.freeze({ kind: "record", fields: Object.freeze([field]), preserveUnknown: false });
    expect(await decode('{"before":"first"}', mutable)).toEqual({ value: "first" });
    field.wire = "after";
    expect(await decode('{"after":"second"}', mutable)).toEqual({ value: "second" });
    await expect(decode('{"before":"stale"}', mutable)).rejects.toMatchObject({ code: "contract_violation" });
    let wire = "first";
    const accessorField = Object.freeze({ property: "value", get wire() { return wire; }, value: field.value, optional: false });
    const accessorWire: TypeDescriptor = Object.freeze({ kind: "record", fields: Object.freeze([accessorField]), preserveUnknown: false });
    expect(await decode('{"first":"a"}', accessorWire)).toEqual({ value: "a" });
    wire = "second";
    expect(await decode('{"second":"b"}', accessorWire)).toEqual({ value: "b" });
    let fields = Object.freeze([Object.freeze({ ...field, wire: "first" })]);
    const accessorFields: TypeDescriptor = Object.freeze({ kind: "record", get fields() { return fields; }, preserveUnknown: false });
    expect(await decode('{"first":"a"}', accessorFields)).toEqual({ value: "a" });
    fields = Object.freeze([Object.freeze({ ...field, wire: "second" })]);
    expect(await decode('{"second":"b"}', accessorFields)).toEqual({ value: "b" });
    const record = freezeMetadata({ kind: "record", fields: [{ property: "value", wire: "wire", value: { kind: "named", name: "scalar" }, optional: false }], preserveUnknown: false }) as TypeDescriptor;
    const strings = freezeMetadata({ scalar: { kind: "primitive", name: "string" } }) as TypeRegistry;
    const integers = freezeMetadata({ scalar: { kind: "primitive", name: "int64" } }) as TypeRegistry;
    expect(await decode('{"wire":"12"}', record, strings)).toEqual({ value: "12" });
    expect(await decode('{"wire":"12"}', record, integers)).toEqual({ value: 12n });
    const rows = await decode('[{"wire":"a"},{"wire":"b"}]', { kind: "list", value: { kind: "named", name: "row" } }, { row: record, ...strings }) as readonly object[];
    expect(rows).toEqual([{ value: "a" }, { value: "b" }]);
    expect(Object.isFrozen(rows)).toBe(true);
    expect(rows.every(Object.isFrozen)).toBe(true);
    await expect(decode('null', { kind: "named", name: "a" }, { a: { kind: "named", name: "b" }, b: { kind: "named", name: "a" } })).rejects.toMatchObject({ code: "contract_violation" });
    await expect(decode('{"wire":null}', record, strings)).rejects.toMatchObject({ code: "contract_violation" });
    await expect(decode('{}', record, strings)).rejects.toMatchObject({ code: "contract_violation" });
  });

	test("preserves optional, nullable, and lossless bigint forms", () => {
    expect(encodeTypedJSON({ count: 9223372036854775807n }, valueDescriptor, registry)).toBe(
      '{"count":"9223372036854775807"}',
    );
    expect(encodeTypedJSON({ count: 1n, note: null }, valueDescriptor, registry)).toBe('{"count":"1","note":null}');
    expect(() => encodeTypedJSON({ count: 1n, note: undefined, extra: true }, valueDescriptor, registry)).toThrow(
      ClientError,
    );
    expect(() => encodeTypedJSON({ count: 1n, note: "X" }, valueDescriptor, registry)).toThrow(ClientError);
  });

  test("orders sets by canonical JSON UTF-8 bytes rather than UTF-16 code units", async () => {
    const descriptor: TypeDescriptor = { kind: "set", value: { kind: "primitive", name: "string" } };
    expect(encodeTypedJSON(["\u{10000}", "\uE000"], descriptor, registry)).toBe('["\uE000","\u{10000}"]');
    await expect(
      decodeResponseBody(
        new Response('["\uE000","\u{10000}"]', { headers: { "content-type": "application/json" } }),
        "json",
        ["application/json"],
        descriptor,
        registry,
        "test/binding/set",
        1024,
      ),
    ).resolves.toEqual(["\uE000", "\u{10000}"]);
    await expect(
      decodeResponseBody(
        new Response('["\u{10000}","\uE000"]', { headers: { "content-type": "application/json" } }),
        "json",
        ["application/json"],
        descriptor,
        registry,
        "test/binding/set",
        1024,
      ),
    ).rejects.toMatchObject({ code: "contract_violation" });
  });

	test("orders and duplicate-checks set query and header values", () => {
		const descriptor: TypeDescriptor = { kind: "set", value: { kind: "primitive", name: "string" } };
		const query: string[] = [];
		appendQuery(query, "tag", ["b", "a"], "repeated", descriptor, registry);
		expect(query).toEqual(["tag=a", "tag=b"]);
		expect(() => appendHeader(new Headers(), "x-tag", ["b", "a"], "repeated", descriptor, registry)).toThrow(
			expect.objectContaining({ code: "unsupported_runtime" }),
		);
		expect(() => appendQuery([], "tag", ["a", "a"], "repeated", descriptor, registry)).toThrow(
			expect.objectContaining({ code: "invalid_input" }),
		);
	});

	test("encodes canonical float HTTP parameters and preserves decimal integers", () => {
		const float64: TypeDescriptor = { kind: "primitive", name: "float64" };
		const float32: TypeDescriptor = { kind: "primitive", name: "float32" };
		const int32: TypeDescriptor = { kind: "primitive", name: "int32" };
		const query: string[] = [];
		appendQuery(query, "power_w", 1e6, "repeated", float64, registry);
		appendQuery(query, "small", 1e-5, "repeated", float64, registry);
		appendQuery(query, "tiny", 1e-7, "repeated", float64, registry);
		appendQuery(query, "f32", Math.fround(1e6), "repeated", float32, registry);
		appendQuery(query, "count", 1000000, "repeated", int32, registry);
		appendQuery(query, "untyped_big", 1e6, "repeated");
		appendQuery(query, "untyped_small", 1e-5, "repeated");
		appendQuery(query, "untyped_tiny", 1e-7, "repeated");
		expect(query).toEqual([
			"power_w=1e%2B06",
			"small=1e-05",
			"tiny=1e-07",
			"f32=1e%2B06",
			"count=1000000",
			"untyped_big=1e%2B06",
			"untyped_small=1e-05",
			"untyped_tiny=1e-07",
		]);
		const headers = new Headers();
		appendHeader(headers, "x-power", 1e6, "csv", float64, registry);
		expect(headers.get("x-power")).toBe("1e+06");
	});

	test("encodes declared multipart parts with exact metadata and limits", () => {
		const fileDescriptor: TypeDescriptor = {
			kind: "record",
			fields: [
				{ property: "bytes", wire: "bytes", value: { kind: "primitive", name: "bytes" }, optional: false },
				{ property: "filename", wire: "filename", value: { kind: "primitive", name: "string" }, optional: false },
				{ property: "mediaType", wire: "media_type", value: { kind: "primitive", name: "string" }, optional: false },
			],
			preserveUnknown: false,
		};
		const bodyValue: TypeDescriptor = {
			kind: "record",
			fields: [
				{ property: "note", wire: "note", value: { kind: "primitive", name: "string" }, optional: false },
				{ property: "payload", wire: "payload", value: { kind: "primitive", name: "bytes" }, optional: false },
				{ property: "upload", wire: "upload", value: fileDescriptor, optional: false },
			],
			preserveUnknown: false,
		};
		const descriptor = {
			value: bodyValue,
			parts: [
				{ name: "note-field", property: "note", kind: "text", mediaTypes: [], maxBytes: 8, multiple: false, optional: false, retainFilename: false, value: { kind: "primitive", name: "string" } },
				{ name: "raw-bytes", property: "payload", kind: "bytes", mediaTypes: [], maxBytes: 4, multiple: false, optional: false, retainFilename: false, value: { kind: "primitive", name: "bytes" } },
				{ name: "asset", property: "upload", kind: "file", mediaTypes: ["image/png"], maxBytes: 4, multiple: false, optional: false, retainFilename: true, value: fileDescriptor, fileProperties: { bytes: "bytes", filename: "filename", mediaType: "mediaType" } },
			],
			maxParts: 3,
			maxBytes: 1024,
		} as const;
		const encoded = encodeMultipartRequestBody(
			{ note: "ok", payload: new Uint8Array([0, 1]), upload: { bytes: new Uint8Array([2, 3]), filename: "roof.png", mediaType: "image/png" } },
			descriptor,
			registry,
		);
		expect(encoded.body).toBeInstanceOf(ArrayBuffer);
		expect(encoded.contentType).toStartWith("multipart/form-data; boundary=app-boundary");
		const source = new TextDecoder().decode(encoded.body);
		expect(source).toContain('name="note-field"');
		expect(source).toContain('name="raw-bytes"\r\nContent-Type: application/octet-stream');
		expect(source).toContain('name="asset"; filename="roof.png"\r\nContent-Type: image/png');
		expect(() => encodeMultipartRequestBody(
			{ note: "ok", payload: new Uint8Array([0, 1]), upload: { bytes: new Uint8Array(5), filename: "roof.png", mediaType: "image/png" } },
			descriptor,
			registry,
		)).toThrow(expect.objectContaining({ code: "invalid_input" }));
		expect(() => encodeMultipartRequestBody(
			{ note: "ok", payload: new Uint8Array([0, 1]), upload: { bytes: new Uint8Array([2]), filename: "roof.txt", mediaType: "text/plain" } },
			descriptor,
			registry,
		)).toThrow(expect.objectContaining({ code: "invalid_input" }));
	});

	test("copies raw byte request bodies into owned ArrayBuffers", () => {
		const source = new Uint8Array([1, 2, 3]);
		const encoded = encodeRequestBody(source, "bytes", { kind: "primitive", name: "bytes" }, registry);
		expect(encoded).toBeInstanceOf(ArrayBuffer);
		source[0] = 9;
		expect([...new Uint8Array(encoded as ArrayBuffer)]).toEqual([1, 2, 3]);
	});

	test("validates response media and decodes exact values", async () => {
    const response = new Response('{"count":"42","note":null}', {
      status: 200,
      headers: { "content-type": "application/json; charset=utf-8" },
    });
    await expect(decodeResponseBody(response, "json", ["application/json"], valueDescriptor, registry, "test/binding/get", 1024)).resolves.toEqual({
      count: 42n,
      note: null,
    });

    const contradictory = new Response("{}", { status: 200, headers: { "content-type": "text/plain" } });
    await expect(decodeResponseBody(contradictory, "json", ["application/json"], valueDescriptor, registry, "test/binding/get", 1024)).rejects.toMatchObject({
      code: "contract_violation",
      bindingAddress: "test/binding/get",
    });

    const oversized = new Response('"too large"', { headers: { "content-type": "application/json", "content-length": "11" } });
    await expect(decodeResponseBody(oversized, "json", ["application/json"], valueDescriptor, registry, "test/binding/get", 4)).rejects.toMatchObject({ code: "contract_violation" });
	});

	test("uses one exact empty-object representation for unit", async () => {
		const unit: TypeDescriptor = { kind: "primitive", name: "unit" };
		expect(encodeTypedJSON({}, unit, registry)).toBe("{}");
		expect(() => encodeTypedJSON({ extra: true }, unit, registry)).toThrow(ClientError);
		await expect(decodeResponseBody(new Response("{}", { headers: { "content-type": "application/json" } }), "json", ["application/json"], unit, registry, "test/binding/unit", 16)).resolves.toEqual({});
	});

	test("validates canonical RFC 3986 URLs including IPv6 and userinfo", () => {
		const descriptor: TypeDescriptor = { kind: "primitive", name: "url" };
		for (const value of [
			"https://[2001:db8::1]/a",
			"https://user:p%2F@xn--bcher-kva.example/b?q=%E2%9C%93#frag/%2F",
		]) {
			expect(encodeTypedJSON(value, descriptor, registry)).toBe(JSON.stringify(value));
		}
		for (const value of ["https://Example.com/a", "https://example.com:443/a", "https://[fe80::1%25en0]/", "https://[::::]/"]) {
			expect(() => encodeTypedJSON(value, descriptor, registry)).toThrow(ClientError);
		}
	});

	test("accepts every RFC-compatible UUID version with the canonical variant", () => {
		const descriptor: TypeDescriptor = { kind: "primitive", name: "uuid" };
		expect(encodeTypedJSON("018f47a2-6f45-0c4a-8b31-4cbbe3c99a22", descriptor, registry)).toBe(
			'"018f47a2-6f45-0c4a-8b31-4cbbe3c99a22"',
		);
		expect(() => encodeTypedJSON("018f47a2-6f45-7c4a-7b31-4cbbe3c99a22", descriptor, registry)).toThrow(ClientError);
	});

	test("rejects non-conforming datetime lexical forms", () => {
		const descriptor: TypeDescriptor = { kind: "primitive", name: "datetime" };
		expect(encodeTypedJSON("2027-03-14T09:15:30.123Z", descriptor, registry)).toBe(
			'"2027-03-14T09:15:30.123Z"',
		);
		for (const value of ["2027-03-14T09:15:30,123Z", "2027-03-14T09:15:30.1234567890Z"]) {
			expect(() => encodeTypedJSON(value, descriptor, registry)).toThrow(ClientError);
		}
	});

	test("decodes repeated response metadata and reconstructs split payloads", () => {
		const response = new Response(null, { headers: { "x-request-id": "request-1", "set-cookie": "session=hello%20world; Path=/; Secure" } });
		Object.defineProperty(response.headers, "getAll", {
			value: (name: string) => name.toLowerCase() === "x-request-id" ? ["request-1"] : [],
		});
		Object.defineProperty(response.headers, "getSetCookie", {
			value: () => ["session=hello%20world; Path=/; Secure"],
		});
		let payload: unknown = undefined;
		payload = mergeResponseValue(payload, ["requestId"], decodeResponseHeader(response, "x-request-id", "repeated", { kind: "primitive", name: "string" }, registry, "test/binding/metadata"), "test/binding/metadata");
		payload = mergeResponseValue(payload, ["sessionToken"], decodeResponseCookie(response, "session", { kind: "primitive", name: "string" }, registry, "test/binding/metadata"), "test/binding/metadata");
		expect(payload).toEqual({ requestId: "request-1", sessionToken: "hello world" });
	});

	test("decodes scalar response headers with the standard browser Headers API", () => {
        const response = new Response(null, { headers: { "cache-control": "private, no-store", "last-modified": "Tue, 08 Sep 2026 23:00:00 GMT", "x-file-size": "1234" } });
        Object.defineProperty(response.headers, "getAll", { value: undefined });
        Object.defineProperty(response.headers, "raw", { value: undefined });
        const string = { kind: "primitive", name: "string" } as const;
        expect(decodeResponseHeader(response, "cache-control", "repeated", string, registry, "test/binding/metadata")).toBe("private, no-store");
        expect(decodeResponseHeader(response, "last-modified", "repeated", string, registry, "test/binding/metadata")).toBe("Tue, 08 Sep 2026 23:00:00 GMT");
        expect(decodeResponseHeader(response, "x-file-size", "repeated", { kind: "primitive", name: "int64" }, registry, "test/binding/metadata")).toBe(1234n);
    });

	test("rejects repetition-dependent metadata on a fetch runtime that collapses headers", () => {
		const response = new Response(null, { headers: { "x-value": "one, two" } });
		Object.defineProperty(response.headers, "getAll", { value: undefined });
		expect(() => decodeResponseHeader(response, "x-value", "repeated", { kind: "list", value: { kind: "primitive", name: "string" } }, registry, "test/binding/metadata")).toThrow(
			expect.objectContaining({ code: "unsupported_runtime" }),
		);
	});

	test("decodes response headers on runtimes whose Headers.getAll accepts only Set-Cookie", async () => {
		const string = { kind: "primitive", name: "string" } as const;
		const binding: BindingCall = {
			address: "test/binding/cached",
			method: "GET",
			path: "/cached",
			responseLimitBytes: 1024,
			responses: [
				{
					status: 200,
					role: "completion",
					kind: "result",
					name: "cached",
					body: { codec: "json", producedMediaTypes: ["application/json"], path: ["snapshot"], value: string },
					headers: [{ name: "cache-control", encoding: "repeated", path: ["cacheControl"], value: string }],
				},
			],
		};
		const cached = () => new Response('"current"', { status: 200, headers: { "content-type": "application/json", "cache-control": "private, no-store", "x-value": "one, two" } });
		const verify = async () => {
			await expect(matchResponse(cached(), binding, registry)).resolves.toEqual({
				kind: "result",
				name: "cached",
				value: { snapshot: "current", cacheControl: "private, no-store" },
			});
			expect(() => decodeResponseHeader(cached(), "x-value", "repeated", { kind: "list", value: string }, registry, "test/binding/cached")).toThrow(
				expect.objectContaining({ code: "unsupported_runtime" }),
			);
		};
		// The native Bun Headers already behave this way; the emulation below
		// pins the Bun and Cloudflare Workers contract independent of the Bun version.
		await verify();
		const native = Object.getOwnPropertyDescriptor(Headers.prototype, "getAll");
		Object.defineProperty(Headers.prototype, "getAll", {
			configurable: true,
			writable: true,
			value(this: Headers, name: string): string[] {
				if (name.toLowerCase() !== "set-cookie") throw new TypeError('Only "set-cookie" is supported.');
				return this.getSetCookie();
			},
		});
		try {
			await verify();
		} finally {
			if (native === undefined) delete (Headers.prototype as { getAll?: unknown }).getAll;
			else Object.defineProperty(Headers.prototype, "getAll", native);
		}
	});

	test("matches failures before same-status completions and requires exactly one completion", async () => {
		const problem = { kind: "primitive", name: "problem" } as const;
		const binding: BindingCall = {
			address: "test/binding/update",
			method: "POST",
			path: "/update",
			responseLimitBytes: 1024,
			responses: [
				{
					status: 400,
					role: "failure",
					kind: "failure",
					name: "invalid_request",
					problemCode: "transport.invalid_request",
					body: { codec: "problem_json", producedMediaTypes: ["application/problem+json"], path: [], value: problem },
				},
				{
					status: 400,
					role: "completion",
					kind: "error",
					name: "invalid_input",
					body: { codec: "problem_json", producedMediaTypes: ["application/problem+json"], path: [], value: problem },
				},
				{
					status: 200,
					role: "completion",
					kind: "result",
					name: "found",
					body: { codec: "text", producedMediaTypes: ["text/plain"], path: [], value: { kind: "primitive", name: "string" } },
				},
				{
					status: 200,
					role: "completion",
					kind: "result",
					name: "snapshot",
					body: { codec: "json", producedMediaTypes: ["application/json"], path: [], value: { kind: "primitive", name: "string" } },
				},
			],
		};
		await expect(
			matchResponse(
				new Response(JSON.stringify({ code: "transport.invalid_request", message: "bad request" }), {
					status: 400,
					headers: { "content-type": "application/problem+json" },
				}),
				binding,
				registry,
			),
		).resolves.toEqual({
			kind: "failure",
			name: "invalid_request",
			problem: { code: "transport.invalid_request", message: "bad request" },
		});
		await expect(
			matchResponse(
				new Response(JSON.stringify({ code: "error.invalid_input", message: "invalid" }), {
					status: 400,
					headers: { "content-type": "application/problem+json" },
				}),
				binding,
				registry,
			),
		).resolves.toEqual({
			kind: "error",
			name: "invalid_input",
			problem: { code: "error.invalid_input", message: "invalid" },
		});
		await expect(
			matchResponse(new Response("found", { status: 200, headers: { "content-type": "text/plain" } }), binding, registry),
		).resolves.toEqual({ kind: "result", name: "found", value: "found" });
		await expect(
			matchResponse(new Response('"snapshot"', { status: 200, headers: { "content-type": "application/json" } }), binding, registry),
		).resolves.toEqual({ kind: "result", name: "snapshot", value: "snapshot" });
		await expect(
			matchResponse(new Response("ambiguous", { status: 200, headers: { "content-type": "text/plain" } }), {
				...binding,
				responses: binding.responses.filter((candidate) => candidate.status === 200).map((candidate) => ({
					...candidate,
					body: { codec: "text", producedMediaTypes: ["text/plain"], path: [], value: { kind: "primitive", name: "string" } },
				})),
			}, registry),
		).rejects.toMatchObject({ code: "contract_violation", message: "response body contradicts the contract" });
		await expect(matchResponse(new Response(null, { status: 204 }), binding, registry)).rejects.toMatchObject({
			code: "contract_violation",
			message: "unexpected response 204",
		});
	});

	test("swallows only contract violations while matching cloned candidates", async () => {
		const binding: BindingCall = {
			address: "test/binding/system",
			method: "GET",
			path: "/system",
			responseLimitBytes: 1024,
			responses: [
				{
					status: 500,
					role: "failure",
					kind: "failure",
					name: "internal",
					problemCode: "system.internal",
					throwOnMatch: true,
					body: { codec: "problem_json", producedMediaTypes: ["application/problem+json"], path: [], value: { kind: "primitive", name: "problem" } },
				},
			],
		};
		await expect(
			matchResponse(
				new Response(JSON.stringify({ code: "system.internal", message: "boom" }), {
					status: 500,
					headers: { "content-type": "application/problem+json" },
				}),
				binding,
				registry,
			),
		).rejects.toMatchObject({ code: "server", message: "server returned system.internal" });
		const cancelled = new ClientError("cancelled", "test/binding/system", "request cancelled");
		const originalClone = Response.prototype.clone;
		Response.prototype.clone = () => {
			throw cancelled;
		};
		try {
			await expect(matchResponse(new Response(null, { status: 500 }), binding, registry)).rejects.toBe(cancelled);
		} finally {
			Response.prototype.clone = originalClone;
		}
	});

	test("returns declared transport failures and does not retry by default", async () => {
		let requests = 0;
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			fetch: async () => {
				requests++;
				return new Response(JSON.stringify({ code: "transport.invalid_request", message: "invalid" }), {
					status: 400,
					headers: { "content-type": "application/problem+json" },
				});
			},
		});
		await expect(client.processScene({ sceneId: "scene-1" })).resolves.toEqual({
			kind: "failure",
			name: "invalid_request",
			problem: { code: "transport.invalid_request", message: "invalid" },
		});
		expect(requests).toBe(1);
	});

	test("forwards keepalive only when a call asks for it", async () => {
		const inits: RequestInit[] = [];
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			fetch: async (_input, init) => {
				inits.push(init ?? {});
				return new Response(JSON.stringify({ code: "transport.invalid_request", message: "invalid" }), {
					status: 400,
					headers: { "content-type": "application/problem+json" },
				});
			},
		});
		await client.processScene({ sceneId: "scene-1" }, { keepalive: true });
		await client.processScene({ sceneId: "scene-1" });
		expect(inits.map((init) => init.keepalive)).toEqual([true, undefined]);
		expect("keepalive" in inits[1]!).toBe(false);
		await expect(
			client.processScene({ sceneId: "scene-1" }, { keepalive: "yes" as unknown as boolean }),
		).rejects.toMatchObject({ code: "invalid_options" });
		expect(inits).toHaveLength(2);
	});

	test("performs no fetch for an already-cancelled call", async () => {
		let requested = false;
		const controller = new AbortController();
		controller.abort();
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			fetch: async () => {
				requested = true;
				return new Response();
			},
		});
		await expect(client.processScene({ sceneId: "scene-1" }, { signal: controller.signal })).rejects.toMatchObject({ code: "cancelled" });
		expect(requested).toBe(false);
	});

	test("generates the provider-neutral assistant surface and exact request envelope", async () => {
		let request: Request | undefined;
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			fetch: async (input, init) => {
				request = new Request(input, init);
				return new Response(JSON.stringify({ conversation_id: "conv1_abcd", run_id: "run_11111111111111111111111111111111", events_url: "/assistants/support/v1/conversations/conv1_abcd/events" }), { headers: { "content-type": "application/json; charset=utf-8" } });
			},
		});
		const created = await client.assistants.support.createConversation({ message: "hello" });
		expect(created).toEqual({ conversationId: "conv1_abcd", runId: "run_11111111111111111111111111111111", eventsUrl: "/assistants/support/v1/conversations/conv1_abcd/events" });
		expect(request?.url).toBe("https://example.test/assistants/support/v1/conversations");
		expect(await request?.json()).toEqual({ message: { role: "user", content: "hello" } });
	});

	test("streams strict events, reconnects from the cursor, and suppresses duplicates", async () => {
		const runID = "run_11111111111111111111111111111111";
		const event = (sequence: number) => JSON.stringify({ type: sequence === 1 ? "assistant.run.started" : "assistant.run.completed", assistant: "support", conversation_id: "conv1_abcd", run_id: runID, sequence, occurred_at: "2026-08-04T00:00:00Z", data: { state: sequence === 1 ? "started" : "completed" } });
		let calls = 0;
		const urls: string[] = [];
		const controller = new AbortController();
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			fetch: async (input) => {
				urls.push(String(input));
				calls++;
				const source = calls === 1 ? `${event(1)}\n${event(1)}\n` : `${event(2)}\n`;
				return new Response(new ReadableStream({ start(stream) { const encoded = new TextEncoder().encode(source); stream.enqueue(encoded.slice(0, Math.max(1, Math.floor(encoded.length / 2)))); stream.enqueue(encoded.slice(Math.max(1, Math.floor(encoded.length / 2)))); stream.close(); } }), { headers: { "content-type": "application/x-ndjson; charset=utf-8" } });
			},
		});
		const received: number[] = [];
		await expect((async () => {
			for await (const item of client.assistants.support.streamEvents("conv1_abcd", { signal: controller.signal })) {
				received.push(item.sequence);
				if (received.length === 2) controller.abort();
			}
		})()).rejects.toMatchObject({ code: "cancelled" });
		expect(received).toEqual([1, 2]);
		expect(urls[0]).toBe("https://example.test/assistants/support/v1/conversations/conv1_abcd/events?after=0");
		expect(urls[1]).toBe("https://example.test/assistants/support/v1/conversations/conv1_abcd/events?after=1");
	});

	test("joins assistant reconnects onto a path-mode /api base", async () => {
		const runID = "run_11111111111111111111111111111111";
		const event = (sequence: number) => JSON.stringify({ type: sequence === 1 ? "assistant.run.started" : "assistant.run.completed", assistant: "support", conversation_id: "conv1_abcd", run_id: runID, sequence, occurred_at: "2026-08-04T00:00:00Z", data: { state: sequence === 1 ? "started" : "completed" } });
		let calls = 0;
		const urls: string[] = [];
		const controller = new AbortController();
		const client = new PublicApiClient({
			baseUrl: "https://example.test/api" as URLString,
			fetch: async (input) => {
				urls.push(String(input));
				calls++;
				const source = calls === 1 ? `${event(1)}\n` : `${event(2)}\n`;
				return new Response(source, { headers: { "content-type": "application/x-ndjson; charset=utf-8" } });
			},
		});
		const received: number[] = [];
		await expect((async () => {
			for await (const item of client.assistants.support.streamEvents("conv1_abcd", { signal: controller.signal })) {
				received.push(item.sequence);
				if (received.length === 2) controller.abort();
			}
		})()).rejects.toMatchObject({ code: "cancelled" });
		expect(received).toEqual([1, 2]);
		expect(urls[0]).toBe("https://example.test/api/assistants/support/v1/conversations/conv1_abcd/events?after=0");
		expect(urls[1]).toBe("https://example.test/api/assistants/support/v1/conversations/conv1_abcd/events?after=1");
	});

	test("retries an event stream whose 200 response omitted Content-Type", async () => {
		const runID = "run_11111111111111111111111111111111";
		const event = JSON.stringify({ type: "assistant.run.completed", assistant: "support", conversation_id: "conv1_abcd", run_id: runID, sequence: 1, occurred_at: "2026-08-04T00:00:00Z", data: { state: "completed" } });
		let calls = 0;
		const urls: string[] = [];
		const controller = new AbortController();
		const client = new PublicApiClient({
			baseUrl: "https://example.test/api" as URLString,
			fetch: async (input) => {
				urls.push(String(input));
				calls++;
				if (calls === 1) return new Response("", { status: 200, headers: {} });
				return new Response(`${event}\n`, { headers: { "content-type": "application/x-ndjson" } });
			},
		});
		const received: number[] = [];
		await expect((async () => {
			for await (const item of client.assistants.support.streamEvents("conv1_abcd", { signal: controller.signal })) {
				received.push(item.sequence);
				controller.abort();
			}
		})()).rejects.toMatchObject({ code: "cancelled" });
		expect(received).toEqual([1]);
		expect(urls).toEqual([
			"https://example.test/api/assistants/support/v1/conversations/conv1_abcd/events?after=0",
			"https://example.test/api/assistants/support/v1/conversations/conv1_abcd/events?after=0",
		]);
	});

	test("rejects malformed UTF-8 in an assistant event stream", async () => {
		const controller = new AbortController();
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			fetch: async () => new Response(new Uint8Array([0xff, 0x0a]), { headers: { "content-type": "application/x-ndjson" } }),
		});
		await expect((async () => {
			for await (const _item of client.assistants.support.streamEvents("conv1_abcd", { signal: controller.signal })) {
				controller.abort();
			}
		})()).rejects.toMatchObject({ code: "contract_violation" });
	});

	test("resolves async authorization per attempt and retries once after 401 in streamEvents, resolveApproval, and cancelRun", async () => {
		const runID = "run_11111111111111111111111111111111";
		const approvalID = "appr1_abcd";
		let version = 1;
		const refreshFlags: boolean[] = [];
		const sentHeaders: string[] = [];
		let streamCalls = 0;
		let approvalCalls = 0;
		let cancelCalls = 0;
		const controller = new AbortController();
		const event = (sequence: number) => JSON.stringify({
			type: sequence === 1 ? "assistant.run.started" : "assistant.run.completed",
			assistant: "support",
			conversation_id: "conv1_abcd",
			run_id: runID,
			sequence,
			occurred_at: "2026-08-04T00:00:00Z",
			data: { state: sequence === 1 ? "started" : "completed" },
		});
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			authentication: {
				authorization: async (options) => {
					const forceRefresh = options?.forceRefresh === true;
					refreshFlags.push(forceRefresh);
					if (forceRefresh) version++;
					return `Bearer token-${version}`;
				},
			},
			fetch: async (input, init) => {
				const url = String(input);
				const auth = new Headers(init?.headers).get("authorization") ?? "";
				sentHeaders.push(`${init?.method ?? "GET"} ${new URL(url).pathname} ${auth}`);
				if (url.includes("/events")) {
					streamCalls++;
					if (streamCalls === 1) return new Response(`${event(1)}\n`, { headers: { "content-type": "application/x-ndjson" } });
					if (streamCalls === 2) return new Response(JSON.stringify({ code: "unauthenticated", message: "expired" }), { status: 401, headers: { "content-type": "application/json" } });
					return new Response(`${event(2)}\n`, { headers: { "content-type": "application/x-ndjson" } });
				}
				if (url.includes("/approvals/")) {
					approvalCalls++;
					if (approvalCalls === 1) return new Response(JSON.stringify({ code: "unauthenticated", message: "expired" }), { status: 401, headers: { "content-type": "application/json" } });
					return new Response(JSON.stringify({ approval_id: approvalID, decision: "approve" }), { headers: { "content-type": "application/json" } });
				}
				if (url.includes("/cancel")) {
					cancelCalls++;
					if (cancelCalls === 1) return new Response(JSON.stringify({ code: "unauthenticated", message: "expired" }), { status: 401, headers: { "content-type": "application/json" } });
					return new Response(JSON.stringify({ run_id: runID, state: "cancelled" }), { headers: { "content-type": "application/json" } });
				}
				throw new Error(`unexpected request ${url}`);
			},
		});

		const received: number[] = [];
		await expect((async () => {
			for await (const item of client.assistants.support.streamEvents("conv1_abcd", { signal: controller.signal })) {
				received.push(item.sequence);
				if (item.sequence === 2) controller.abort();
			}
		})()).rejects.toMatchObject({ code: "cancelled" });
		expect(received).toEqual([1, 2]);

		await client.assistants.support.resolveApproval("conv1_abcd", approvalID, "approve");
		await client.assistants.support.cancelRun("conv1_abcd", runID);

		expect(refreshFlags).toEqual([false, false, true, false, true, false, true]);
		expect(sentHeaders).toEqual([
			"GET /assistants/support/v1/conversations/conv1_abcd/events Bearer token-1",
			"GET /assistants/support/v1/conversations/conv1_abcd/events Bearer token-1",
			"GET /assistants/support/v1/conversations/conv1_abcd/events Bearer token-2",
			`POST /assistants/support/v1/conversations/conv1_abcd/approvals/${approvalID} Bearer token-2`,
			`POST /assistants/support/v1/conversations/conv1_abcd/approvals/${approvalID} Bearer token-3`,
			`POST /assistants/support/v1/conversations/conv1_abcd/runs/${runID}/cancel Bearer token-3`,
			`POST /assistants/support/v1/conversations/conv1_abcd/runs/${runID}/cancel Bearer token-4`,
		]);
	});

	test("stops streamEvents after one failed 401 refresh instead of looping", async () => {
		let calls = 0;
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			authentication: { authorization: async ({ forceRefresh } = {}) => forceRefresh ? "Bearer refreshed" : "Bearer expired" },
			fetch: async () => {
				calls++;
				return new Response(JSON.stringify({ code: "unavailable", message: "token rejected" }), { status: 401, headers: { "content-type": "application/json" } });
			},
		});
		await expect((async () => {
			for await (const _item of client.assistants.support.streamEvents("conv1_abcd")) {
				// never reached
			}
		})()).rejects.toMatchObject({ code: "unauthenticated", message: "token rejected" });
		expect(calls).toBe(2);

		let providerCalls = 0;
		const failingProviderClient = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			authentication: {
				authorization: async ({ forceRefresh } = {}) => {
					providerCalls++;
					if (forceRefresh) throw new ClientError("network", "auth", "refresh offline");
					return "Bearer expired";
				},
			},
			fetch: async () => new Response("unauthorized", { status: 401 }),
		});
		await expect((async () => {
			for await (const _item of failingProviderClient.assistants.support.streamEvents("conv1_abcd")) {
				// never reached
			}
		})()).rejects.toMatchObject({ code: "unauthenticated" });
		expect(providerCalls).toBe(2);
	});

	test("aborts streamEvents while awaiting a stalled authorization provider", async () => {
		const controller = new AbortController();
		let fetchCalls = 0;
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			authentication: { authorization: () => new Promise<string>(() => {}) },
			fetch: async () => {
				fetchCalls++;
				return new Response("", { status: 200 });
			},
		});
		const pending = (async () => {
			for await (const _item of client.assistants.support.streamEvents("conv1_abcd", { signal: controller.signal })) {
				// never reached
			}
		})();
		controller.abort();
		await expect(pending).rejects.toMatchObject({ code: "cancelled" });
		expect(fetchCalls).toBe(0);
	});

	test("rejects non-ByteString and NUL authorization headers as terminal invalid_options before fetch", async () => {
		for (const bad of ["Bearer ač", "Bearer a\u0000b"]) {
			let fetchCalls = 0;
			const client = new PublicApiClient({
				baseUrl: "https://example.test" as URLString,
				authentication: { authorization: async () => bad },
				fetch: async () => {
					fetchCalls++;
					return new Response("", { status: 200 });
				},
			});
			await expect((async () => {
				for await (const _item of client.assistants.support.streamEvents("conv1_abcd")) {
					// never reached
				}
			})()).rejects.toMatchObject({ code: "invalid_options" });
			expect(fetchCalls).toBe(0);
		}
	});

	test("decodes assistant.capability.completed and assistant.capability.failed distinctly and rejects mismatched states", async () => {
		const runID = "run_11111111111111111111111111111111";
		const controller = new AbortController();
		const lines = [
			JSON.stringify({ type: "assistant.capability.completed", assistant: "support", conversation_id: "conv1_abcd", run_id: runID, sequence: 1, occurred_at: "2026-08-04T00:00:00Z", data: { capability: "house__process_scene", state: "completed" } }),
			JSON.stringify({ type: "assistant.capability.failed", assistant: "support", conversation_id: "conv1_abcd", run_id: runID, sequence: 2, occurred_at: "2026-08-04T00:00:01Z", data: { capability: "house__register_scene", state: "failed" } }),
		];
		const client = new PublicApiClient({
			baseUrl: "https://example.test" as URLString,
			fetch: async () => new Response(`${lines.join("\n")}\n`, { headers: { "content-type": "application/x-ndjson" } }),
		});
		const seen: Array<{ type: string; state: string; capability: string }> = [];
		await expect((async () => {
			for await (const item of client.assistants.support.streamEvents("conv1_abcd", { signal: controller.signal })) {
				if (item.type === "assistant.capability.completed" || item.type === "assistant.capability.failed") {
					seen.push({ type: item.type, state: item.data.state, capability: item.data.capability });
				}
				if (item.sequence === 2) controller.abort();
			}
		})()).rejects.toMatchObject({ code: "cancelled" });
		expect(seen).toEqual([
			{ type: "assistant.capability.completed", state: "completed", capability: "house__process_scene" },
			{ type: "assistant.capability.failed", state: "failed", capability: "house__register_scene" },
		]);

		for (const bad of [
			JSON.stringify({ type: "assistant.capability.completed", assistant: "support", conversation_id: "conv1_abcd", run_id: runID, sequence: 1, occurred_at: "2026-08-04T00:00:00Z", data: { capability: "house__register_scene", state: "failed" } }),
			JSON.stringify({ type: "assistant.capability.failed", assistant: "support", conversation_id: "conv1_abcd", run_id: runID, sequence: 1, occurred_at: "2026-08-04T00:00:00Z", data: { capability: "house__register_scene", state: "completed" } }),
		]) {
			const invalidClient = new PublicApiClient({
				baseUrl: "https://example.test" as URLString,
				fetch: async () => new Response(`${bad}\n`, { headers: { "content-type": "application/x-ndjson" } }),
			});
			await expect((async () => {
				for await (const _item of invalidClient.assistants.support.streamEvents("conv1_abcd")) {
					// never reached
				}
			})()).rejects.toMatchObject({ code: "contract_violation" });
		}
	});

});


test("connection domain problems decode as operation errors with their actual codes", async () => {
  const binding: BindingCall = {
    address: "std_auth/binding/connection_start_public_api_http",
    method: "POST", path: "/auth/connections/{provider}/start",
    responses: [
      { status: 400, role: "failure", kind: "failure", name: "invalid_request", problemCode: "transport.invalid_request", body: { codec: "problem_json", producedMediaTypes: ["application/problem+json"], path: [], value: { kind: "primitive", name: "problem" } } },
      ...([[400, "invalid_request"], [401, "unauthenticated"], [403, "forbidden"], [500, "internal"], [503, "unavailable"]] as const).map(([status, name]) => ({
        status, role: "completion" as const, kind: "error" as const, name,
        body: { codec: "problem_json" as const, producedMediaTypes: ["application/json"], path: [], value: { kind: "primitive" as const, name: "problem" as const } },
      })),
    ],
  };
  for (const [status, code, name] of [
    [400, "connection_not_configured", "invalid_request"],
    [400, "connection_scope_missing", "invalid_request"],
    [400, "invalid_argument", "invalid_request"],
    [401, "unauthenticated", "unauthenticated"],
    [403, "permission_denied", "forbidden"],
    [500, "internal", "internal"],
    [503, "connection_unavailable", "unavailable"],
    [503, "connection_configuration", "unavailable"],
  ] as const) {
    const problem = { code, message: "sanitized connection failure" };
    await expect(matchResponse(new Response(JSON.stringify(problem), { status, headers: { "content-type": "application/json" } }), binding, registry)).resolves.toEqual({ kind: "error", name, problem });
  }
});
