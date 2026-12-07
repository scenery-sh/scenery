package generate

func renderTSRuntimeTypes() string {
	return `// Code generated for the application. DO NOT EDIT.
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

/*__scenery_runtime_retry_start__*/
export interface RetryRuntime {
  readonly now: () => number;
  readonly sleep: (milliseconds: number, signal?: AbortSignal) => Promise<void>;
}

export interface RetryPolicy {
  readonly maximumAttempts: number;
  readonly statuses: readonly number[];
  readonly maximumDelayMilliseconds: number;
}
/*__scenery_runtime_retry_end__*/

/*__scenery_runtime_multipart_start__*/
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
/*__scenery_runtime_multipart_end__*/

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
/*__scenery_runtime_retry_start__*/
  readonly retryRuntime?: RetryRuntime;
  readonly retry?: RetryPolicy;
/*__scenery_runtime_retry_end__*/
}

export interface BindingFieldMapping {
  readonly name: string;
  readonly property: string;
  readonly value: TypeDescriptor;
}

/*__scenery_runtime_query_start__*/
export interface BindingQueryMapping extends BindingFieldMapping {
  readonly encoding: string;
}
/*__scenery_runtime_query_end__*/

/*__scenery_runtime_request_header_start__*/
export interface BindingHeaderMapping extends BindingFieldMapping {
  readonly encoding: string;
}
/*__scenery_runtime_request_header_end__*/

export interface BindingRequestBody {
  readonly codec: string;
  readonly value: TypeDescriptor;
  readonly contentType?: string;
  readonly property?: string;
  readonly select?: readonly string[];
/*__scenery_runtime_multipart_start__*/
  readonly multipart?: MultipartBodyDescriptor;
/*__scenery_runtime_multipart_end__*/
}

export interface BindingResponseBody {
  readonly codec: string;
  readonly producedMediaTypes: readonly string[];
  readonly path: readonly string[];
  readonly value: TypeDescriptor;
}

/*__scenery_runtime_response_header_start__*/
export interface BindingResponseHeader {
  readonly name: string;
  readonly encoding: string;
  readonly path: readonly string[];
  readonly value: TypeDescriptor;
}
/*__scenery_runtime_response_header_end__*/

/*__scenery_runtime_response_cookie_start__*/
export interface BindingResponseCookie {
  readonly name: string;
  readonly path: readonly string[];
  readonly value: TypeDescriptor;
}
/*__scenery_runtime_response_cookie_end__*/

export interface BindingResponseCase {
  readonly status: number;
  readonly role: "failure" | "completion";
  readonly kind: "result" | "error" | "failure" | "enqueue";
  readonly name: string;
  readonly problemCode?: string;
  readonly throwOnMatch?: boolean;
  readonly body?: BindingResponseBody;
/*__scenery_runtime_response_header_start__*/
  readonly headers?: readonly BindingResponseHeader[];
/*__scenery_runtime_response_header_end__*/
/*__scenery_runtime_response_cookie_start__*/
  readonly cookies?: readonly BindingResponseCookie[];
/*__scenery_runtime_response_cookie_end__*/
}

export interface BindingCall {
  readonly address: string;
  readonly method: string;
  readonly path: string;
  readonly pathParameters?: readonly BindingFieldMapping[];
  readonly pathTail?: BindingFieldMapping;
/*__scenery_runtime_query_start__*/
  readonly query?: readonly BindingQueryMapping[];
/*__scenery_runtime_query_end__*/
/*__scenery_runtime_request_header_start__*/
  readonly headers?: readonly BindingHeaderMapping[];
/*__scenery_runtime_request_header_end__*/
/*__scenery_runtime_request_cookie_start__*/
  readonly cookies?: readonly BindingFieldMapping[];
/*__scenery_runtime_request_cookie_end__*/
  readonly body?: BindingRequestBody;
/*__scenery_runtime_sse_start__*/
  readonly streamOut?: true;
/*__scenery_runtime_sse_end__*/
  readonly responseLimitBytes: number;
  readonly responses: readonly BindingResponseCase[];
}

`
}
