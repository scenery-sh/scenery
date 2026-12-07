package scenery

import (
	"context"
	"net/http"

	"scenery.sh/internal/appsdk"
	"scenery.sh/runtime/shared"
)

type AppMetadata = shared.AppMetadata
type Environment = shared.Environment
type Request = shared.Request
type Span = appsdk.Span

const (
	CloudLocal      = shared.CloudLocal
	CloudProduction = shared.CloudProduction
)

func Meta() *AppMetadata {
	return appsdk.Metadata()
}

func CurrentRequest() *Request {
	return appsdk.CurrentRequest()
}

// StartSpan starts an application-owned child span beneath the current request.
func StartSpan(ctx context.Context, name string) (context.Context, *Span) {
	return appsdk.StartSpan(ctx, name)
}

// TraceHTTPTransport gives a custom HTTP transport the same automatic tracing
// as the default client. Without a linked runtime it returns the transport unchanged.
func TraceHTTPTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if host := appsdk.CurrentHost(); host != nil {
		return host.TraceHTTPTransport(base)
	}
	return base
}

// CancelJob cancels a queued or running durable job belonging to the current
// service. Returns true if the job transitioned to canceled.
func CancelJob(ctx context.Context, executionID string) (bool, error) {
	host := appsdk.CurrentHost()
	if host == nil {
		return false, appsdk.ErrNoHost
	}
	return host.CancelDurableJob(ctx, executionID)
}

// ReportProgress publishes a live progress update (stage, 0..1 fraction, and
// optional JSON metadata) for the currently executing durable job.
func ReportProgress(ctx context.Context, stage string, progress float64, meta any) error {
	host := appsdk.CurrentHost()
	if host == nil {
		return appsdk.ErrNoHost
	}
	return host.ReportDurableProgress(ctx, stage, progress, meta)
}
