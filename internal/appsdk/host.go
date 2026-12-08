package appsdk

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Host is the runtime implementation that application-facing packages
// (scenery.sh/auth, scenery.sh/durable) reach through this layer, so they never
// import the runtime and its dependency closure. The runtime registers itself
// during its package initialization, which completes before any application
// code runs in a Scenery executable.
type Host interface {
	CurrentAuth() (Auth, bool)
	WithAuth(context.Context, Auth) context.Context
	MarkServiceInitialized(service string, shutdown func(context.Context))
	TraceHTTPTransport(http.RoundTripper) http.RoundTripper
	TraceStorageOperation(ctx context.Context, store, operation string) (context.Context, func(int64, error))
	TraceDBQueryStart(ctx context.Context, query string, argsCount int) context.Context
	TraceDBQueryEnd(ctx context.Context, commandTag string, rowsAffected int64, err error)
	// FrameworkConfigSecret and FrameworkConfigString read a framework-owned
	// input (such as auth.jwt_secret) from the process's configuration
	// snapshot; the boolean reports whether the environment configured it.
	FrameworkConfigSecret(key string) ([]byte, bool, error)
	FrameworkConfigString(key string) (string, bool, error)
	ConnectionToken(context.Context, string, string, []string) (string, error)
	CancelDurableJob(ctx context.Context, executionID string) (bool, error)
	ReportDurableProgress(ctx context.Context, stage string, progress float64, meta any) error
	LoadDurableStep(ctx context.Context, name string) ([]byte, bool, error)
	SaveDurableStep(ctx context.Context, name string, output []byte) error
	WaitDurable(ctx context.Context, req DurableWaitRequest) (DurableWaitResult, error)
	SignalDurableEvent(ctx context.Context, eventName, matchKey string, payload []byte) (int, error)
	WakeDurable(ctx context.Context) error
	WakeEvent(ctx context.Context, eventName, eventID string) error
	SealSecret(ctx context.Context, purpose, aad, tenantID string, plaintext []byte) ([]byte, error)
	OpenSecret(ctx context.Context, purpose, aad, tenantID string, ciphertext []byte) ([]byte, error)
	EgressFetch(ctx context.Context, req EgressRequest) (EgressResponse, error)
	RecordAuditEvent(ctx context.Context, payload []byte) ([]byte, error)
	QueryAuditEvents(ctx context.Context, rawQuery string) ([]byte, error)
	GetTelemetrySummary(ctx context.Context, window string) ([]byte, error)
	CheckAuthzResource(ctx context.Context, policy, resourceID string) (bool, error)
	FilterAuthzResources(ctx context.Context, policy string, resourceIDs []string) ([]string, error)
}

// EgressRequest describes an outbound HTTP request executed through the
// Scenery Host's SSRF-safe egress proxy.
type EgressRequest struct {
	Method           string
	URL              string
	Headers          http.Header
	Body             []byte
	Timeout          time.Duration
	MaxRedirects     *int
	MaxResponseBytes int64
}

// EgressResponse holds the HTTP response returned by the Scenery Host's
// SSRF-safe egress proxy.
type EgressResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	FinalURL   string
}

// Auth is the authenticated principal of the current request.
type Auth struct {
	UID  string
	Data any
}

// DurableWaitRequest describes a durable timer (`kind: "sleep"`) or event
// (`kind: "event"`) wait issued against `/host/v1/durable/wait`.
type DurableWaitRequest struct {
	StepName   string
	Kind       string
	DurationMS *int64
	EventName  string
	MatchField string
	MatchValue string
	TimeoutMS  *int64
}

// DurableWaitResult is the Host's response to a durable wait request.
type DurableWaitResult struct {
	Status string
	Output []byte
	WakeAt string
}

// ErrNoHost reports a call that needs the runtime in a process that did not
// link it.
var ErrNoHost = errors.New("scenery runtime is not linked into this process")

// ErrSuspended is returned by Sleep and WaitForEvent when the durable workflow
// cleanly suspends to release its worker until a timer or event resumes it.
var ErrSuspended = errors.New("scenery durable workflow suspended")

// ErrWaitTimeout is returned by WaitForEvent when its optional timeout elapses
// before a matching event arrives.
var ErrWaitTimeout = errors.New("scenery durable wait timed out")

var host struct {
	sync.RWMutex
	value Host
}

// RegisterHost installs the runtime implementation.
func RegisterHost(value Host) {
	host.Lock()
	host.value = value
	host.Unlock()
}

// CurrentHost returns the registered runtime, or nil when none is linked.
func CurrentHost() Host {
	host.RLock()
	defer host.RUnlock()
	return host.value
}
