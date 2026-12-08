package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/postgresdb"
	"scenery.sh/internal/runtimeapi"
	"scenery.sh/internal/workerabi"
	"scenery.sh/runtime/shared"
)

// workerShutdownGrace bounds the drain of the worker's listener and the
// shutdown of its services.
const workerShutdownGrace = 5 * time.Second

// RawEventProducer is the worker-ABI event streaming callback registered by generated adapters.
type RawEventProducer = shared.RawEventProducer

// RegisterWorkerOperation installs a generated, typed operation adapter in
// the worker. The Host owns its bindings and execution policy.
func RegisterWorkerOperation(address string, invoke func(context.Context, []byte) ([]byte, shared.ByteStream, error)) error {
	global.mu.Lock()
	defer global.mu.Unlock()
	if address == "" || invoke == nil || global.workerOperations[address] != nil || global.workerEventOperations[address] != nil {
		return fmt.Errorf("invalid or duplicate worker operation %q", address)
	}
	if global.workerOperations == nil {
		global.workerOperations = make(map[string]func(context.Context, []byte) ([]byte, shared.ByteStream, error))
	}
	global.workerOperations[address] = invoke
	return nil
}

// RegisterWorkerEventOperation installs a generated, typed stream_out operation
// adapter in the worker.
func RegisterWorkerEventOperation(address string, invoke func(context.Context, []byte) ([]byte, RawEventProducer, error)) error {
	global.mu.Lock()
	defer global.mu.Unlock()
	if address == "" || invoke == nil || global.workerOperations[address] != nil || global.workerEventOperations[address] != nil {
		return fmt.Errorf("invalid or duplicate worker operation %q", address)
	}
	if global.workerEventOperations == nil {
		global.workerEventOperations = make(map[string]func(context.Context, []byte) ([]byte, RawEventProducer, error))
	}
	global.workerEventOperations[address] = invoke
	return nil
}

// MainGoWorker runs the service on its private Worker ABI v1 listener.
func MainGoWorker(cfg AppConfig, service string) (err error) {
	return MainGoWorkerGroup(cfg, service, []string{service})
}

// MainGoWorkerGroup runs one or more co-located Go services on a single
// private Worker ABI v1 listener while preserving per-invocation service
// identity and Host capability scoping.
func MainGoWorkerGroup(cfg AppConfig, identityService string, services []string) (err error) {
	launch, err := workerabi.ReadLaunch(os.Args[1:])
	if err != nil {
		return err
	}
	bundle := CurrentLinkedContractBundle()
	hosted := make(map[string]bool, len(services)+1)
	hosted[identityService] = true
	for _, svc := range services {
		if svc != "" {
			hosted[svc] = true
		}
	}
	allowedServices, identityOK := matchWorkerLaunchIdentity(launch.Identity.Service, identityService, hosted)
	if !identityOK || launch.Identity.ContractRevision != bundle.ContractRevision ||
		launch.Identity.ImplementationRevision != bundle.ImplementationRevision {
		return fmt.Errorf("worker launch does not match linked service identity")
	}
	hosted = allowedServices
	SetAppConfig(cfg)
	stopReporting := startDevelopmentReporting(cfg)
	defer stopReporting()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	runCtx := ctx
	defer cancel()
	if launch.ParentDeathFD > 0 {
		defer watchWorkerParentFD(launch.ParentDeathFD, cancel)()
	}
	defer startSupervisorParentMonitor(cancel)()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), workerShutdownGrace)
		defer cancel()
		err = errors.Join(err, ShutdownServices(shutdown))
	}()
	if err := InitializeServices(); err != nil {
		return err
	}

	capabilities := workerabi.NewTransport(launch.HostSocket)
	defer capabilities.CloseIdleConnections()
	server := &http.Server{Protocols: workerabi.Protocols(), Handler: launch.HandlerForServices(hosted, func(ctx context.Context, invocation workerabi.Invocation) (workerabi.Result, error) {
		ctx = context.WithValue(ctx, workerCapabilitiesKey{}, &workerCapabilities{scope: invocation.Context.Scope, token: launch.Token, transport: capabilities})
		return invokeGoWorker(ctx, invocation)
	})}
	listener, err := listenRuntime("unix", launch.WorkerSocket)
	if err != nil {
		return err
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-runCtx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), workerShutdownGrace)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return errors.Join(err, server.Close())
		}
		return nil
	}
}

