package workerabi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"scenery.sh/internal/contract"
	"scenery.sh/internal/redact"
)

type Launch struct {
	WorkerSocket  string   `json:"worker_socket"`
	HostSocket    string   `json:"host_socket"`
	Token         string   `json:"token"`
	Identity      Identity `json:"identity"`
	ParentDeathFD int      `json:"parent_death_fd,omitempty"`
}

func ReadLaunch(args []string) (Launch, error) {
	if len(args) != 1 {
		return Launch{}, fmt.Errorf("worker requires one private launch file")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return Launch{}, err
	}
	var launch Launch
	if err := jsonv2.Unmarshal(data, &launch, jsonv2.RejectUnknownMembers(true)); err != nil {
		return Launch{}, fmt.Errorf("decode worker launch: %w", err)
	}
	if launch.Identity.ABI != Version || len(launch.Token) < 32 || launch.WorkerSocket == "" || launch.HostSocket == "" {
		return Launch{}, fmt.Errorf("invalid worker launch configuration")
	}
	return launch, nil
}

// Handler serves an initialized single-service worker. It rejects mismatches
// before calling the operation adapter and keeps the request context alive
// through streaming.
func (launch Launch) Handler(invoke func(context.Context, Invocation) (Result, error)) http.Handler {
	return launch.HandlerForServices(map[string]bool{launch.Identity.Service: true}, invoke)
}

// HandlerForServices serves an initialized worker hosting one or more declared
// services (for co-located `worker_group` processes), rejecting invocations for
// services not in the hosted allowlist.
func (launch Launch) HandlerForServices(hosted map[string]bool, invoke func(context.Context, Invocation) (Result, error)) http.Handler {
	var active sync.Map // map[string]context.CancelCauseFunc
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		auth := request.Header.Values("Authorization")
		if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+launch.Token)) != 1 {
			writeFault(w, http.StatusUnauthorized)
			return
		}
		w.Header().Set(ContractHeader, launch.Identity.ContractRevision)
		w.Header().Set(ImplementationHeader, launch.Identity.ImplementationRevision)
		switch {
		case request.Method == http.MethodGet && request.URL.Path == ReadyPath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(launch.Identity)
		case request.Method == http.MethodPost && request.URL.Path == InvokePath:
			launch.serveInvocation(w, request, hosted, invoke, &active)
		case request.Method == http.MethodPost && request.URL.Path == CancelPath:
			launch.serveCancel(w, request, &active)
		default:
			writeFault(w, http.StatusNotFound)
		}
	})
}

