// Code generated for the application. DO NOT EDIT.
import type {
  DateString,
  DateTimeString,
  DecimalString,
  DurationString,
  ExactJsonValue,
  JsonNumber,
  JsonValue,
  Problem,
  RelativePathString,
  URLString,
  UUIDString,
} from "./types.js";

export class ClientError extends Error {
  traceId?: string;
  constructor(
    readonly code: string,
    readonly bindingAddress: string,
    message: string,
    readonly cause?: unknown,
  ) {
    super(message);
    this.name = "ClientError";
  }

  toJSON(): Readonly<{ name: string; code: string; bindingAddress: string; message: string; traceId?: string }> {
    return Object.freeze({ name: this.name, code: this.code, bindingAddress: this.bindingAddress, message: this.message, ...(this.traceId ? { traceId: this.traceId } : {}) });
  }
}

export class ProblemError extends Error {
  readonly outcomeKind: "error" | "failure";
  readonly outcomeName: string;
  readonly problem: Problem;
  readonly code: string;
  readonly path?: string;
  constructor(
    outcomeKind: "error" | "failure",
    outcomeName: string,
    problem: Problem,
    message?: string,
  ) {
    super(message ?? (problem.message || problem.code || outcomeName));
    this.name = "ProblemError";
    this.outcomeKind = outcomeKind;
    this.outcomeName = outcomeName;
    this.problem = Object.freeze({ ...problem });
    this.code = problem.code || outcomeName;
    if (problem.path !== undefined) this.path = problem.path;
  }

  toJSON(): Readonly<{ name: string; outcomeKind: "error" | "failure"; outcomeName: string; code: string; message: string; path?: string }> {
    return Object.freeze({
      name: this.name,
      outcomeKind: this.outcomeKind,
      outcomeName: this.outcomeName,
      code: this.code,
      message: this.message,
      ...(this.path !== undefined ? { path: this.path } : {}),
    });
  }
}

export function isProblemError(error: unknown): error is ProblemError {
  return error instanceof ProblemError;
}

export type OutcomeValue<T> =
  T extends { readonly kind: "result"; readonly value: infer V } ? V :
  T extends { readonly kind: "result"; readonly events: infer E } ? E :
  T extends { readonly kind: "enqueue"; readonly receipt: infer R } ? R :
  never;

export function unwrap<T extends { readonly kind: string; readonly name: string }>(outcome: T): OutcomeValue<T> {
  if (outcome.kind === "result") {
    if ("value" in outcome) return outcome.value as OutcomeValue<T>;
    if ("events" in outcome) return outcome.events as OutcomeValue<T>;
  }
  if (outcome.kind === "enqueue" && "receipt" in outcome) {
    return outcome.receipt as OutcomeValue<T>;
  }
  const raw = "problem" in outcome ? outcome.problem : undefined;
  const problem: Problem = typeof raw === "object" && raw !== null && typeof (raw as { code?: unknown }).code === "string" && typeof (raw as { message?: unknown }).message === "string"
    ? (typeof (raw as { path?: unknown }).path === "string"
        ? { code: (raw as { code: string }).code, message: (raw as { message: string }).message, path: (raw as { path: string }).path }
        : { code: (raw as { code: string }).code, message: (raw as { message: string }).message })
    : { code: outcome.name, message: outcome.name };
  throw new ProblemError(outcome.kind === "failure" ? "failure" : "error", outcome.name, problem);
}

/** Framework request lifecycle. It contains identities and timings, never bodies or credentials. */
export interface ClientTraceEvent {
  readonly callId: string;
  readonly bindingAddress: string;
  readonly phase: "start" | "attempt" | "response" | "attempt_error" | "complete";
  readonly elapsedMs: number;
  readonly attempt: number;
  readonly traceId?: string;
  readonly status?: number;
  readonly outcome?: "success" | "failure" | "error" | "cancelled";
  readonly errorCode?: string;
}
export type ClientTraceObserver = (event: ClientTraceEvent) => void;

export interface CallOptions {
  readonly signal?: AbortSignal;
  readonly headers?: Readonly<Record<string, string>>;
  /** Let the request outlive the page, e.g. a final upload on pagehide. Browsers cap in-flight keepalive bodies at 64 KiB. */
  readonly keepalive?: boolean;
}

export interface AuthorizationRequestOptions {
  readonly forceRefresh?: boolean;
  readonly signal?: AbortSignal;
}

export type AuthorizationProvider = (
  options?: AuthorizationRequestOptions,
) => string | undefined | Promise<string | undefined>;

export interface AuthenticationOptions {
  readonly authorization?: string | AuthorizationProvider;
  readonly credentials?: RequestCredentials;
}




export interface MultipartPartDescriptor {
  readonly name: string;
  readonly property: string;
  readonly kind: "text" | "bytes" | "file";
  readonly mediaTypes: readonly string[];
  readonly maxBytes: number;
  readonly multiple: boolean;
  readonly optional: boolean;
  readonly retainFilename: boolean;
  readonly value: TypeDescriptor;
  readonly fileProperties?: Readonly<{ bytes: string; filename: string; mediaType: string }>;
}

export interface MultipartBodyDescriptor {
  readonly value: TypeDescriptor;
  readonly parts: readonly MultipartPartDescriptor[];
  readonly maxParts: number;
  readonly maxBytes: number;
}


export type TypeDescriptor =
  | { readonly kind: "primitive"; readonly name: string }
  | { readonly kind: "named"; readonly name: string }
  | { readonly kind: "optional"; readonly value: TypeDescriptor }
  | { readonly kind: "nullable"; readonly value: TypeDescriptor }
  | { readonly kind: "list"; readonly value: TypeDescriptor }
  | { readonly kind: "set"; readonly value: TypeDescriptor }
  | { readonly kind: "map"; readonly value: TypeDescriptor }
  | { readonly kind: "tuple"; readonly values: readonly TypeDescriptor[] }
  | {
      readonly kind: "record";
      readonly fields: readonly FieldDescriptor[];
      readonly preserveUnknown: boolean;
    }
  | { readonly kind: "enum"; readonly values: readonly string[]; readonly open: boolean }
  | {
      readonly kind: "union";
      readonly discriminator: string;
      readonly variants: Readonly<Record<string, TypeDescriptor>>;
      readonly open: boolean;
    };

export interface FieldDescriptor {
  readonly property: string;
  readonly wire: string;
  readonly value: TypeDescriptor;
  readonly optional: boolean;
  readonly constraints?: ConstraintDescriptor;
}

export interface ConstraintDescriptor {
  readonly minimum?: string;
  readonly maximum?: string;
  readonly min_length?: number | string;
  readonly max_length?: number | string;
  readonly pattern?: string;
  readonly format?: string;
  readonly min_items?: number | string;
  readonly max_items?: number | string;
  readonly unique_items?: boolean;
  readonly sensitive?: boolean;
  readonly immutable?: boolean;
  readonly deprecated?: unknown;
}


export type TypeRegistry = Readonly<Record<string, TypeDescriptor>>;

export interface InvokeTransport {
  readonly onTrace?: ClientTraceObserver;
  readonly baseUrl: string;
  readonly fetch: (...args: Parameters<typeof globalThis.fetch>) => ReturnType<typeof globalThis.fetch>;
  readonly headers: Readonly<Record<string, string>>;
  readonly authentication?: AuthenticationOptions;

}

export interface BindingFieldMapping {
  readonly name: string;
  readonly property: string;
  readonly value: TypeDescriptor;
}


export interface BindingQueryMapping extends BindingFieldMapping {
  readonly encoding: string;
}



export interface BindingHeaderMapping extends BindingFieldMapping {
  readonly encoding: string;
}


export interface BindingRequestBody {
  readonly codec: string;
  readonly value: TypeDescriptor;
  readonly contentType?: string;
  readonly property?: string;
  readonly select?: readonly string[];

  readonly multipart?: MultipartBodyDescriptor;

}

export interface BindingResponseBody {
  readonly codec: string;
  readonly producedMediaTypes: readonly string[];
  readonly path: readonly string[];
  readonly value: TypeDescriptor;
}


export interface BindingResponseHeader {
  readonly name: string;
  readonly encoding: string;
  readonly path: readonly string[];
  readonly value: TypeDescriptor;
}



export interface BindingResponseCookie {
  readonly name: string;
  readonly path: readonly string[];
  readonly value: TypeDescriptor;
}


export interface BindingResponseCase {
  readonly status: number;
  readonly role: "failure" | "completion";
  readonly kind: "result" | "error" | "failure" | "enqueue";
  readonly name: string;
  readonly problemCode?: string;
  readonly throwOnMatch?: boolean;
  readonly body?: BindingResponseBody;

  readonly headers?: readonly BindingResponseHeader[];


  readonly cookies?: readonly BindingResponseCookie[];

}

export interface BindingCall {
  readonly address: string;
  readonly method: string;
  readonly path: string;
  readonly pathParameters?: readonly BindingFieldMapping[];
  readonly pathTail?: BindingFieldMapping;

  readonly query?: readonly BindingQueryMapping[];


  readonly headers?: readonly BindingHeaderMapping[];


  readonly cookies?: readonly BindingFieldMapping[];

  readonly body?: BindingRequestBody;

  readonly responseLimitBytes: number;
  readonly responses: readonly BindingResponseCase[];
}

const jsonNumbers = new WeakSet<object>();
const forbiddenObjectKeys = new Set(["__proto__", "prototype", "constructor"]);
const frameworkHeaders = new Set([
  "authorization",
  "connection",
  "content-length",
  "content-type",
  "cookie",
  "forwarded",
  "host",
  "traceparent",
  "tracestate",
]);

export function jsonNumber(coefficient: string, scale: number): JsonNumber {
  const normalized = normalizeJsonNumber(coefficient, scale);
  const value = Object.freeze({ coefficient: normalized.coefficient, scale: normalized.scale }) as JsonNumber;
  jsonNumbers.add(value as object);
  return value;
}

export function isJsonNumber(value: unknown): value is JsonNumber {
  return typeof value === "object" && value !== null && jsonNumbers.has(value);
}

export function freezeMetadata<T>(value: T): Readonly<T> {
  if (typeof value !== "object" || value === null || Object.isFrozen(value)) return value as Readonly<T>;
  for (const item of Object.values(value)) freezeMetadata(item);
  return Object.freeze(value);
}

export function decimal(value: string): DecimalString {
  encodePrimitive(value, "decimal", "$.");
  return value as DecimalString;
}

export function uuid(value: string): UUIDString {
  encodePrimitive(value, "uuid", "$.");
  return value as UUIDString;
}

export function date(value: string): DateString {
  encodePrimitive(value, "date", "$.");
  return value as DateString;
}

export function dateTime(value: string): DateTimeString {
  encodePrimitive(value, "datetime", "$.");
  return value as DateTimeString;
}

export function duration(value: string): DurationString {
  encodePrimitive(value, "duration", "$.");
  return value as DurationString;
}