// workerInvocationMetadata carries request information shared by workers in
// the ABI's optional metadata field. Authentication credentials stay at ingress.
type workerInvocationMetadata struct {
	LogsEnabled  bool               `json:"logs_enabled,omitempty"`
	ParentSpanID string             `json:"parent_span_id,omitempty"`
	Module       string             `json:"module,omitempty"`
	ServiceName  string             `json:"service_name,omitempty"`
	AuthDataKind string             `json:"auth_data_kind,omitempty"`
	AuthData     json.RawMessage    `json:"auth_data,omitempty"`
	Caller       string             `json:"caller_binding,omitempty"`
	Deployment   string             `json:"deployment,omitempty"`
	TraceID      string             `json:"trace_id,omitempty"`
	Started      time.Time          `json:"started,omitzero"`
	Type         shared.RequestType `json:"request_type,omitempty"`
	// The HTTP request admitted at ingress, as CurrentRequest reports it.
	Method             string            `json:"method,omitempty"`
	Path               string            `json:"path,omitempty"`
	PathParams         []workerPathParam `json:"path_params,omitempty"`
	Headers            http.Header       `json:"headers,omitempty"`
	API                *workerAPIDesc    `json:"api,omitempty"`
	CronIdempotencyKey string            `json:"cron_idempotency_key,omitempty"`
	TestBranchDBURL    string            `json:"test_branch_db_url,omitempty"`
}

type workerAPIDesc struct {
	Exposed      bool `json:"exposed"`
	AuthRequired bool `json:"auth_required"`
}

// SetWorkerRequestPayload attaches the decoded typed input to the active worker
// request context so handlers reading CurrentRequest().Payload observe it.
func SetWorkerRequestPayload(ctx context.Context, payload any) {
	if state := stateFromContext(ctx); state != nil {
		state.request.Payload = payload
	}
}

func watchWorkerParentFD(fd int, cancel context.CancelFunc) func() {
	file := os.NewFile(uintptr(fd), "worker-parent")
	if file == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		var buf [1]byte
		_, _ = file.Read(buf[:])
		select {
		case <-done:
		default:
			cancel()
		}
	}()
	return func() {
		close(done)
		_ = file.Close()
	}
}

// workerPathParam keeps the route order of path parameters on the wire.
type workerPathParam struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func invokeGoWorker(ctx context.Context, invocation workerabi.Invocation) (workerabi.Result, error) {
	global.mu.RLock()
	operation := global.workerOperations[invocation.Operation]
	eventOperation := global.workerEventOperations[invocation.Operation]
	global.mu.RUnlock()
	if operation == nil && eventOperation == nil {
		return workerabi.Result{}, fmt.Errorf("worker operation is not registered")
	}
	ctx, state, err := goWorkerContext(ctx, invocation)
	if err != nil {
		return workerabi.Result{}, err
	}
	defer enterState(state)()
	if eventOperation != nil {
		outcome, events, err := eventOperation(ctx, invocation.Input)
		if events != nil {
			rawEvents := events
			events = func(streamCtx context.Context, emit func([]byte, string, string) error) error {
				// Preserve the enriched invocation context (capabilities, invocation
				// token, auth, request state) while honoring stream cancellation.
				producerCtx := ctx
				if streamCtx != nil && streamCtx != ctx {
					var cancel context.CancelFunc
					producerCtx, cancel = context.WithCancel(ctx)
					defer cancel()
					stop := context.AfterFunc(streamCtx, cancel)
					defer stop()
				}
				defer enterState(state)()
				return rawEvents(producerCtx, emit)
			}
		}
		return workerabi.Result{Outcome: outcome, Events: events}, err
	}
	outcome, stream, err := operation(ctx, invocation.Input)
	if errors.Is(err, appsdk.ErrSuspended) {
		_ = stream.Close()
		return workerabi.Result{Suspended: true}, nil
	}
	var objRef *workerabi.ObjectRef
	if stream.ObjectRef != nil {
		objRef = &workerabi.ObjectRef{
			Store:              stream.ObjectRef.Store,
			Key:                stream.ObjectRef.Key,
			TenantID:           stream.ObjectRef.TenantID,
			CacheControl:       stream.ObjectRef.CacheControl,
			ContentDisposition: stream.ObjectRef.ContentDisposition,
			ContentType:        stream.ObjectRef.ContentType,
		}
	}
	return workerabi.Result{Outcome: outcome, Stream: stream.Reader, StreamSize: stream.Size, ObjectRef: objRef}, err
}

