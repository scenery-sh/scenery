package runtime

import (
	"context"
	"net/http"
	"time"

	"scenery.sh/internal/appsdk"
)

// The runtime serves the application-facing packages through appsdk.Host, so
// those packages depend on the small request-context layer instead of on this
// package's implementation closure.
func init() {
	appsdk.RegisterHost(sdkHost{})
}

type sdkHost struct{}

func (sdkHost) TraceDBQueryStart(ctx context.Context, query string, argsCount int) context.Context {
	return TraceDBQueryStart(ctx, query, argsCount)
}

func (sdkHost) TraceDBQueryEnd(ctx context.Context, commandTag string, rowsAffected int64, err error) {
	TraceDBQueryEnd(ctx, commandTag, rowsAffected, err)
}

func (sdkHost) CurrentAuth() (appsdk.Auth, bool) {
	info := CurrentAuth()
	if info == nil {
		return appsdk.Auth{}, false
	}
	return appsdk.Auth{UID: info.UID, Data: info.Data}, true
}

func (sdkHost) WithAuth(ctx context.Context, auth appsdk.Auth) context.Context {
	return WithAuthContext(ctx, AuthInfo{UID: auth.UID, Data: auth.Data})
}

func (sdkHost) MarkServiceInitialized(service string, shutdown func(context.Context)) {
	MarkServiceInitialized(service, shutdown)
}

func (sdkHost) FrameworkConfigSecret(key string) ([]byte, bool, error) {
	return FrameworkConfigSecret(key)
}

func (sdkHost) FrameworkConfigString(key string) (string, bool, error) {
	return FrameworkConfigString(key)
}

func (sdkHost) TraceStorageOperation(ctx context.Context, store, operation string) (context.Context, func(int64, error)) {
	ctx, end := beginOperationTrace(ctx, "STORAGE", store, operation, map[string]any{"store": store})
	return ctx, func(size int64, err error) {
		if state := stateFromContext(ctx); state != nil && state.trace != nil && state.traceEnabled {
			if reporter := activeReporter(); reporter != nil {
				emitOperationEvent(reporter, state.trace, time.Now().UTC(), map[string]any{"storage_result": map[string]any{"bytes": size}})
			}
		}
		end(err)
	}
}

func (sdkHost) TraceHTTPTransport(base http.RoundTripper) http.RoundTripper {
	return traceHTTPTransport(base)
}

func (sdkHost) CancelDurableJob(ctx context.Context, executionID string) (bool, error) {
	return CancelDurableJob(ctx, executionID)
}

func (sdkHost) ReportDurableProgress(ctx context.Context, stage string, progress float64, meta any) error {
	return ReportDurableProgress(ctx, stage, progress, meta)
}

func (sdkHost) LoadDurableStep(ctx context.Context, name string) ([]byte, bool, error) {
	return LoadDurableStep(ctx, name)
}

func (sdkHost) SaveDurableStep(ctx context.Context, name string, output []byte) error {
	return SaveDurableStep(ctx, name, output)
}

func (sdkHost) WaitDurable(ctx context.Context, req appsdk.DurableWaitRequest) (appsdk.DurableWaitResult, error) {
	return WaitDurable(ctx, req)
}

func (sdkHost) SignalDurableEvent(ctx context.Context, eventName, matchKey string, payload []byte) (int, error) {
	return SignalDurableEvent(ctx, eventName, matchKey, payload)
}

func (sdkHost) WakeDurable(ctx context.Context) error {
	return WakeDurable(ctx)
}

func (sdkHost) WakeEvent(ctx context.Context, eventName, eventID string) error {
	return WakeEvent(ctx, eventName, eventID)
}

func (sdkHost) SealSecret(ctx context.Context, purpose, aad, tenantID string, plaintext []byte) ([]byte, error) {
	return SealSecret(ctx, purpose, aad, tenantID, plaintext)
}

func (sdkHost) OpenSecret(ctx context.Context, purpose, aad, tenantID string, ciphertext []byte) ([]byte, error) {
	return OpenSecret(ctx, purpose, aad, tenantID, ciphertext)
}

func (sdkHost) EgressFetch(ctx context.Context, req appsdk.EgressRequest) (appsdk.EgressResponse, error) {
	return EgressFetch(ctx, req)
}

func (sdkHost) RecordAuditEvent(ctx context.Context, payload []byte) ([]byte, error) {
	return RecordAuditEvent(ctx, payload)
}

func (sdkHost) QueryAuditEvents(ctx context.Context, rawQuery string) ([]byte, error) {
	return QueryAuditEvents(ctx, rawQuery)
}

func (sdkHost) GetTelemetrySummary(ctx context.Context, window string) ([]byte, error) {
	return GetTelemetrySummary(ctx, window)
}

func (sdkHost) CheckAuthzResource(ctx context.Context, policy, resourceID string) (bool, error) {
	return CheckAuthzResource(ctx, policy, resourceID)
}

func (sdkHost) FilterAuthzResources(ctx context.Context, policy string, resourceIDs []string) ([]string, error) {
	return FilterAuthzResources(ctx, policy, resourceIDs)
}
