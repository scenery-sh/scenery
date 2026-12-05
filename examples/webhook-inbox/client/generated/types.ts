// Code generated for the application. DO NOT EDIT.

declare const jsonNumberBrand: unique symbol;
export type JsonValue = null | boolean | number | string | readonly JsonValue[] | { readonly [key: string]: JsonValue };
export type ExactJsonValue = null | boolean | string | JsonNumber | readonly ExactJsonValue[] | { readonly [key: string]: ExactJsonValue };
export interface JsonNumber { readonly coefficient: string; readonly scale: number; readonly [jsonNumberBrand]: true }
export type Unit = Readonly<Record<never, never>>;
export type UUIDString = string & { readonly __uuid: unique symbol };
export type DateString = string & { readonly __date: unique symbol };
export type DateTimeString = string & { readonly __datetime: unique symbol };
export type DurationString = string & { readonly __duration: unique symbol };
export type DecimalString = string & { readonly __decimal: unique symbol };
export type URLString = string & { readonly __url: unique symbol };
export type RelativePathString = string & { readonly __relativePath: unique symbol };
export interface Problem { readonly code: string; readonly message: string; readonly path?: string }
export interface EnqueueReceipt { readonly durableIdentity: string; readonly executionId: string; readonly acceptedRevision: string; readonly statusUrl?: URLString }

export interface Event {
  readonly eventId: string;
  readonly payload: string;
}

export interface Lookup {
  readonly eventId: string;
}

export interface ProcessedEvent {
  readonly eventId: string;
  readonly payload: string;
  readonly sha256: string;
}

export type ProcessInput = Event;

export type ProcessOutcome =
  | { readonly kind: "result"; readonly name: "processed"; readonly value: ProcessedEvent }
  | { readonly kind: "enqueue"; readonly name: "accepted"; readonly receipt: EnqueueReceipt }
  | { readonly kind: "failure"; readonly name: "invalid_request"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "not_acceptable"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "payload_too_large"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "rate_limited"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "rejected"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "unsupported_media_type"; readonly problem: Problem }
;

export type StatusInput = Lookup;

export type StatusOutcome =
  | { readonly kind: "result"; readonly name: "missing"; readonly value: Lookup }
  | { readonly kind: "result"; readonly name: "processed"; readonly value: ProcessedEvent }
  | { readonly kind: "failure"; readonly name: "forbidden"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "invalid_request"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "not_acceptable"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "rate_limited"; readonly problem: Problem }
  | { readonly kind: "failure"; readonly name: "unauthenticated"; readonly problem: Problem }
;