func goWorkerContext(ctx context.Context, invocation workerabi.Invocation) (context.Context, *requestState, error) {
	wire := invocation.Context
	var metadata workerInvocationMetadata
	if len(wire.Metadata) != 0 {
		if err := json.Unmarshal(wire.Metadata, &metadata); err != nil {
			return ctx, nil, err
		}
	}
	auth, err := decodeProcessLinkAuth(processLinkAuth{UID: wire.Principal, DataKind: metadata.AuthDataKind, Data: metadata.AuthData})
	if err != nil {
		return ctx, nil, err
	}
	traceID, spanID, hasTrace := parseTraceParent(wire.Traceparent)
	if !hasTrace {
		traceID = metadata.TraceID
	}
	deadline, _ := ctx.Deadline()
	if metadata.Started.IsZero() {
		metadata.Started = time.Now()
	}
	if metadata.Type == "" {
		metadata.Type = shared.InternalCall
		if invocation.Mode == "durable" {
			metadata.Type = shared.DurableCall
		}
	}
	token := runtimeapi.NewInvocationWithMetadata(runtimeapi.InvocationMetadata{
		ID: wire.InvocationID, Principal: wire.Principal, TenantID: wire.TenantID, TraceID: traceID, Deadline: deadline,
		CallerBinding: metadata.Caller, ExecutionID: wire.ExecutionID, Locale: wire.Locale, Deployment: metadata.Deployment,
	})
	state := &requestState{started: metadata.Started, auth: auth, invocation: token, processGeneration: wire.Generation, traceEnabled: hasTrace, logsEnabled: metadata.LogsEnabled,
		workerRuntime: "go", workerModule: metadata.Module}
	// Header names are case-insensitive on the wire; Go reads canonical keys.
	headers := make(http.Header, len(metadata.Headers))
	for name, values := range metadata.Headers {
		for _, value := range values {
			headers.Add(name, value)
		}
	}
	var pathParams shared.PathParams
	for _, param := range metadata.PathParams {
		pathParams = append(pathParams, shared.PathParam{Name: param.Name, Value: param.Value})
	}
	var apiDesc *shared.APIDesc
	if metadata.API != nil {
		apiDesc = &shared.APIDesc{Exposed: metadata.API.Exposed, AuthRequired: metadata.API.AuthRequired}
	} else {
		apiDesc = &shared.APIDesc{Exposed: false, AuthRequired: wire.Principal != ""}
	}
	state.request = shared.Request{
		Type: metadata.Type, Started: metadata.Started, InvocationID: wire.InvocationID, TraceID: traceID, Headers: headers,
		CallerBinding: metadata.Caller, ExecutionID: wire.ExecutionID, Locale: wire.Locale, Deployment: metadata.Deployment,
		Deadline: deadline, Service: metadata.ServiceName, Endpoint: invocation.Operation,
		Method: metadata.Method, Path: metadata.Path, PathParams: pathParams, API: apiDesc,
		CronIdempotencyKey: metadata.CronIdempotencyKey,
	}
	if state.request.Service == "" {
		state.request.Service = invocation.Service
	}
	if hasTrace {
		state.trace = &traceSpan{traceID: traceID, spanID: spanID, parentSpanID: metadata.ParentSpanID, service: state.request.Service, endpoint: invocation.Operation,
			started: metadata.Started, requestType: metadata.Type, generation: wire.Generation}
	}
	ctx = withState(runtimeapi.WithInvocation(ctx, token), state)
	if metadata.TestBranchDBURL != "" {
		ctx = postgresdb.WithTestBranchURL(ctx, metadata.TestBranchDBURL)
	}
	if wire.StagedObject != nil && wire.StagedObject.StagingID != "" {
		ctx = shared.WithStagedUpload(ctx, shared.StagedObjectRef{
			StagingID:   wire.StagedObject.StagingID,
			Store:       wire.StagedObject.Store,
			TenantID:    wire.StagedObject.TenantID,
			Size:        wire.StagedObject.Size,
			SHA256:      wire.StagedObject.SHA256,
			ContentType: wire.StagedObject.ContentType,
			Filename:    wire.StagedObject.Filename,
		})
	}
	return ctx, state, nil
}

// matchWorkerLaunchIdentity checks whether the Host's launch service identity
// matches the linked worker (or a dedicated `#compute` process for one of the
// worker's hosted services) and returns the narrowed service allowlist.
func matchWorkerLaunchIdentity(launchService, identityService string, hosted map[string]bool) (map[string]bool, bool) {
	if launchService == identityService {
		return hosted, true
	}
	if base, isCompute := strings.CutSuffix(launchService, "#compute"); isCompute && base != "" && hosted[base] {
		return map[string]bool{base: true}, true
	}
	return nil, false
}