func (launch Launch) serveCancel(w http.ResponseWriter, request *http.Request, active *sync.Map) {
	var req CancelRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, 4096))
	if err != nil || jsonv2.Unmarshal(body, &req, jsonv2.RejectUnknownMembers(true)) != nil || req.Scope == "" {
		writeFault(w, http.StatusBadRequest)
		return
	}
	reason, ok := contract.ParseCancelReason(req.Cause)
	if !ok {
		writeFault(w, http.StatusBadRequest)
		return
	}
	if entry, found := active.Load(req.Scope); found {
		if cancel, ok := entry.(context.CancelCauseFunc); ok {
			cancel(contract.CancelError(reason))
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func readStreamedInvocation(w http.ResponseWriter, request *http.Request) (Invocation, error) {
	var sizeBuf [4]byte
	if _, err := io.ReadFull(request.Body, sizeBuf[:]); err != nil {
		return Invocation{}, err
	}
	metaLen := int64(binary.BigEndian.Uint32(sizeBuf[:]))
	if metaLen <= 0 || metaLen > MaxMetadataBytes {
		return Invocation{}, fmt.Errorf("invalid streamed invocation metadata length")
	}
	meta := make([]byte, metaLen)
	if _, err := io.ReadFull(request.Body, meta); err != nil {
		return Invocation{}, err
	}
	var invocation Invocation
	if err := jsonv2.Unmarshal(meta, &invocation, jsonv2.RejectUnknownMembers(true)); err != nil || len(invocation.Input) == 0 {
		return Invocation{}, fmt.Errorf("invalid streamed invocation metadata")
	}
	streamSize, err := strconv.ParseInt(strings.TrimSpace(request.Header.Get(StreamSizeHeader)), 10, 64)
	if err != nil || streamSize < 0 || streamSize > MaxStreamedBodyBytes {
		return Invocation{}, fmt.Errorf("invalid streamed body size")
	}
	// Stream raw bytes directly into a quoted base64 JSON literal so the worker
	// avoids holding simultaneous raw, base64-string, and marshaled copies.
	encodedLen := base64.StdEncoding.EncodedLen(int(streamSize))
	var encodedBuf bytes.Buffer
	encodedBuf.Grow(encodedLen + 2)
	encodedBuf.WriteByte('"')
	encoder := base64.NewEncoder(base64.StdEncoding, &encodedBuf)
	limited := http.MaxBytesReader(w, request.Body, streamSize+1)
	copied, err := io.CopyBuffer(encoder, io.LimitReader(limited, streamSize+1), make([]byte, 64<<10))
	if err != nil {
		return Invocation{}, err
	}
	if copied != streamSize {
		return Invocation{}, fmt.Errorf("streamed body size mismatch")
	}
	if err := encoder.Close(); err != nil {
		return Invocation{}, err
	}
	encodedBuf.WriteByte('"')
	encodedJSON := json.RawMessage(encodedBuf.Bytes())
	field := strings.TrimSpace(request.Header.Get(StreamFieldHeader))
	if field == "" {
		invocation.Input = encodedJSON
		return invocation, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(invocation.Input, &obj); err != nil || obj == nil {
		return Invocation{}, fmt.Errorf("streamed invocation input must be an object")
	}
	obj[field] = encodedJSON
	merged, err := json.Marshal(obj)
	if err != nil {
		return Invocation{}, err
	}
	invocation.Input = merged
	return invocation, nil
}

func (launch Launch) serveInvocation(w http.ResponseWriter, request *http.Request, hosted map[string]bool, invoke func(context.Context, Invocation) (Result, error), active *sync.Map) {
	var invocation Invocation
	if strings.HasPrefix(strings.TrimSpace(request.Header.Get("Content-Type")), StreamMediaType) {
		var err error
		invocation, err = readStreamedInvocation(w, request)
		if err != nil {
			writeFault(w, http.StatusBadRequest)
			return
		}
	} else {
		body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, MaxMetadataBytes))
		if err != nil || jsonv2.Unmarshal(body, &invocation, jsonv2.RejectUnknownMembers(true)) != nil || len(invocation.Input) == 0 {
			writeFault(w, http.StatusBadRequest)
			return
		}
	}
	if !hosted[invocation.Service] || invocation.Context.ContractRevision != launch.Identity.ContractRevision {
		writeFault(w, http.StatusConflict)
		return
	}
	if invocation.Mode != "direct" && invocation.Mode != "durable" || invocation.Context.InvocationID == "" || invocation.Context.Scope == "" {
		writeFault(w, http.StatusBadRequest)
		return
	}
	ctx, cancelScope := context.WithCancelCause(request.Context())
	active.Store(invocation.Context.Scope, cancelScope)
	defer func() {
		active.Delete(invocation.Context.Scope)
		cancelScope(nil)
	}()
	if deadline := invocation.Context.Deadline; deadline != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(ctx, *deadline, contract.ErrCanceledTimeout)
		defer cancel()
	}
	result, err := callOperation(ctx, invocation, invoke)
	if result.Stream != nil {
		closeStream := sync.OnceFunc(func() { _ = result.Stream.Close() })
		stop := context.AfterFunc(ctx, closeStream)
		defer closeStream()
		defer stop()
	}
	if err != nil {
		logInvocationFailure(ctx, invocation, "worker invocation failed", err)
		writeFault(w, http.StatusInternalServerError)
		return
	}
	if result.Suspended {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"suspended":true}`))
		return
	}
	if len(result.Outcome) == 0 || result.Stream != nil && result.StreamSize < 0 || result.Stream != nil && result.Events != nil || result.ObjectRef != nil && (result.Stream != nil || result.Events != nil) {
		logInvocationFailure(ctx, invocation, "worker returned invalid invocation result", fmt.Errorf(
			"outcome_bytes=%d has_stream=%t stream_size=%d has_events=%t has_object=%t",
			len(result.Outcome), result.Stream != nil, result.StreamSize, result.Events != nil, result.ObjectRef != nil,
		))
		writeFault(w, http.StatusInternalServerError)
		return
	}
	if result.ObjectRef != nil {
		objectMetadata, err := jsonv2.Marshal(struct {
			Outcome json.RawMessage `json:"outcome"`
			Object  *ObjectRef      `json:"object"`
		}{Outcome: result.Outcome, Object: result.ObjectRef})
		if err != nil || len(objectMetadata) > MaxMetadataBytes {
			logInvocationFailure(ctx, invocation, "worker failed to encode object response metadata", err)
			writeFault(w, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", ObjectMediaType)
		_, _ = w.Write(objectMetadata)
		return
	}
	metadata, err := jsonv2.Marshal(struct {
		Outcome json.RawMessage `json:"outcome"`
	}{Outcome: result.Outcome})
	if err != nil {
		logInvocationFailure(ctx, invocation, "worker failed to encode invocation metadata", err)
		writeFault(w, http.StatusInternalServerError)
		return
	}
	if len(metadata) > MaxMetadataBytes {
		logInvocationFailure(ctx, invocation, "worker invocation metadata exceeded limit", fmt.Errorf(
			"metadata_bytes=%d max_bytes=%d", len(metadata), MaxMetadataBytes,
		))
		writeFault(w, http.StatusInternalServerError)
		return
	}
	if result.Events != nil {
		w.Header().Set("Content-Type", EventsMediaType)
		header := binary.BigEndian.AppendUint32(nil, uint32(len(metadata)))
		if _, err := w.Write(header); err != nil {
			return
		}
		if _, err := w.Write(metadata); err != nil {
			return
		}
		controller := http.NewResponseController(w)
		if err := controller.Flush(); err != nil {
			return
		}
		if err := runEventProducer(ctx, result.Events, func(data []byte, id, event string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			line, err := encodeEventLine(data, id, event)
			if err != nil {
				return err
			}
			if _, err := w.Write(line); err != nil {
				return err
			}
			return controller.Flush()
		}); err != nil {
			if !errors.Is(err, context.Canceled) {
				logInvocationFailure(ctx, invocation, "worker event stream failed", err)
			}
			panic(http.ErrAbortHandler)
		}
		return
	}
	if result.Stream == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(metadata)
		return
	}
	w.Header().Set("Content-Type", StreamMediaType)
	w.Header().Set(StreamSizeHeader, strconv.FormatInt(result.StreamSize, 10))
	header := binary.BigEndian.AppendUint32(nil, uint32(len(metadata)))
	if _, err := w.Write(header); err != nil {
		return
	}
	if _, err := w.Write(metadata); err != nil {
		return
	}
	if err := http.NewResponseController(w).Flush(); err != nil {
		return
	}
	if _, err := io.CopyN(w, result.Stream, result.StreamSize); err != nil {
		if ctx.Err() == nil {
			logInvocationFailure(ctx, invocation, "worker byte stream failed", err)
		}
		// Reset a partially written stream rather than finish it successfully.
		panic(http.ErrAbortHandler)
	}
}

type panicError struct {
	value any
	stack []byte
}

func (e *panicError) Error() string {
	return fmt.Sprintf("panic: %v", e.value)
}

func (e *panicError) Is(target error) bool {
	return target == ErrImplementation
}

func logInvocationFailure(ctx context.Context, invocation Invocation, message string, err error) {
	attrs := []any{
		"service", invocation.Service,
		"operation", invocation.Operation,
		"invocation_id", invocation.Context.InvocationID,
	}
	if traceID := traceIDFromTraceparent(invocation.Context.Traceparent); traceID != "" {
		attrs = append(attrs, "trace_id", traceID)
	}
	var panicked *panicError
	if errors.As(err, &panicked) {
		attrs = append(attrs,
			"panic", redact.String(fmt.Sprint(panicked.value)),
			"stack", redact.String(string(panicked.stack)),
		)
	} else if err != nil {
		attrs = append(attrs, "err", redact.String(err.Error()))
	}
	slog.ErrorContext(ctx, message, attrs...)
}

func traceIDFromTraceparent(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	parts := strings.Split(value, "-")
	if len(parts) == 4 && parts[1] != "" {
		return parts[1]
	}
	return value
}

func callOperation(ctx context.Context, invocation Invocation, invoke func(context.Context, Invocation) (Result, error)) (result Result, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = &panicError{value: recovered, stack: debug.Stack()}
		}
	}()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return invoke(ctx, invocation)
}

func writeFault(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":"worker request failed"}`)
}

func runEventProducer(
	ctx context.Context,
	produce func(context.Context, func([]byte, string, string) error) error,
	emit func([]byte, string, string) error,
) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = &panicError{value: recovered, stack: debug.Stack()}
		}
	}()
	return produce(ctx, emit)
}

func encodeEventLine(data []byte, id, event string) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty event payload")
	}
	if strings.ContainsAny(id, "\r\n\x00") || strings.ContainsAny(event, "\r\n\x00") {
		return nil, fmt.Errorf("event metadata contains forbidden control character")
	}
	frame := struct {
		Data  json.RawMessage `json:"data"`
		ID    string          `json:"id,omitempty"`
		Event string          `json:"event,omitempty"`
	}{
		Data:  json.RawMessage(data),
		ID:    id,
		Event: event,
	}
	line, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}