export function url(value: string): URLString {
  encodePrimitive(value, "url", "$.");
  return value as URLString;
}

export function relativePath(value: string): RelativePathString {
  encodePrimitive(value, "relative_path", "$.");
  return value as RelativePathString;
}

export function parseExactJSON(source: string): ExactJsonValue {
  let offset = 0;
  const stringSpecial = /["\\\u0000-\u001f\ud800-\udfff]/g;
  const numberToken = /-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?/y;
  const whitespace = () => {
    while (offset < source.length) {
      const code = source.charCodeAt(offset);
      if (code !== 32 && code !== 9 && code !== 10 && code !== 13) break;
      offset++;
    }
  };
  const fail = (message: string): never => {
    throw new ClientError("contract_violation", "", message);
  };
  const parseString = (): string => {
    const start = offset;
    stringSpecial.lastIndex = start + 1;
    const special = stringSpecial.exec(source);
    if (special !== null && special[0] === '"') {
      offset = special.index + 1;
      return source.slice(start + 1, special.index);
    }
    offset++;
    let escaped = false;
    while (offset < source.length) {
      const character = source[offset] ?? "";
      if (!escaped && character === '"') {
        offset++;
        let value: string;
        try {
          value = JSON.parse(source.slice(start, offset)) as string;
        } catch {
          return fail("invalid JSON string");
        }
        assertUnicodeScalarString(value);
        return value;
      }
      if (!escaped && character.charCodeAt(0) < 0x20) return fail("invalid JSON string");
      escaped = !escaped && character === "\\";
      if (character !== "\\") escaped = false;
      offset++;
    }
    return fail("unterminated JSON string");
  };
  const parseValue = (): ExactJsonValue => {
    whitespace();
    const character = source[offset];
    if (character === '"') return parseString();
    if (character === "[") {
      offset++;
      const values: ExactJsonValue[] = [];
      whitespace();
      if (source[offset] === "]") {
        offset++;
        return Object.freeze(values);
      }
      while (true) {
        values.push(parseValue());
        whitespace();
        if (source[offset] === "]") {
          offset++;
          return Object.freeze(values);
        }
        if (source[offset] !== ",") return fail("invalid JSON array");
        offset++;
      }
    }
    if (character === "{") {
      offset++;
      const value = Object.create(null) as Record<string, ExactJsonValue>;
      const names = new Set<string>();
      whitespace();
      if (source[offset] === "}") {
        offset++;
        return Object.freeze(value);
      }
      while (true) {
        whitespace();
        if (source[offset] !== '"') return fail("invalid JSON object member");
        const name = parseString();
        if (names.has(name)) return fail("duplicate object member");
        assertSafeKey(name);
        names.add(name);
        whitespace();
        if (source[offset] !== ":") return fail("invalid JSON object member");
        offset++;
        value[name] = parseValue();
        whitespace();
        if (source[offset] === "}") {
          offset++;
          return Object.freeze(value);
        }
        if (source[offset] !== ",") return fail("invalid JSON object");
        offset++;
      }
    }
    if (character === "t" && source.startsWith("true", offset)) {
      offset += 4;
      return true;
    }
    if (character === "f" && source.startsWith("false", offset)) {
      offset += 5;
      return false;
    }
    if (character === "n" && source.startsWith("null", offset)) {
      offset += 4;
      return null;
    }
    numberToken.lastIndex = offset;
    const match = numberToken.exec(source);
    if (match === null) return fail("invalid JSON value");
    offset += match[0].length;
    return jsonNumberFromToken(match[0]);
  };
  if (source.charCodeAt(0) === 0xfeff) fail("JSON byte-order mark is forbidden");
  const value = parseValue();
  whitespace();
  if (offset !== source.length) fail("trailing bytes after JSON value");
  return value;
}

export function encodeJSON(value: JsonValue | ExactJsonValue): string {
  return encodePlainJSON(value, "$");
}

export function toPlainJson(value: ExactJsonValue): JsonValue {
  return toPlainJsonValue(value, "$");
}

export function encodeTypedJSON(value: unknown, descriptor: TypeDescriptor, registry: TypeRegistry): string {
  return encodeTypedValue(value, descriptor, registry, "$", new Set());
}

export function encodeRequestBody(
  value: unknown,
  codec: string,
  descriptor: TypeDescriptor,
  registry: TypeRegistry,
): BodyInit {
  if (codec === "json" || codec === "problem_json") return encodeTypedJSON(value, descriptor, registry);
  if (codec === "text") {
    if (typeof value !== "string") invalid("$", "text body requires a string");
    assertUnicodeScalarString(value);
    return value;
  }
  if (codec === "bytes") {
    if (!(value instanceof Uint8Array)) invalid("$", "bytes body requires Uint8Array");
    return ownedArrayBuffer(value);
  }
  const resolved = resolveDescriptor(descriptor, registry, new Set());
  if (resolved.kind !== "record" || !isObject(value)) invalid("$", `${codec} body requires a record`);
  if (codec === "form") {
    const form = new URLSearchParams();
    for (const field of resolved.fields) {
      const item = value[field.property];
      if (item === undefined && field.optional) continue;
      validateConstraints(item, field.constraints, field.value, registry, `$.${field.property}`);
      const collection = orderedHTTPItems(item, field.value, registry, `$.${field.property}`);
      for (const entry of collection.items) form.append(field.wire, encodeHTTPValue(entry, collection.itemDescriptor, registry));
    }
    return form;
  }

  if (codec === "multipart") invalid("$", "multipart requires a declared part schema");

  invalid("$", "unsupported request body codec");
}


export function encodeMultipartRequestBody(
  value: unknown,
  descriptor: MultipartBodyDescriptor,
  registry: TypeRegistry,
): Readonly<{ body: ArrayBuffer; contentType: string }> {
  if (!isObject(value) || Array.isArray(value)) invalid("$", "multipart body requires a record");
  encodeTypedValue(value, descriptor.value, registry, "$", new Set());
  if (!Number.isSafeInteger(descriptor.maxParts) || descriptor.maxParts <= 0) invalid("$", "invalid multipart part limit");
  if (!Number.isSafeInteger(descriptor.maxBytes) || descriptor.maxBytes <= 0) invalid("$", "invalid multipart body limit");
  const encoder = new TextEncoder();
  const encodedParts: Array<Readonly<{ header: string; bytes: Uint8Array }>> = [];
  for (const part of descriptor.parts) {
    const item = value[part.property];
    if (item === undefined) {
      if (part.optional) continue;
      invalid(`$.${part.property}`, `missing multipart part ${part.name}`);
    }
    const collection = orderedHTTPItems(item, part.value, registry, `$.${part.property}`);
    if (collection.collection !== part.multiple) invalid(`$.${part.property}`, "multipart multiplicity contradicts the contract");
    if (collection.items.length === 0 && !part.optional) invalid(`$.${part.property}`, "required multipart collection is empty");
    for (const entry of collection.items) {
      let bytes: Uint8Array;
      let filename: string | undefined;
      let contentType: string;
      if (part.kind === "text") {
        bytes = encoder.encode(encodeHTTPValue(entry, collection.itemDescriptor, registry));
        contentType = selectMultipartMediaType(part.mediaTypes, "text/plain");
      } else if (part.kind === "bytes") {
        if (!(entry instanceof Uint8Array)) invalid(`$.${part.property}`, "multipart byte part requires Uint8Array");
        bytes = new Uint8Array(entry);
        contentType = selectMultipartMediaType(part.mediaTypes, "application/octet-stream");
      } else {
        if (part.retainFilename) {
          if (!isObject(entry) || Array.isArray(entry) || part.fileProperties === undefined) invalid(`$.${part.property}`, "multipart file metadata is invalid");
          const rawBytes = entry[part.fileProperties.bytes];
          const rawFilename = entry[part.fileProperties.filename];
          const rawMediaType = entry[part.fileProperties.mediaType];
          if (!(rawBytes instanceof Uint8Array) || typeof rawFilename !== "string" || rawFilename === "" || typeof rawMediaType !== "string") invalid(`$.${part.property}`, "multipart file metadata is invalid");
          bytes = new Uint8Array(rawBytes);
          filename = rawFilename;
          contentType = canonicalMultipartMediaType(rawMediaType, part.mediaTypes);
        } else {
          if (!(entry instanceof Uint8Array)) invalid(`$.${part.property}`, "multipart file part requires Uint8Array");
          bytes = new Uint8Array(entry);
          filename = "blob";
          contentType = selectMultipartMediaType(part.mediaTypes, "application/octet-stream");
        }
      }
      if (bytes.byteLength > part.maxBytes) invalid(`$.${part.property}`, `multipart part ${part.name} exceeds its byte limit`);
      const disposition = `Content-Disposition: form-data; name="${multipartQuoted(part.name)}"${filename === undefined ? "" : `; filename="${multipartQuoted(filename)}"`}`;
      encodedParts.push({ header: `${disposition}\r\nContent-Type: ${contentType}`, bytes });
      if (encodedParts.length > descriptor.maxParts) invalid("$", "multipart part limit exceeded");
    }
  }
  let boundary = "app-boundary";
  while (encodedParts.some((part) => part.header.includes(boundary) || containsByteSequence(part.bytes, encoder.encode(boundary)))) boundary += "x";
  const chunks: Uint8Array[] = [];
  let total = 0;
  const append = (chunk: Uint8Array) => {
    total += chunk.byteLength;
    if (total > descriptor.maxBytes) invalid("$", "multipart body exceeds its byte limit");
    chunks.push(chunk);
  };
  for (const part of encodedParts) {
    append(encoder.encode(`--${boundary}\r\n${part.header}\r\n\r\n`));
    append(part.bytes);
    append(encoder.encode("\r\n"));
  }
  append(encoder.encode(`--${boundary}--\r\n`));
  const body = new ArrayBuffer(total);
  const bodyBytes = new Uint8Array(body);
  let offset = 0;
  for (const chunk of chunks) { bodyBytes.set(chunk, offset); offset += chunk.byteLength; }
  return Object.freeze({ body, contentType: `multipart/form-data; boundary=${boundary}` });
}


function ownedArrayBuffer(value: Uint8Array): ArrayBuffer {
  const buffer = new ArrayBuffer(value.byteLength);
  new Uint8Array(buffer).set(value);
  return buffer;
}


function multipartQuoted(value: string): string {
  assertUnicodeScalarString(value);
  if (value === "" || /[\u0000-\u001f\u007f]/.test(value)) invalid("$", "invalid multipart name or filename");
  return value.replace(/(["\\])/g, "\\$1");
}

function canonicalMultipartMediaType(value: string, allowed: readonly string[]): string {
  const parsed = parseMediaType(value);
  if (parsed.base.includes("*") || Object.keys(parsed.parameters).length > 0 || !multipartMediaAllowed(parsed.base, allowed)) invalid("$", "multipart media type is not accepted");
  return parsed.base;
}

function selectMultipartMediaType(allowed: readonly string[], fallback: string): string {
  if (allowed.length === 0 || multipartMediaAllowed(fallback, allowed)) return fallback;
  for (const value of allowed) {
    const parsed = parseMediaType(value);
    if (!parsed.base.includes("*") && Object.keys(parsed.parameters).length === 0) return parsed.base;
  }
  invalid("$", "multipart media type requires caller metadata");
}

function multipartMediaAllowed(actual: string, allowed: readonly string[]): boolean {
  if (allowed.length === 0) return true;
  const actualParts = parseMediaType(actual).base.split("/");
  return allowed.some((candidate) => {
    const expected = parseMediaType(candidate).base.split("/");
    return (expected[0] === "*" || expected[0] === actualParts[0]) && (expected[1] === "*" || expected[1] === actualParts[1]);
  });
}

function containsByteSequence(value: Uint8Array, sequence: Uint8Array): boolean {
  outer: for (let offset = 0; offset + sequence.length <= value.length; offset++) {
    for (let index = 0; index < sequence.length; index++) if (value[offset + index] !== sequence[index]) continue outer;
    return true;
  }
  return false;
}


type ParsedMediaType = { readonly base: string; readonly parameters: Readonly<Record<string, string>> };

function splitMediaType(value: string): string[] {
  const parts: string[] = [];
  let start = 0;
  let quoted = false;
  let escaped = false;
  for (let index = 0; index < value.length; index++) {
    const character = value[index]!;
    if (escaped) { escaped = false; continue; }
    if (quoted && character === "\\") { escaped = true; continue; }
    if (character === '"') { quoted = !quoted; continue; }
    if (character === ";" && !quoted) { parts.push(value.slice(start, index)); start = index + 1; }
  }
  if (quoted || escaped) throw new Error("invalid quoted media type parameter");
  parts.push(value.slice(start));
  return parts;
}

function mediaTypeToken(value: string): boolean {
  return /^[!#$%&'*+.^_\x60|~0-9A-Za-z-]+$/.test(value);
}

function decodeMediaTypeParameter(value: string): string {
  if (!value.startsWith('"')) {
    if (!mediaTypeToken(value)) throw new Error("invalid media type parameter value");
    return value;
  }
  if (!value.endsWith('"')) throw new Error("invalid quoted media type parameter");
  let decoded = "";
  for (let index = 1; index < value.length - 1; index++) {
    const character = value[index]!;
    if (character === "\\") {
      index++;
      if (index >= value.length - 1) throw new Error("invalid quoted media type escape");
      decoded += value[index]!;
      continue;
    }
    if (character === '"' || character.charCodeAt(0) < 0x20 || character.charCodeAt(0) === 0x7f) throw new Error("invalid quoted media type parameter");
    decoded += character;
  }
  return decoded;
}

function parseMediaType(value: string): ParsedMediaType {
  const parts = splitMediaType(value);
  const base = (parts.shift() ?? "").trim().toLowerCase();
  const baseParts = base.split("/");
  if (baseParts.length !== 2 || !mediaTypeToken(baseParts[0]!) || !mediaTypeToken(baseParts[1]!)) throw new Error("invalid media type");
  const parameters: Record<string, string> = {};
  for (const raw of parts) {
    const separator = raw.indexOf("=");
    if (separator <= 0) throw new Error("invalid media type parameter");
    const name = raw.slice(0, separator).trim().toLowerCase();
    if (!mediaTypeToken(name) || Object.prototype.hasOwnProperty.call(parameters, name)) throw new Error("invalid or duplicate media type parameter");
    let parameter = decodeMediaTypeParameter(raw.slice(separator + 1).trim());
    parameters[name] = name === "charset" ? parameter.toLowerCase() : parameter;
  }
  if (parameters.charset === "utf-8" || parameters.charset === "") delete parameters.charset;
  return { base, parameters };
}

function mediaTypeMatches(actual: string, expected: string): boolean {
  const left = parseMediaType(actual);
  const right = parseMediaType(expected);
  if (left.base !== right.base) return false;
  const leftEntries = Object.entries(left.parameters).sort();
  const rightEntries = Object.entries(right.parameters).sort();
  return JSON.stringify(leftEntries) === JSON.stringify(rightEntries);
}

async function readBoundedResponse(response: Response, maximumBytes: number, bindingAddress: string): Promise<Uint8Array> {
  const declared = response.headers.get("content-length");
  if (declared !== null && (!/^(0|[1-9][0-9]*)$/.test(declared) || BigInt(declared) > BigInt(maximumBytes))) {
    throw new ClientError("contract_violation", bindingAddress, "response exceeds the contract byte limit");
  }
  if (response.body === null) return new Uint8Array();
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    if (value === undefined) continue;
    total += value.byteLength;
    if (total > maximumBytes) {
      await reader.cancel();
      throw new ClientError("contract_violation", bindingAddress, "response exceeds the contract byte limit");
    }
    chunks.push(value);
  }
  const output = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) { output.set(chunk, offset); offset += chunk.byteLength; }
  return output;
}

export function mergeResponseValue(current: unknown, path: readonly string[], value: unknown, bindingAddress: string): unknown {
	if (value === undefined && path.length > 0) return current;
  if (path.length === 0) {
    if (current !== undefined) throw new ClientError("contract_violation", bindingAddress, "response mappings overlap");
    return value;
  }
  const root = current === undefined ? Object.create(null) as Record<string, unknown> : current;
  if (!isObject(root) || Array.isArray(root)) throw new ClientError("contract_violation", bindingAddress, "response mappings overlap");
  let target = root as Record<string, unknown>;
  for (let index = 0; index < path.length - 1; index++) {
    const segment = path[index]!;
    assertSafeKey(segment);
    const existing = target[segment];
    if (existing === undefined) target[segment] = Object.create(null) as Record<string, unknown>;
    else if (!isObject(existing) || Array.isArray(existing)) throw new ClientError("contract_violation", bindingAddress, "response mappings overlap");
    target = target[segment] as Record<string, unknown>;
  }
  const leaf = path[path.length - 1]!;
  assertSafeKey(leaf);
  if (Object.prototype.hasOwnProperty.call(target, leaf)) throw new ClientError("contract_violation", bindingAddress, "response mappings overlap");
  target[leaf] = value;
  return root;
}


type ResponseHeaderValues = { readonly values: readonly string[]; readonly preservesRepetition: boolean };

function responseHeaderValues(headers: Headers, name: string): ResponseHeaderValues {
  const extended = headers as Headers & {
    getAll?: (name: string) => string[];

    getSetCookie?: () => string[];

    raw?: () => Record<string, string[]>;
  };

  if (name.toLowerCase() === "set-cookie" && typeof extended.getSetCookie === "function") {
    return { values: extended.getSetCookie(), preservesRepetition: true };
  }

  if (typeof extended.getAll === "function") {
    try { return { values: extended.getAll(name), preservesRepetition: true }; } catch { /* Bun and Cloudflare Workers accept only Set-Cookie. */ }
  }
  if (typeof extended.raw === "function") {
    const raw = extended.raw();
    return { values: raw[name.toLowerCase()] ?? raw[name] ?? [], preservesRepetition: true };
  }
  const value = headers.get(name);
  return { values: value === null ? [] : [value], preservesRepetition: false };
}

function responseHTTPWireValue(value: string, descriptor: TypeDescriptor, registry: TypeRegistry, bindingAddress: string): unknown {
  const resolved = unwrapResponseMetadataDescriptor(descriptor, registry, new Set());
  if (resolved.kind === "enum") return value;
  if (resolved.kind !== "primitive") throw new ClientError("contract_violation", bindingAddress, "response metadata requires a scalar codec");
  switch (resolved.name) {
    case "bool":
      if (value !== "true" && value !== "false") throw new ClientError("contract_violation", bindingAddress, "malformed boolean response metadata");
      return value === "true";
    case "int32":
    case "uint32":
    case "float32":
    case "float64":
      return parseExactJSON(value);
    case "json":
    case "exact_json":
      return parseExactJSON(value);
    default:
      return value;
  }
}

function unwrapResponseMetadataDescriptor(descriptor: TypeDescriptor, registry: TypeRegistry, resolving: Set<string>): TypeDescriptor {
  if (descriptor.kind === "named") {
    if (resolving.has(descriptor.name)) throw new Error("recursive response metadata type descriptor");
    const resolved = registry[descriptor.name];
    if (resolved === undefined) throw new Error("missing response metadata type descriptor");
    const next = new Set(resolving);
    next.add(descriptor.name);
    return unwrapResponseMetadataDescriptor(resolved, registry, next);
  }
  if (descriptor.kind === "optional" || descriptor.kind === "nullable") return unwrapResponseMetadataDescriptor(descriptor.value, registry, resolving);
  return descriptor;
}

function responseMetadataIsOptional(descriptor: TypeDescriptor, registry: TypeRegistry, resolving: Set<string>): boolean {
	if (descriptor.kind === "named") {
		if (resolving.has(descriptor.name)) throw new Error("recursive response metadata type descriptor");
		const resolved = registry[descriptor.name];
		if (resolved === undefined) throw new Error("missing response metadata type descriptor");
		const next = new Set(resolving);
		next.add(descriptor.name);
		return responseMetadataIsOptional(resolved, registry, next);
	}
	return descriptor.kind === "optional";
}



export function decodeResponseHeader(
  response: Response,
  name: string,
  encoding: string,
  descriptor: TypeDescriptor,
  registry: TypeRegistry,
  bindingAddress: string,
): unknown {
	try {
		const raw = responseHeaderValues(response.headers, name);
		if (raw.values.length === 0) {
			if (responseMetadataIsOptional(descriptor, registry, new Set())) return undefined;
			throw new ClientError("contract_violation", bindingAddress, `required response header ${name} is absent`);
		}
    const resolved = unwrapResponseMetadataDescriptor(descriptor, registry, new Set());
    const collection = resolved.kind === "list" || resolved.kind === "set";
    if (encoding === "json") {
      if (raw.values.length !== 1) throw new ClientError("contract_violation", bindingAddress, `response header ${name} is repeated`);
      return decodeTypedValue(parseExactJSON(raw.values[0]!), descriptor, registry, `$headers.${name}`, new Set());
    }
    let values = raw.values;
    if (encoding === "comma") values = raw.values.flatMap((item) => item.split(",").map((part) => part.trim()));
    else if (encoding !== "repeated") throw new ClientError("contract_violation", bindingAddress, "unsupported response header encoding");
		if (encoding === "repeated" && collection && !raw.preservesRepetition) {
			throw new ClientError("unsupported_runtime", bindingAddress, `fetch runtime cannot preserve repeated response header ${name}`);
		}
    if (!collection && values.length !== 1) throw new ClientError("contract_violation", bindingAddress, `scalar response header ${name} is repeated`);
    const itemDescriptor = collection ? resolved.value : descriptor;
    const wire = values.map((item) => responseHTTPWireValue(item, itemDescriptor, registry, bindingAddress));
    return decodeTypedValue(collection ? wire : wire[0], descriptor, registry, `$headers.${name}`, new Set());
  } catch (cause) {
    if (cause instanceof ClientError && cause.bindingAddress === bindingAddress) throw cause;
    throw new ClientError("contract_violation", bindingAddress, `malformed response header ${name}`, safeCause(cause));
  }
}



export function decodeResponseCookie(
  response: Response,
  name: string,
  descriptor: TypeDescriptor,
  registry: TypeRegistry,
  bindingAddress: string,
): unknown {
	try {
		const raw = responseHeaderValues(response.headers, "set-cookie");
		if (!raw.preservesRepetition) throw new ClientError("unsupported_runtime", bindingAddress, "fetch runtime does not expose Set-Cookie values");
    const prefix = `${name}=`;
    const matches = raw.values.flatMap((cookie) => {
      const pair = cookie.split(";", 1)[0]!.trim();
      return pair.startsWith(prefix) ? [pair.slice(prefix.length)] : [];
    });
		if (matches.length === 0 && responseMetadataIsOptional(descriptor, registry, new Set())) return undefined;
		if (matches.length !== 1) throw new ClientError("contract_violation", bindingAddress, `response cookie ${name} is absent or duplicated`);
    const decoded = decodeURIComponent(matches[0]!);
    const wire = responseHTTPWireValue(decoded, descriptor, registry, bindingAddress);
    return decodeTypedValue(wire, descriptor, registry, `$cookies.${name}`, new Set());
  } catch (cause) {
    if (cause instanceof ClientError && cause.bindingAddress === bindingAddress) throw cause;
    throw new ClientError("contract_violation", bindingAddress, `malformed response cookie ${name}`, safeCause(cause));
  }
}


export async function decodeResponseBody(
  response: Response,
  codec: string,
  producedMediaTypes: readonly string[],
  descriptor: TypeDescriptor,
  registry: TypeRegistry,
  bindingAddress: string,
  maximumBytes: number,
): Promise<unknown> {
  try {
    const media = response.headers.get("content-type") ?? "";
    if (!producedMediaTypes.some((expected) => mediaTypeMatches(media, expected))) {
      throw new ClientError("contract_violation", bindingAddress, "response content type contradicts the contract");
    }
    const bytes = await readBoundedResponse(response, maximumBytes, bindingAddress);
    if (codec === "bytes") {
      const resolved = resolveDescriptor(descriptor, registry, new Set());
      if (resolved.kind !== "primitive" || resolved.name !== "bytes") throw new ClientError("contract_violation", bindingAddress, "bytes response contradicts its type");
      return bytes;
    }
    const source = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
    if (codec === "text") {
      assertUnicodeScalarString(source);
      return decodeTypedValue(source, descriptor, registry, "$", new Set());
    }
    if (codec !== "json" && codec !== "problem_json") {
      throw new ClientError("contract_violation", bindingAddress, "unsupported response codec");
    }
    return decodeTypedValue(parseExactJSON(source), descriptor, registry, "$", new Set());
  } catch (cause) {
    if (cause instanceof ClientError && cause.bindingAddress === bindingAddress) throw cause;
    throw new ClientError("contract_violation", bindingAddress, "malformed response body", safeCause(cause));
  }
}

export async function assertEmptyResponse(response: Response, bindingAddress: string, maximumBytes: number): Promise<void> {
  if ((await readBoundedResponse(response, maximumBytes, bindingAddress)).byteLength !== 0) {
    throw new ClientError("contract_violation", bindingAddress, "response body contradicts the contract");
  }
}





export function mergeHeaders(
  defaults: Readonly<Record<string, string>> | undefined,
  call: Readonly<Record<string, string>> | undefined,
  bindingAddress: string,
): Headers {
  const result = new Headers();
  for (const source of [defaults, call]) {
    for (const [rawName, value] of Object.entries(source ?? {})) {
      const name = rawName.toLowerCase();
      if (frameworkHeaders.has(name) || name.startsWith("x-forwarded-")) {
        throw new ClientError("invalid_options", bindingAddress, "a generic header attempted to override a framework-owned header");
      }
      if (!/^[!#$%&'*+.^_`|~0-9a-z-]+$/.test(name) || /[\r\n]/.test(value)) {
        throw new ClientError("invalid_options", bindingAddress, "invalid request header");
      }
      result.set(name, value);
    }
  }
  return result;
}

export async function resolveAuthorization(
  authentication: AuthenticationOptions | undefined,
  bindingAddress: string,
  options?: AuthorizationRequestOptions,
): Promise<string | undefined> {
  const authorization = authentication?.authorization;
  if (authorization === undefined) return undefined;
  if (options?.signal?.aborted) throw new ClientError("cancelled", bindingAddress, "request cancelled");
  let resolved: string | undefined;
  if (typeof authorization === "function") {
    try {
      const pending = Promise.resolve().then(() => authorization(options));
      if (options?.signal !== undefined) {
        const signal = options.signal;
        let onAbort: (() => void) | undefined;
        const aborted = new Promise<never>((_resolve, reject) => {
          onAbort = () => reject(new ClientError("cancelled", bindingAddress, "request cancelled"));
          if (signal.aborted) {
            onAbort();
            return;
          }
          signal.addEventListener("abort", onAbort, { once: true });
        });
        pending.catch(() => {});
        try {
          resolved = await Promise.race([pending, aborted]);
        } finally {
          if (onAbort !== undefined) signal.removeEventListener("abort", onAbort);
        }
      } else {
        resolved = await pending;
      }
    } catch (cause) {
      if (options?.signal?.aborted) throw new ClientError("cancelled", bindingAddress, "request cancelled", cause);
      if (cause instanceof ClientError && (cause.code === "cancelled" || cause.code === "invalid_options" || cause.code === "unauthenticated")) {
        throw cause;
      }
      throw new ClientError("unauthenticated", bindingAddress, "authorization provider failed", cause);
    }
    if (options?.signal?.aborted) throw new ClientError("cancelled", bindingAddress, "request cancelled");
  } else {
    resolved = authorization;
  }
  if (resolved === undefined) return undefined;
  if (typeof resolved !== "string" || /[\u0000-\u0008\u000a-\u001f\u007f]/.test(resolved)) {
    throw new ClientError("invalid_options", bindingAddress, "invalid authorization header");
  }
  try {
    new Headers().set("authorization", resolved);
  } catch (cause) {
    throw new ClientError("invalid_options", bindingAddress, "invalid authorization header", cause);
  }
  return resolved;
}

export function encodeHTTPValue(value: unknown, descriptor?: TypeDescriptor, registry: TypeRegistry = Object.freeze({})): string {
  if (descriptor !== undefined) return encodeTypedHTTPValue(value, descriptor, registry, new Set());
  if (typeof value === "string") {
    assertUnicodeScalarString(value);
    return value;
  }
  if (typeof value === "boolean") return value ? "true" : "false";
  if (typeof value === "bigint") return value.toString(10);
  if (typeof value === "number" && Number.isFinite(value) && !Object.is(value, -0)) return formatFloat(value, 64);
  throw new ClientError("invalid_input", "", "HTTP scalar value is missing or invalid");
}

export function encodeRFC3986(value: string): string {
  return encodeURIComponent(value).replace(/[!'()*]/g, (character) =>
    `%${character.charCodeAt(0).toString(16).toUpperCase()}`,
  );
}

export function appendPathTail(prefix: string, value: unknown, descriptor: TypeDescriptor, registry: TypeRegistry = Object.freeze({})): string {
  let semantic: string;
  if (value === undefined) {
    const resolved = resolveDescriptor(descriptor, registry, new Set());
    if (resolved.kind !== "optional") throw new ClientError("invalid_input", "", "path tail is missing");
    return prefix === "" ? "/" : prefix;
  }
  semantic = encodeHTTPValue(value, descriptor, registry);
  if (semantic === "") return prefix === "" ? "/" : prefix;
  const segments = semantic.split("/");
  if (segments.some((segment) => segment === "" || segment === "." || segment === ".." || segment.includes("\\"))) {
    throw new ClientError("invalid_input", "", "path tail contains an invalid segment");
  }
  for (const segment of segments) {
    try {
      const decodedAgain = decodeURIComponent(segment);
      if (decodedAgain === "." || decodedAgain === ".." || /[\\/\0]/.test(decodedAgain)) {
        throw new ClientError("invalid_input", "", "path tail contains a hazardous encoded segment");
      }
    } catch (error) {
      if (error instanceof ClientError) throw error;
    }
  }
  return `${prefix}/${segments.map(encodeRFC3986).join("/")}`;
}


export function appendQuery(target: string[], name: string, value: unknown, encoding = "repeated", descriptor?: TypeDescriptor, registry: TypeRegistry = Object.freeze({})): void {
  if (value === undefined) return;
  const encodedName = encodeRFC3986(name);
  if (encoding === "json") {
    const encoded = descriptor === undefined ? encodeJSON(value as JsonValue) : encodeTypedJSON(value, descriptor, registry);
    target.push(`${encodedName}=${encodeRFC3986(encoded)}`);
    return;
  }
  const collection = orderedHTTPItems(value, descriptor, registry, "$query");
  const values = collection.items.map((item) => encodeHTTPValue(item, collection.itemDescriptor, registry));
  if (encoding === "comma") {
    target.push(`${encodedName}=${values.map(encodeRFC3986).join(",")}`);
    return;
  }
  for (const item of values) target.push(`${encodedName}=${encodeRFC3986(item)}`);
}



export function appendHeader(target: Headers, name: string, value: unknown, encoding = "repeated", descriptor?: TypeDescriptor, registry: TypeRegistry = Object.freeze({})): void {
  if (value === undefined) return;
  const collection = orderedHTTPItems(value, descriptor, registry, "$headers");
  const values = collection.items.map((item) => encodeHTTPValue(item, collection.itemDescriptor, registry));
  if (encoding === "comma") target.set(name, values.join(","));
	else {
		if (values.length > 1) throw new ClientError("unsupported_runtime", "", "fetch cannot preserve repeated request header field lines");
		if (values.length === 1) target.set(name, values[0]!);
	}
}



export function appendCookie(target: string[], name: string, value: unknown, descriptor?: TypeDescriptor, registry: TypeRegistry = Object.freeze({})): void {
  if (value === undefined) return;
  if (!/^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/.test(name)) {
    throw new ClientError("invalid_input", "", "invalid cookie name");
  }
  target.push(`${name}=${encodeRFC3986(encodeHTTPValue(value, descriptor, registry))}`);
}


export function isProblemCode(value: unknown, code: string): boolean {
  return isObject(value) && value.code === code;
}

function encodeTypedValue(
  value: unknown,
  descriptor: TypeDescriptor,
  registry: TypeRegistry,
  path: string,
  resolving: Set<string>,
): string {
  if (descriptor.kind === "named") {
    const resolved = registry[descriptor.name];
    if (resolved === undefined || resolving.has(descriptor.name)) invalid(path, "invalid named type descriptor");
    const next = new Set(resolving);
    next.add(descriptor.name);
    return encodeTypedValue(value, resolved, registry, path, next);
  }
  if (descriptor.kind === "optional") {
    if (value === undefined) invalid(path, "optional value is absent outside a record field");
    return encodeTypedValue(value, descriptor.value, registry, path, resolving);
  }
  if (descriptor.kind === "nullable") {
    return value === null ? "null" : encodeTypedValue(value, descriptor.value, registry, path, resolving);
  }
  if (descriptor.kind === "primitive") return encodePrimitive(value, descriptor.name, path);
  if (descriptor.kind === "list" || descriptor.kind === "set") {
    if (!Array.isArray(value)) invalid(path, "expected an array");
    const encoded = value.map((item, index) => encodeTypedValue(item, descriptor.value, registry, `${path}[${index}]`, resolving));
    if (descriptor.kind === "set") {
      encoded.sort(compareUTF8Bytewise);
      for (let index = 1; index < encoded.length; index++) {
        if (encoded[index] === encoded[index - 1]) invalid(path, "duplicate canonical set element");
      }
    }
    return `[${encoded.join(",")}]`;
  }
  if (descriptor.kind === "map") {
    if (!isObject(value) || Array.isArray(value)) invalid(path, "expected a map");
    const members: string[] = [];
    for (const key of Object.keys(value).sort()) {
      assertSafeKey(key);
      members.push(`${JSON.stringify(key)}:${encodeTypedValue(value[key], descriptor.value, registry, `${path}.${key}`, resolving)}`);
    }
    return `{${members.join(",")}}`;
  }
  if (descriptor.kind === "tuple") {
    if (!Array.isArray(value) || value.length !== descriptor.values.length) invalid(path, "tuple length mismatch");
    return `[${descriptor.values.map((item, index) => encodeTypedValue(value[index], item, registry, `${path}[${index}]`, resolving)).join(",")}]`;
  }
  if (descriptor.kind === "enum") {
    if (typeof value !== "string" || (!descriptor.open && !descriptor.values.includes(value))) invalid(path, "invalid enum value");
    return JSON.stringify(value);
  }
  if (descriptor.kind === "union") {
    if (!isObject(value) || typeof value.kind !== "string") invalid(path, "invalid tagged union");
    const variant = descriptor.variants[value.kind];
    let encodedPayload: string;
    if (variant === undefined) {
      if (!descriptor.open || value.unknown !== true) invalid(path, "unknown closed-union variant");
      encodedPayload = encodePlainJSON(value.value, `${path}.value`);
    } else {
      if (value.unknown === true) invalid(path, "known union variant cannot be unknown");
      encodedPayload = encodeTypedValue(value.value, variant, registry, `${path}.value`, resolving);
    }
    if (!encodedPayload.startsWith("{") || !encodedPayload.endsWith("}")) invalid(path, "union payload must encode as a record");
    const payloadMembers = encodedPayload.slice(1, -1);
    const discriminator = `${JSON.stringify(descriptor.discriminator)}:${JSON.stringify(value.kind)}`;
    return `{${discriminator}${payloadMembers === "" ? "" : "," + payloadMembers}}`;
  }
  if (!isObject(value) || Array.isArray(value)) invalid(path, "expected a record");
  const known = new Set(descriptor.fields.map((field) => field.property));
  const members = new Map<string, string>();
  for (const field of descriptor.fields) {
    const present = Object.prototype.hasOwnProperty.call(value, field.property) && value[field.property] !== undefined;
    if (!present) {
      if (!field.optional) invalid(`${path}.${field.property}`, "required field is absent");
      continue;
    }
    validateConstraints(value[field.property], field.constraints, field.value, registry, `${path}.${field.property}`);
    members.set(field.wire, encodeTypedValue(value[field.property], field.value, registry, `${path}.${field.property}`, resolving));
  }
  for (const property of Object.keys(value)) {
    if (!known.has(property) && property !== "unknownFields") invalid(`${path}.${property}`, "unknown record property");
  }
  if (descriptor.preserveUnknown) {
    const unknown = value.unknownFields;
    if (unknown !== undefined) {
      if (!isObject(unknown) || Array.isArray(unknown)) invalid(`${path}.unknownFields`, "invalid unknown-field map");
      for (const key of Object.keys(unknown).sort()) {
        assertSafeKey(key);
        if (members.has(key)) invalid(`${path}.unknownFields.${key}`, "unknown field collides with a declared wire name");
        members.set(key, encodePlainJSON(unknown[key], `${path}.unknownFields.${key}`));
      }
    }
  }
  return `{${[...members].sort(([left], [right]) => left < right ? -1 : left > right ? 1 : 0).map(([key, encoded]) => `${JSON.stringify(key)}:${encoded}`).join(",")}}`;
}

function resolveDescriptor(descriptor: TypeDescriptor, registry: TypeRegistry, resolving: Set<string>): TypeDescriptor {
  if (descriptor.kind !== "named") return descriptor;
  if (resolving.has(descriptor.name)) invalid("$", "recursive named type descriptor");
  const resolved = registry[descriptor.name];
  if (resolved === undefined) invalid("$", "missing named type descriptor");
  const next = new Set(resolving);
  next.add(descriptor.name);
  return resolveDescriptor(resolved, registry, next);
}

function compareUTF8Bytewise(left: string, right: string): number {
  const encoder = new TextEncoder();
  const leftBytes = encoder.encode(left);
  const rightBytes = encoder.encode(right);
  const length = Math.min(leftBytes.length, rightBytes.length);
  for (let index = 0; index < length; index++) {
    const difference = (leftBytes[index] ?? 0) - (rightBytes[index] ?? 0);
    if (difference !== 0) return difference;
  }
  return leftBytes.length - rightBytes.length;
}

function orderedHTTPItems(
  value: unknown,
  descriptor: TypeDescriptor | undefined,
  registry: TypeRegistry,
  path: string,
): Readonly<{ items: readonly unknown[]; itemDescriptor: TypeDescriptor | undefined; collection: boolean }> {
  if (descriptor === undefined) return { items: Array.isArray(value) ? [...value] : [value], itemDescriptor: undefined, collection: Array.isArray(value) };
  let resolved = resolveDescriptor(descriptor, registry, new Set());
  while (resolved.kind === "optional" || resolved.kind === "nullable") resolved = resolveDescriptor(resolved.value, registry, new Set());
  if (resolved.kind !== "list" && resolved.kind !== "set") return { items: [value], itemDescriptor: resolved, collection: false };
  if (!Array.isArray(value)) invalid(path, "HTTP collection value must be an array");
  if (resolved.kind === "list") return { items: [...value], itemDescriptor: resolved.value, collection: true };
  const ordered = value.map((item, index) => ({ item, key: encodeTypedValue(item, resolved.value, registry, `${path}[${index}]`, new Set()) }));
  ordered.sort((left, right) => compareUTF8Bytewise(left.key, right.key));
  for (let index = 1; index < ordered.length; index++) if (ordered[index - 1]!.key === ordered[index]!.key) invalid(path, "duplicate set element");
  return { items: ordered.map((entry) => entry.item), itemDescriptor: resolved.value, collection: true };
}

function encodeTypedHTTPValue(value: unknown, descriptor: TypeDescriptor, registry: TypeRegistry, resolving: Set<string>): string {
  if (descriptor.kind === "named") {
    if (resolving.has(descriptor.name)) invalid("$", "recursive HTTP type descriptor");
    const resolved = registry[descriptor.name];
    if (resolved === undefined) invalid("$", "missing HTTP type descriptor");
    const next = new Set(resolving);
    next.add(descriptor.name);
    return encodeTypedHTTPValue(value, resolved, registry, next);
  }
  if (descriptor.kind === "optional") {
    if (value === undefined) invalid("$", "optional HTTP value is absent");
    return encodeTypedHTTPValue(value, descriptor.value, registry, resolving);
  }
  if (descriptor.kind === "nullable") {
    if (value === null) invalid("$", "HTTP scalar mapping cannot encode null");
    return encodeTypedHTTPValue(value, descriptor.value, registry, resolving);
  }
  if (descriptor.kind === "enum") {
    if (typeof value !== "string" || (!descriptor.open && !descriptor.values.includes(value))) invalid("$", "invalid HTTP enum value");
    return value;
  }
  if (descriptor.kind !== "primitive" || descriptor.name === "json" || descriptor.name === "exact_json" || descriptor.name === "bytes" || descriptor.name === "problem") invalid("$", "type has no scalar HTTP codec");
  const encoded = encodePrimitive(value, descriptor.name, "$");
  if (descriptor.name === "int32" || descriptor.name === "uint32" || descriptor.name === "float32" || descriptor.name === "float64") return encoded;
  return encodeHTTPValue(value);
}



function validateConstraints(
  value: unknown,
  constraints: ConstraintDescriptor | undefined,
  descriptor: TypeDescriptor,
  registry: TypeRegistry,
  path: string,
): void {
  if (constraints === undefined || value === undefined || value === null) return;
  const length = typeof value === "string" ? [...value].length : Array.isArray(value) ? value.length : isObject(value) ? Object.keys(value).length : undefined;
  const minimumLength = constraintInteger(constraints.min_length ?? constraints.min_items);
  const maximumLength = constraintInteger(constraints.max_length ?? constraints.max_items);
  if (minimumLength !== undefined && (length === undefined || length < minimumLength)) invalid(path, "minimum length constraint failed");
  if (maximumLength !== undefined && (length === undefined || length > maximumLength)) invalid(path, "maximum length constraint failed");
  if (constraints.pattern !== undefined && (typeof value !== "string" || !new RegExp(constraints.pattern, "u").test(value))) invalid(path, "pattern constraint failed");
  if (constraints.format !== undefined && typeof value === "string") validateStringFormat(value, constraints.format, path);
  if (constraints.minimum !== undefined && compareExactNumbers(value, constraints.minimum, path) < 0) invalid(path, "minimum constraint failed");
  if (constraints.maximum !== undefined && compareExactNumbers(value, constraints.maximum, path) > 0) invalid(path, "maximum constraint failed");
  if (constraints.unique_items === true) {
    if (!Array.isArray(value)) invalid(path, "unique_items requires an array");
    const itemDescriptor: TypeDescriptor = descriptor.kind === "list" || descriptor.kind === "set" ? descriptor.value : { kind: "primitive", name: "json" };
    const encoded = value.map((item, index) => encodeTypedValue(item, itemDescriptor, registry, `${path}[${index}]`, new Set()));
    if (new Set(encoded).size !== encoded.length) invalid(path, "unique_items constraint failed");
  }
}

function constraintInteger(value: number | string | undefined): number | undefined {
  if (value === undefined) return undefined;
  const parsed = typeof value === "number" ? value : Number(value);
  return Number.isSafeInteger(parsed) && parsed >= 0 ? parsed : undefined;
}

function compareExactNumbers(value: unknown, limit: string, path: string): number {
  const left = exactNumberParts(value, path);
  const right = exactNumberParts(limit, path);
  const scale = Math.max(left.scale, right.scale);
  const leftValue = BigInt(left.coefficient) * 10n ** BigInt(scale - left.scale);
  const rightValue = BigInt(right.coefficient) * 10n ** BigInt(scale - right.scale);
  return leftValue < rightValue ? -1 : leftValue > rightValue ? 1 : 0;
}

function exactNumberParts(value: unknown, path: string): { coefficient: string; scale: number } {
  if (isJsonNumber(value)) return normalizeJsonNumber(value.coefficient, value.scale);
  if (typeof value === "bigint") return { coefficient: value.toString(10), scale: 0 };
  if (typeof value === "number" && Number.isFinite(value) && !Object.is(value, -0)) return jsonNumberTokenParts(String(value), path);
  if (typeof value === "string" && /^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$/.test(value)) return jsonNumberTokenParts(value, path);
  invalid(path, "numeric constraint requires a number");
}

function jsonNumberTokenParts(token: string, path: string): { coefficient: string; scale: number } {
  const match = /^(-?)(\d+)(?:\.(\d+))?(?:[eE]([+-]?\d+))?$/.exec(token);
  if (match === null) invalid(path, "invalid numeric constraint");
  const exponent = Number(match[4] ?? "0");
  if (!Number.isSafeInteger(exponent) || Math.abs(exponent) > 1_000_000) invalid(path, "numeric constraint exponent is out of range");
  const fraction = match[3] ?? "";
  return normalizeJsonNumber(`${match[1] ?? ""}${match[2] ?? ""}${fraction}`, fraction.length - exponent);
}

function validateStringFormat(value: string, format: string, path: string): void {
  const formats: Readonly<Record<string, string>> = { uuid: "uuid", date: "date", datetime: "datetime", duration: "duration", url: "url", relative_path: "relative_path" };
  const primitive = formats[format];
  if (primitive === undefined) invalid(path, "unknown string format");
  encodePrimitive(value, primitive, path);
}

// A lookup remains valid only while the descriptor, array and fields are immutable.
const recordFieldLookups = new WeakMap<TypeDescriptor, ReadonlyMap<string, FieldDescriptor>>();

function recordFieldsByWire(descriptor: Extract<TypeDescriptor, { readonly kind: "record" }>): ReadonlyMap<string, FieldDescriptor> {
  const cached = recordFieldLookups.get(descriptor);
  if (cached !== undefined) return cached;
  const fields = descriptor.fields;
  const lookup = new Map(fields.map((field) => [field.wire, field] as const));
  // Frozen accessors can still change; cache only dense, plain data arrays/keys.
  if (Object.isFrozen(descriptor) && Object.getOwnPropertyDescriptor(descriptor, "fields")?.value === fields
      && Object.isFrozen(fields) && Object.getPrototypeOf(fields) === Array.prototype
      && Reflect.ownKeys(fields).length === fields.length + 1
      && fields.every((field, index) => Object.getOwnPropertyDescriptor(fields, index)?.value === field
        && Object.isFrozen(field) && typeof Object.getOwnPropertyDescriptor(field, "wire")?.value === "string")) {
    recordFieldLookups.set(descriptor, lookup);
  }
  return lookup;
}

function decodeTypedValue(
  value: unknown,
  descriptor: TypeDescriptor,
  registry: TypeRegistry,
  path: string,
  resolving: Set<string>,
): unknown {
  if (descriptor.kind === "named") {
    const resolved = registry[descriptor.name];
    if (resolved === undefined || resolving.has(descriptor.name)) invalid(path, "invalid named type descriptor");
    resolving.add(descriptor.name);
    try {
      return decodeTypedValue(value, resolved, registry, path, resolving);
    } finally {
      resolving.delete(descriptor.name);
    }
  }
  if (descriptor.kind === "optional") return decodeTypedValue(value, descriptor.value, registry, path, resolving);
  if (descriptor.kind === "nullable") return value === null ? null : decodeTypedValue(value, descriptor.value, registry, path, resolving);
  if (descriptor.kind === "primitive") return decodePrimitive(value, descriptor.name, path);
  if (descriptor.kind === "list" || descriptor.kind === "set") {
    if (!Array.isArray(value)) invalid(path, "expected an array");
    const decoded = value.map((item, index) => decodeTypedValue(item, descriptor.value, registry, `${path}[${index}]`, resolving));
    if (descriptor.kind === "set") {
      const canonical = value.map((item, index) => encodeExactJSON(item as ExactJsonValue, `${path}[${index}]`));
      for (let index = 1; index < canonical.length; index++) {
        if (compareUTF8Bytewise(canonical[index - 1] ?? "", canonical[index] ?? "") >= 0) invalid(path, "set is not in unique canonical order");
      }
    }
    return Object.freeze(decoded);
  }
  if (descriptor.kind === "map") {
    if (!isObject(value) || Array.isArray(value)) invalid(path, "expected a map");
    const decoded = Object.create(null) as Record<string, unknown>;
    for (const key of Object.keys(value)) decoded[key] = decodeTypedValue(value[key], descriptor.value, registry, `${path}.${key}`, resolving);
    return Object.freeze(decoded);
  }
  if (descriptor.kind === "tuple") {
    if (!Array.isArray(value) || value.length !== descriptor.values.length) invalid(path, "tuple length mismatch");
    return Object.freeze(descriptor.values.map((item, index) => decodeTypedValue(value[index], item, registry, `${path}[${index}]`, resolving)));
  }
  if (descriptor.kind === "enum") {
    if (typeof value !== "string" || (!descriptor.open && !descriptor.values.includes(value))) invalid(path, "invalid enum value");
    return value;
  }
  if (descriptor.kind === "union") {
    if (!isObject(value) || typeof value[descriptor.discriminator] !== "string") invalid(path, "invalid tagged union");
    const tag = value[descriptor.discriminator] as string;
    const payload = Object.create(null) as Record<string, unknown>;
    for (const [key, item] of Object.entries(value)) {
      if (key !== descriptor.discriminator) payload[key] = item;
    }
    const variant = descriptor.variants[tag];
    if (variant === undefined) {
      if (!descriptor.open) invalid(path, "unknown closed-union variant");
      return Object.freeze({ kind: tag, value: toPlainJsonValue(payload, `${path}.value`), unknown: true });
    }
    return Object.freeze({ kind: tag, value: decodeTypedValue(Object.freeze(payload), variant, registry, `${path}.value`, resolving) });
  }
  if (!isObject(value) || Array.isArray(value)) invalid(path, "expected a record");
  const byWire = recordFieldsByWire(descriptor);
  const decoded = Object.create(null) as Record<string, unknown>;
  const unknown = Object.create(null) as Record<string, JsonValue>;
  for (const [wire, item] of Object.entries(value)) {
    const field = byWire.get(wire);
    if (field === undefined) {
      if (!descriptor.preserveUnknown) invalid(`${path}.${wire}`, "unknown record field");
      unknown[wire] = toPlainJsonValue(item, `${path}.${wire}`);
      continue;
    }
    const decodedValue = decodeTypedValue(item, field.value, registry, `${path}.${field.property}`, resolving);
    validateConstraints(decodedValue, field.constraints, field.value, registry, `${path}.${field.property}`);
    decoded[field.property] = decodedValue;
  }
  for (const field of descriptor.fields) {
    if (!field.optional && !Object.prototype.hasOwnProperty.call(decoded, field.property)) invalid(`${path}.${field.property}`, "required field is absent");
  }
  if (descriptor.preserveUnknown) decoded.unknownFields = Object.freeze(unknown);
  return Object.freeze(decoded);
}

function encodePrimitive(value: unknown, name: string, path: string): string {
  switch (name) {
    case "json":
      return encodePlainJSON(value, path);
    case "exact_json":
      return encodeExactJSON(value as ExactJsonValue, path);
    case "bool":
      if (typeof value !== "boolean") invalid(path, "expected bool");
      return value ? "true" : "false";
    case "int":
      if (typeof value !== "bigint") invalid(path, `expected ${name}`);
      return JSON.stringify(value.toString(10));
    case "int64":
    case "uint64":
      if (typeof value !== "bigint") invalid(path, `expected ${name}`);
      checkBigInt64(value, path, name === "uint64");
      return JSON.stringify(value.toString(10));
    case "size":
      if (typeof value !== "bigint" || value < 0n) invalid(path, `expected ${name}`);
      return JSON.stringify(value.toString(10));
    case "int32":
      return encodeBoundedInteger(value, path, -2147483648, 2147483647);
    case "uint32":
      return encodeBoundedInteger(value, path, 0, 4294967295);
    case "float32":
      if (typeof value !== "number" || !Number.isFinite(value) || Object.is(value, -0) || Math.fround(value) !== value) invalid(path, "float32 value is not exactly representable");
      return formatFloat(value, 32);
    case "float64":
      if (typeof value !== "number" || !Number.isFinite(value) || Object.is(value, -0)) invalid(path, "invalid numeric value");
      return formatFloat(value, 64);
    case "bytes":
      if (!(value instanceof Uint8Array)) invalid(path, "expected bytes");
      return JSON.stringify(bytesToBase64(new Uint8Array(value)));
    case "decimal":
      if (typeof value !== "string" || !/^-?(?:0|[1-9][0-9]*)(?:\.[0-9]*[1-9])?$/.test(value) || value === "-0") invalid(path, "invalid canonical decimal");
      return JSON.stringify(value);
    case "uuid":
      if (typeof value !== "string" || !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(value)) invalid(path, "invalid UUID");
      return JSON.stringify(value);
    case "date":
      if (typeof value !== "string" || !validCalendarDate(value)) invalid(path, "invalid date");
      return JSON.stringify(value);
    case "datetime":
      if (typeof value !== "string" || !validDateTime(value)) invalid(path, "invalid normalized datetime");
      return JSON.stringify(value);
    case "duration":
      if (typeof value !== "string" || !/^-?P(?=\d+D|T\d)(?:\d+D)?(?:T(?=\d)(?:\d+H)?(?:\d+M)?(?:\d+(?:\.\d{1,9})?S)?)?$/.test(value)) invalid(path, "invalid duration");
      return JSON.stringify(value);
    case "url":
      if (typeof value !== "string" || !validCanonicalURL(value)) invalid(path, "invalid canonical URL");
      return JSON.stringify(value);
    case "relative_path":
      if (typeof value !== "string" || value === "" || value.startsWith("/") || value.includes("\\") || value.split("/").some((part) => part === "" || part === "." || part === "..")) invalid(path, "invalid relative path");
      return JSON.stringify(value);
    case "string":
      if (typeof value !== "string") invalid(path, "expected string");
      assertUnicodeScalarString(value);
      return JSON.stringify(value);
		case "problem":
			return encodeProblem(value, path);
		case "unit":
			if (!isObject(value) || Array.isArray(value) || Object.keys(value).length !== 0) invalid(path, "unit must be an empty object");
			return "{}";
		case "execution_receipt":
      if (!isObject(value) || typeof value.durableIdentity !== "string" || typeof value.executionId !== "string" || typeof value.acceptedRevision !== "string" || (value.statusUrl !== undefined && typeof value.statusUrl !== "string")) invalid(path, "invalid enqueue receipt");
      return `{"accepted_revision":${JSON.stringify(value.acceptedRevision)},"durable_identity":${JSON.stringify(value.durableIdentity)},"execution_id":${JSON.stringify(value.executionId)}${value.statusUrl === undefined ? "" : `,"status_url":${encodePrimitive(value.statusUrl, "url", path)}`}}`;
    default:
      invalid(path, "unsupported primitive type");
  }
}

function decodePrimitive(value: unknown, name: string, path: string): unknown {
  switch (name) {
    case "json":
      return toPlainJsonValue(value, path);
    case "exact_json":
      return value;
    case "bool":
      if (typeof value !== "boolean") invalid(path, "expected bool");
      return value;
    case "int":
      return decodeBigInt(value, path, false);
    case "size":
      return decodeBigInt(value, path, true);
    case "int64":
    case "uint64": {
      const decoded = decodeBigInt(value, path, name === "uint64");
      checkBigInt64(decoded, path, name === "uint64");
      return decoded;
    }
    case "int32":
      return decodeBoundedInteger(value, path, -2147483648, 2147483647);
    case "uint32":
      return decodeBoundedInteger(value, path, 0, 4294967295);
    case "float32":
    case "float64": {
      if (!isJsonNumber(value)) invalid(path, "expected JSON number");
      const wide = Number(renderJsonNumber(value));
      const decoded = name === "float32" ? Math.fround(wide) : wide;
      if (!Number.isFinite(decoded) || Object.is(decoded, -0)) invalid(path, "lossy or non-finite float");
      const canonical = jsonNumberTokenParts(formatFloat(decoded, name === "float32" ? 32 : 64), path);
      const original = normalizeJsonNumber(value.coefficient, value.scale);
      if (canonical.coefficient !== original.coefficient || canonical.scale !== original.scale) invalid(path, "lossy float representation");
      return decoded;
    }
    case "bytes":
      if (typeof value !== "string") invalid(path, "expected base64 string");
      return base64ToBytes(value, path);
    case "decimal":
    case "uuid":
    case "date":
    case "datetime":
    case "duration":
    case "url":
    case "relative_path":
    case "string":
      if (typeof value !== "string") invalid(path, `expected ${name}`);
      encodePrimitive(value, name, path);
      return value;
		case "problem":
			if (!isObject(value) || typeof value.code !== "string" || typeof value.message !== "string" || (value.path !== undefined && typeof value.path !== "string")) invalid(path, "invalid problem");
			return Object.freeze({ code: value.code, message: value.message, ...(value.path === undefined ? {} : { path: value.path }) });
		case "unit":
			if (!isObject(value) || Array.isArray(value) || Object.keys(value).length !== 0) invalid(path, "unit must be an empty object");
			return Object.freeze({});
		case "execution_receipt":
      if (!isObject(value) || typeof value.durable_identity !== "string" || typeof value.execution_id !== "string" || typeof value.accepted_revision !== "string" || (value.status_url !== undefined && typeof value.status_url !== "string")) invalid(path, "invalid enqueue receipt");
      if (value.status_url !== undefined) encodePrimitive(value.status_url, "url", path);
      return Object.freeze({ durableIdentity: value.durable_identity, executionId: value.execution_id, acceptedRevision: value.accepted_revision, ...(value.status_url === undefined ? {} : { statusUrl: value.status_url }) });
    default:
      invalid(path, "unsupported primitive type");
  }
}

function encodeProblem(value: unknown, path: string): string {
  if (!isObject(value) || typeof value.code !== "string" || typeof value.message !== "string" || (value.path !== undefined && typeof value.path !== "string")) invalid(path, "invalid problem");
  const members = [`"code":${JSON.stringify(value.code)}`, `"message":${JSON.stringify(value.message)}`];
  if (value.path !== undefined) members.push(`"path":${JSON.stringify(value.path)}`);
  return `{${members.join(",")}}`;
}

// formatFloat writes a finite float in the canonical contract form, Go's
// strconv.FormatFloat(value, 'g', -1, bits): the shortest digits that read
// back as the same float, in exponent form when the decimal exponent is below
// -4 or at least 6 (1, 0.1, 1e+06, 1.5e-07).
function formatFloat(value: number, bits: 32 | 64): string {
  const text = bits === 32 ? shortestFloat32(value) : value.toExponential();
  const marker = text.indexOf("e");
  const sign = text.startsWith("-") ? "-" : "";
  const digits = text.slice(sign.length, marker).replace(".", "");
  const exponent = Number(text.slice(marker + 1));
  if (exponent < -4 || exponent >= 6) {
    const fraction = digits.length > 1 ? "." + digits.slice(1) : "";
    return sign + digits.charAt(0) + fraction + "e" + (exponent < 0 ? "-" : "+") + String(Math.abs(exponent)).padStart(2, "0");
  }
  if (exponent < 0) return sign + "0." + "0".repeat(-exponent - 1) + digits;
  if (digits.length <= exponent + 1) return sign + digits + "0".repeat(exponent + 1 - digits.length);
  return sign + digits.slice(0, exponent + 1) + "." + digits.slice(exponent + 1);
}

// shortestFloat32 returns the shortest exponential text that reads back as
// the float32 value. Of the two candidates at that length it keeps the nearer
// one and, on an exact tie, the even one, as Go does; toExponential alone
// rounds ties away from zero.
function shortestFloat32(value: number): string {
  for (let precision = 1; precision <= 9; precision++) {
    const rounded = value.toExponential(precision - 1);
    const marker = rounded.indexOf("e");
    const scale = Number(rounded.slice(marker + 1)) - precision + 1;
    const nearest = Number(rounded.slice(0, marker).replace(".", ""));
    const other = nearest + (Number(nearest + "e" + scale) < value ? 1 : -1);
    const reads = (units: number) => Math.fround(Number(units + "e" + scale)) === value;
    let chosen: number | undefined;
    if (reads(nearest) && reads(other)) {
      const full = value.toExponential(99);
      const exact = full.slice(0, full.indexOf("e")).replace(/[-.]/g, "");
      const tie = exact.charAt(precision) === "5" && /^0*$/.test(exact.slice(precision + 1));
      chosen = tie && nearest % 2 !== 0 ? other : nearest;
    } else if (reads(nearest)) {
      chosen = nearest;
    } else if (reads(other)) {
      chosen = other;
    }
    if (chosen !== undefined) return Number(chosen + "e" + scale).toExponential();
  }
  return value.toExponential();
}

function encodeBoundedInteger(value: unknown, path: string, minimum: number, maximum: number): string {
  if (typeof value !== "number" || !Number.isInteger(value) || Object.is(value, -0) || value < minimum || value > maximum) invalid(path, "invalid numeric value");
  return JSON.stringify(value);
}

function decodeBoundedInteger(value: unknown, path: string, minimum: number, maximum: number): number {
  if (!isJsonNumber(value) || value.scale !== 0) invalid(path, "expected integral JSON number");
  const decoded = Number(value.coefficient);
  if (!Number.isSafeInteger(decoded) || decoded < minimum || decoded > maximum) invalid(path, "integer is out of range");
  return decoded;
}

function decodeBigInt(value: unknown, path: string, unsigned: boolean): bigint {
  if (typeof value !== "string" || !/^-?(?:0|[1-9][0-9]*)$/.test(value) || value === "-0") invalid(path, "expected canonical integer string");
  const decoded = BigInt(value);
  if (unsigned && decoded < 0n) invalid(path, "unsigned integer is negative");
  return decoded;
}

function checkBigInt64(value: bigint, path: string, unsigned: boolean): void {
  const minimum = unsigned ? 0n : -9223372036854775808n;
  const maximum = unsigned ? 18446744073709551615n : 9223372036854775807n;
  if (value < minimum || value > maximum) invalid(path, "integer is out of range");
}

function toPlainJsonValue(value: unknown, path: string): JsonValue {
  if (value === null || typeof value === "boolean" || typeof value === "string") return value;
  if (typeof value === "number") {
    if (!Number.isFinite(value)) invalid(path, "invalid JSON number");
    return Object.is(value, -0) ? 0 : value;
  }
  if (isJsonNumber(value)) {
    const decoded = Number(renderJsonNumber(value));
    if (!Number.isFinite(decoded)) invalid(path, "JSON number exceeds JavaScript number range");
    return Object.is(decoded, -0) ? 0 : decoded;
  }
  if (Array.isArray(value)) return Object.freeze(value.map((item, index) => toPlainJsonValue(item, `${path}[${index}]`)));
  if (!isObject(value)) invalid(path, "invalid JSON value");
  const decoded = Object.create(null) as Record<string, JsonValue>;
  for (const key of Object.keys(value)) {
    assertSafeKey(key);
    decoded[key] = toPlainJsonValue(value[key], `${path}.${key}`);
  }
  return Object.freeze(decoded);
}

function encodePlainJSON(value: unknown, path: string): string {
  if (value === null) return "null";
  if (typeof value === "boolean") return value ? "true" : "false";
  if (typeof value === "number") {
    if (!Number.isFinite(value)) invalid(path, "JSON number must be finite");
    if (Object.is(value, -0)) return "0";
    return renderJsonNumber(jsonNumberFromToken(String(value)));
  }
  if (typeof value === "string") {
    assertUnicodeScalarString(value);
    return JSON.stringify(value);
  }
  if (isJsonNumber(value)) return renderJsonNumber(value);
  if (Array.isArray(value)) return `[${value.map((item, index) => encodePlainJSON(item, `${path}[${index}]`)).join(",")}]`;
  if (!isObject(value)) invalid(path, "invalid JSON value");
  const members: string[] = [];
  for (const key of Object.keys(value).sort()) {
    assertSafeKey(key);
    const entry = value[key];
    if (entry === undefined) continue;
    members.push(`${JSON.stringify(key)}:${encodePlainJSON(entry, `${path}.${key}`)}`);
  }
  return `{${members.join(",")}}`;
}

function encodeExactJSON(value: ExactJsonValue, path: string): string {
  if (value === null) return "null";
  if (typeof value === "boolean") return value ? "true" : "false";
  if (typeof value === "string") {
    assertUnicodeScalarString(value);
    return JSON.stringify(value);
  }
  if (isJsonNumber(value)) return renderJsonNumber(value);
  if (Array.isArray(value)) return `[${value.map((item, index) => encodeExactJSON(item, `${path}[${index}]`)).join(",")}]`;
  if (!isObject(value)) invalid(path, "invalid exact JSON value");
  const members: string[] = [];
  for (const key of Object.keys(value).sort()) {
    assertSafeKey(key);
    members.push(`${JSON.stringify(key)}:${encodeExactJSON(value[key] as ExactJsonValue, `${path}.${key}`)}`);
  }
  return `{${members.join(",")}}`;
}

function jsonNumberFromToken(token: string): JsonNumber {
  const match = /^(-?)(\d+)(?:\.(\d+))?(?:[eE]([+-]?\d+))?$/.exec(token);
  if (match === null) invalid("$", "invalid JSON number");
  const exponent = Number(match[4] ?? "0");
  if (!Number.isSafeInteger(exponent) || Math.abs(exponent) > 1_000_000) invalid("$", "JSON number exponent is out of range");
  const fraction = match[3] ?? "";
  return jsonNumber(`${match[1] ?? ""}${match[2] ?? ""}${fraction}`, fraction.length - exponent);
}

function normalizeJsonNumber(coefficient: string, scale: number): { coefficient: string; scale: number } {
  if (!/^-?[0-9]+$/.test(coefficient) || !Number.isSafeInteger(scale) || Math.abs(scale) > 1_000_000) invalid("$", "invalid exact JSON number");
  const negative = coefficient.startsWith("-");
  let digits = coefficient.replace(/^-/, "").replace(/^0+(?=\d)/, "");
  if (/^0+$/.test(digits)) return { coefficient: "0", scale: 0 };
  if (scale < 0) {
    digits += "0".repeat(-scale);
    scale = 0;
  }
  while (scale > 0 && digits.endsWith("0")) {
    digits = digits.slice(0, -1);
    scale--;
  }
  return { coefficient: `${negative ? "-" : ""}${digits}`, scale };
}

function renderJsonNumber(value: JsonNumber): string {
  const normalized = normalizeJsonNumber(value.coefficient, value.scale);
  const negative = normalized.coefficient.startsWith("-");
  const digits = normalized.coefficient.replace(/^-/, "");
  if (normalized.scale === 0) return normalized.coefficient;
  const prefix = negative ? "-" : "";
  if (normalized.scale >= digits.length) return `${prefix}0.${"0".repeat(normalized.scale - digits.length)}${digits}`;
  return `${prefix}${digits.slice(0, digits.length - normalized.scale)}.${digits.slice(digits.length - normalized.scale)}`;
}

function validCalendarDate(value: string): boolean {
  const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(value);
  if (match === null) return false;
  const year = Number(match[1]);
  const month = Number(match[2]);
  const day = Number(match[3]);
  if (month < 1 || month > 12 || day < 1) return false;
  const days = [31, (year % 4 === 0 && year % 100 !== 0) || year % 400 === 0 ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
  return day <= (days[month - 1] ?? 0);
}

function validDateTime(value: string): boolean {
  const match = /^(\d{4}-\d{2}-\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?Z$/.exec(value);
  if (match === null || !validCalendarDate(match[1] ?? "")) return false;
  const hour = Number(match[2]);
  const minute = Number(match[3]);
  const second = Number(match[4]);
  if (hour > 23 || minute > 59 || second > 59) return false;
  const fraction = match[5];
  return fraction === undefined || !fraction.endsWith("0");
}

function validCanonicalURL(value: string): boolean {
  if (/[^\x21-\x7e]/.test(value) || value.includes("\\")) return false;
	try { new URL(value); } catch { return false; }
  const match = /^([a-z][a-z0-9+.-]*):\/\/([^/?#]+)(\/[^?#]*)?(?:\?[^#]*)?(?:#.*)?$/.exec(value);
  if (match === null) return false;
  const scheme = match[1] ?? "";
  const authority = match[2] ?? "";
	const at = authority.lastIndexOf("@");
	const userInfo = at < 0 ? "" : authority.slice(0, at);
	const hostAuthority = at < 0 ? authority : authority.slice(at + 1);
	if (userInfo !== "" && !/^[A-Za-z0-9._~!$&'()*+,;=:%-]+$/.test(userInfo)) return false;
  if (hostAuthority.includes("%")) return false;
  const hostPort = /^\[([0-9a-f:.]+)\](?::(\d+))?$/.exec(hostAuthority) ?? /^([a-z0-9.-]+)(?::(\d+))?$/.exec(hostAuthority);
  if (hostPort === null || (hostPort[1] ?? "") === "" || (hostPort[1] ?? "").includes("..")) return false;
  const port = hostPort[2];
  if ((scheme === "http" && port === "80") || (scheme === "https" && port === "443")) return false;
  const path = match[3] ?? "/";
  if (path.split("/").some((segment) => segment === "." || segment === "..")) return false;
  for (const escape of value.matchAll(/%([0-9A-Fa-f]{2})/g)) {
    const hex = escape[1] ?? "";
    if (hex !== hex.toUpperCase() || /[A-Za-z0-9._~-]/.test(String.fromCharCode(Number.parseInt(hex, 16)))) return false;
  }
  return !/%(?![0-9A-F]{2})/.test(value);
}

function assertSafeKey(key: string): void {
  if (forbiddenObjectKeys.has(key)) throw new ClientError("invalid_input", "", "unsafe object key");
  assertUnicodeScalarString(key);
}

function assertUnicodeScalarString(value: string): void {
  for (let index = 0; index < value.length; index++) {
    const code = value.charCodeAt(index);
    if (code >= 0xd800 && code <= 0xdbff) {
      const next = value.charCodeAt(++index);
      if (!(next >= 0xdc00 && next <= 0xdfff)) invalid("$", "unpaired Unicode surrogate");
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      invalid("$", "unpaired Unicode surrogate");
    }
  }
}

function bytesToBase64(bytes: Uint8Array): string {
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary);
}

function base64ToBytes(value: string, path: string): Uint8Array {
  if (!/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(value)) invalid(path, "invalid padded base64");
  const binary = atob(value);
  const bytes = new Uint8Array(binary.length);
  for (let index = 0; index < binary.length; index++) bytes[index] = binary.charCodeAt(index);
  return bytes;
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

function invalid(path: string, message: string): never {
  throw new ClientError("invalid_input", "", `${path}: ${message}`);
}

function safeCause(cause: unknown): unknown {
  return cause instanceof ClientError ? cause : undefined;
}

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

  for (const mapping of binding.headers ?? []) {
    appendHeader(headers, mapping.name, bindingInputField(input, mapping.property), mapping.encoding, mapping.value, registry);
  }


  const cookies: string[] = [];
  for (const mapping of binding.cookies ?? []) {
    appendCookie(cookies, mapping.name, bindingInputField(input, mapping.property), mapping.value, registry);
  }
  if (cookies.length > 0) headers.set("cookie", cookies.join("; "));

  const body = encodeBindingBody(binding, input, headers, registry);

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


      signal: options.signal,

      headers: attemptHeaders,
      body: attemptBody,
      credentials: transport.authentication?.credentials,
      ...(options.keepalive === true ? { keepalive: true } : {}),
    };


    return transport.fetch(transport.baseUrl + path, requestInit);

  };
  let response: Response;
  try {
    response = await sendRequest(authorization);
  } catch (cause) {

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

      throw cause;
    }
    if (refreshed !== undefined && refreshed !== "" && refreshed !== authorization) {
      try { await response.body?.cancel(); } catch { /* Ignore cleanup failure on unauthorized response. */ }
      try {
        response = await sendRequest(refreshed);
      } catch (cause) {

        if (options.signal?.aborted) throw new ClientError("cancelled", binding.address, "request failed", cause);
        if (!isTransportFetchError(cause)) throw cause;
        throw new ClientError("network", binding.address, "request failed", cause);
      }
    }
  }


  return matchResponse(response, binding, registry);

}

export async function matchResponse(
  response: Response,
  binding: BindingCall,
  registry: TypeRegistry,

): Promise<unknown> {
  const cases = binding.responses.filter((candidate) => candidate.status === response.status);
  if (cases.length === 0) {
    if (response.status === 503) {
      throw new ClientError("unavailable", binding.address, "service is unavailable");
    }
    if (response.status === 504) {
      throw new ClientError("timeout", binding.address, "request deadline exceeded");
    }
    throw new ClientError("contract_violation", binding.address, `unexpected response ${response.status}`);
  }

  // A single declared case for the status is unambiguous, so its decode error
  // (which carries the offending field path) is reported instead of a generic one.
  let violation: ClientError | undefined;
  for (const candidate of cases) {
    if (candidate.role !== "failure") continue;
    try {
      const payload = await decodeBindingResponse(response.clone(), candidate, binding, registry);
      if (candidate.problemCode === undefined || !isProblemCode(payload, candidate.problemCode)) continue;
      if (candidate.throwOnMatch) throw new ClientError("server", binding.address, `server returned ${candidate.problemCode}`);
      return { kind: "failure", name: candidate.name, problem: payload };
    } catch (cause) {
      if (!(cause instanceof ClientError) || cause.code !== "contract_violation") throw cause;
      violation = cause;
    }
  }
  const completionMatches: unknown[] = [];
  for (const candidate of cases) {
    if (candidate.role !== "completion") continue;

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
    path = path.replace(`{${mapping.name}}`, encodeRFC3986(encodeHTTPValue(bindingInputField(input, mapping.property), mapping.value, registry)));
  }
  if (binding.pathTail !== undefined) {
    path = appendPathTail(path, bindingInputField(input, binding.pathTail.property), binding.pathTail.value, registry);
  }

  const query: string[] = [];
  for (const mapping of binding.query ?? []) {
    appendQuery(query, mapping.name, bindingInputField(input, mapping.property), mapping.encoding, mapping.value, registry);
  }
  if (query.length > 0) path += `?${query.join("&")}`;

  return path;
}

function encodeBindingBody(binding: BindingCall, input: unknown, headers: Headers, registry: TypeRegistry): BodyInit | undefined {
  const body = binding.body;
  if (body === undefined) return undefined;
  const value = bindingRequestValue(body, input);

  if (body.codec === "multipart") {
    if (body.multipart === undefined) throw new ClientError("invalid_options", binding.address, "multipart requires a declared part schema");
    const encoded = encodeMultipartRequestBody(value, body.multipart, registry);
    headers.set("content-type", encoded.contentType);
    return encoded.body;
  }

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

  for (const header of candidate.headers ?? []) {
    payload = mergeResponseValue(
      payload,
      header.path,
      decodeResponseHeader(response, header.name, header.encoding, header.value, registry, binding.address),
      binding.address,
    );
  }


  for (const cookie of candidate.cookies ?? []) {
    payload = mergeResponseValue(
      payload,
      cookie.path,
      decodeResponseCookie(response, cookie.name, cookie.value, registry, binding.address),
      binding.address,
    );
  }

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
