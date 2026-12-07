package shared

import (
	"context"
	"io"
)

// ObjectRef instructs the Host to stream an authorized storage object directly
// to the HTTP client without routing its bytes through the worker process.
type ObjectRef struct {
	Store              string `json:"store"`
	Key                string `json:"key"`
	TenantID           string `json:"tenant_id,omitempty"`
	CacheControl       string `json:"cache_control,omitempty"`
	ContentDisposition string `json:"content_disposition,omitempty"`
	ContentType        string `json:"content_type,omitempty"`
}

// StagedObjectRef describes an HTTP upload body streamed directly into Host
// staging storage without buffering its bytes in RAM or copying them through
// the Worker ABI JSON envelope.
type StagedObjectRef struct {
	StagingID   string `json:"staging_id"`
	Store       string `json:"store,omitempty"`
	TenantID    string `json:"tenant_id,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
	Filename    string `json:"filename,omitempty"`
}

type stagedUploadContextKey struct{}

// WithStagedUpload attaches a Host-staged upload reference to ctx.
func WithStagedUpload(ctx context.Context, ref StagedObjectRef) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, stagedUploadContextKey{}, ref)
}

// StagedUpload returns the Host-staged upload reference for the active
// invocation, if the Host streamed the HTTP request body to staging storage.
func StagedUpload(ctx context.Context) (StagedObjectRef, bool) {
	if ctx == nil {
		return StagedObjectRef{}, false
	}
	ref, ok := ctx.Value(stagedUploadContextKey{}).(StagedObjectRef)
	if !ok || ref.StagingID == "" {
		return StagedObjectRef{}, false
	}
	return ref, true
}

// ByteStream is an exact-length response body whose reader ownership
// transfers to Scenery after a successful streaming handler return, or a
// Host-served ObjectRef for zero-copy streaming with native ETag/Range.
type ByteStream struct {
	Reader    io.ReadCloser
	Size      int64
	ObjectRef *ObjectRef
}

func NewByteStream(reader io.ReadCloser, size int64) ByteStream {
	return ByteStream{Reader: reader, Size: size}
}

func NewObjectStream(ref ObjectRef) ByteStream {
	cp := ref
	return ByteStream{ObjectRef: &cp}
}

func (stream *ByteStream) Close() error {
	if stream == nil || stream.Reader == nil {
		return nil
	}
	reader := stream.Reader
	stream.Reader = nil
	return reader.Close()
}

// Event is a single server-sent event item emitted by a stream_out operation.
type Event[T any] struct {
	Data  T
	ID    string
	Event string
}

// EventSender writes typed events to an open stream_out response.
// Send returns a non-nil error if the client disconnects or the stream ends.
type EventSender[T any] interface {
	Send(ctx context.Context, data T) error
	SendEvent(ctx context.Context, event Event[T]) error
}

// RawEventEmit writes one already-encoded canonical JSON event payload to the worker ABI transport.
type RawEventEmit = func(data []byte, id, event string) error

// RawEventProducer streams encoded events until EOF, cancellation, or error.
type RawEventProducer = func(ctx context.Context, emit RawEventEmit) error

// EventStream produces typed server-sent events after a successful stream_out handler return.
type EventStream[T any] struct {
	produce func(ctx context.Context, send EventSender[T]) error
}

// NewEventStream builds an EventStream from a producer function that pushes events to send.
func NewEventStream[T any](produce func(ctx context.Context, send EventSender[T]) error) EventStream[T] {
	return EventStream[T]{produce: produce}
}

// IsSet reports whether the EventStream carries a producer.
func (stream EventStream[T]) IsSet() bool {
	return stream.produce != nil
}

// Bind adapts a typed EventStream into a raw worker-ABI producer using encode.
func (stream EventStream[T]) Bind(encode func(T) ([]byte, error)) RawEventProducer {
	if stream.produce == nil {
		return nil
	}
	return func(ctx context.Context, emit RawEventEmit) error {
		return stream.produce(ctx, typedEventSender[T]{encode: encode, emit: emit})
	}
}

type typedEventSender[T any] struct {
	encode func(T) ([]byte, error)
	emit   RawEventEmit
}

func (sender typedEventSender[T]) Send(ctx context.Context, data T) error {
	return sender.SendEvent(ctx, Event[T]{Data: data})
}

func (sender typedEventSender[T]) SendEvent(ctx context.Context, event Event[T]) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := sender.encode(event.Data)
	if err != nil {
		return err
	}
	return sender.emit(encoded, event.ID, event.Event)
}
