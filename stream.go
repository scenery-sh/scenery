package scenery

import (
	"context"
	"io"

	"scenery.sh/runtime/shared"
)

// ByteStream is an exact-length HTTP response body or a zero-copy Host-served
// storage object reference. A successful streaming handler transfers ownership
// of Reader to Scenery, which always closes it.
type ByteStream = shared.ByteStream

// ObjectRef describes a storage object served directly by the Host with native
// ETag/304 and HTTP Range (206) support.
type ObjectRef = shared.ObjectRef

// StagedObjectRef describes an HTTP upload body streamed directly into Host
// staging storage without buffering its bytes in RAM.
type StagedObjectRef = shared.StagedObjectRef

// StagedUpload returns the Host-staged upload reference attached to the
// current invocation context, if present.
func StagedUpload(ctx context.Context) (StagedObjectRef, bool) {
	return shared.StagedUpload(ctx)
}

// ObjectStreamOption customizes a Host-served ObjectStream.
type ObjectStreamOption func(*ObjectRef)

func WithObjectTenant(tenantID string) ObjectStreamOption {
	return func(r *ObjectRef) { r.TenantID = tenantID }
}

func WithObjectCacheControl(cacheControl string) ObjectStreamOption {
	return func(r *ObjectRef) { r.CacheControl = cacheControl }
}

func WithObjectContentDisposition(disposition string) ObjectStreamOption {
	return func(r *ObjectRef) { r.ContentDisposition = disposition }
}

func WithObjectContentType(contentType string) ObjectStreamOption {
	return func(r *ObjectRef) { r.ContentType = contentType }
}

func NewByteStream(reader io.ReadCloser, size int64) ByteStream {
	return shared.NewByteStream(reader, size)
}

// NewObjectStream returns a ByteStream that delegates streaming of (store, key)
// directly to the Scenery Host with native conditional GET and byte-range support.
func NewObjectStream(store, key string, opts ...ObjectStreamOption) ByteStream {
	ref := ObjectRef{Store: store, Key: key}
	for _, opt := range opts {
		if opt != nil {
			opt(&ref)
		}
	}
	return shared.NewObjectStream(ref)
}

// Event is a single typed server-sent event item emitted by a stream_out operation.
type Event[T any] = shared.Event[T]

// EventSender writes typed events to an open stream_out response.
type EventSender[T any] = shared.EventSender[T]

// EventStream produces typed server-sent events for a stream_out HTTP binding.
type EventStream[T any] = shared.EventStream[T]

// NewEventStream constructs an EventStream from a producer function.
func NewEventStream[T any](produce func(ctx context.Context, send EventSender[T]) error) EventStream[T] {
	return shared.NewEventStream(produce)
}
