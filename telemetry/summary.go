// Package telemetry provides typed helpers for operator and internal services
// to read rolling-window runtime metrics from the Scenery Host
// (`/host/v1/telemetry/summary`).
package telemetry

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

// Window selects the rolling aggregation window for HTTP and activity metrics.
type Window string

const (
	Window1m  Window = "1m"
	Window5m  Window = "5m"
	Window15m Window = "15m"
	Window60m Window = "60m"
)

// Summary is the operator telemetry snapshot returned by GET /host/v1/telemetry/summary.
type Summary struct {
	Window        string              `json:"window"`
	WindowSeconds uint64              `json:"window_seconds"`
	GeneratedAt   time.Time           `json:"generated_at"`
	HTTP          HTTPSummary         `json:"http"`
	Activity      ActivitySummary     `json:"activity"`
	Host          ProcessMetrics      `json:"host"`
	Workers       []WorkerMetrics     `json:"workers"`
	Durable       DurableQueueSummary `json:"durable"`
}

// HTTPSummary aggregates windowed HTTP throughput, error rates, latency, and per-service breakdown.
type HTTPSummary struct {
	TotalRequests     uint64               `json:"total_requests"`
	RequestsPerSecond float64              `json:"requests_per_second"`
	Status2xx         uint64               `json:"status_2xx"`
	Status3xx         uint64               `json:"status_3xx"`
	Status4xx         uint64               `json:"status_4xx"`
	Status5xx         uint64               `json:"status_5xx"`
	ErrorRate4xx      float64              `json:"error_rate_4xx"`
	ErrorRate5xx      float64              `json:"error_rate_5xx"`
	Latency           LatencyMetrics       `json:"latency"`
	Services          []ServiceHTTPSummary `json:"services"`
}

// LatencyMetrics reports average and percentile HTTP response latency in milliseconds.
type LatencyMetrics struct {
	AvgMS float64 `json:"avg_ms"`
	P50MS float64 `json:"p50_ms"`
	P95MS float64 `json:"p95_ms"`
	P99MS float64 `json:"p99_ms"`
}

// ServiceHTTPSummary reports windowed HTTP metrics for one service.
type ServiceHTTPSummary struct {
	Service           string         `json:"service"`
	TotalRequests     uint64         `json:"total_requests"`
	RequestsPerSecond float64        `json:"requests_per_second"`
	Errors4xx         uint64         `json:"errors_4xx"`
	Errors5xx         uint64         `json:"errors_5xx"`
	Latency           LatencyMetrics `json:"latency"`
}

// ActivitySummary counts distinct active actors and tenants seen in the window.
type ActivitySummary struct {
	ActiveActors  uint64 `json:"active_actors"`
	ActiveTenants uint64 `json:"active_tenants"`
}

// ProcessMetrics reports live OS process memory and CPU time for the Host.
type ProcessMetrics struct {
	PID           uint32 `json:"pid"`
	UptimeSeconds uint64 `json:"uptime_seconds"`
	RSSBytes      uint64 `json:"rss_bytes"`
	CPUTimeMS     uint64 `json:"cpu_time_ms"`
}

// WorkerMetrics reports runtime state, OS memory/CPU usage, and restart count for a managed worker.
type WorkerMetrics struct {
	Process   string `json:"process"`
	Service   string `json:"service"`
	Runtime   string `json:"runtime"`
	State     string `json:"state"`
	PID       uint32 `json:"pid"`
	RSSBytes  uint64 `json:"rss_bytes"`
	CPUTimeMS uint64 `json:"cpu_time_ms"`
	Restarts  uint64 `json:"restarts"`
}

// DurableQueueSummary reports current durable job counts by state when durable storage is active.
type DurableQueueSummary struct {
	Available  bool   `json:"available"`
	Staged     uint64 `json:"staged"`
	Queued     uint64 `json:"queued"`
	Running    uint64 `json:"running"`
	Failed     uint64 `json:"failed"`
	DeadLetter uint64 `json:"dead_letter"`
	Canceled   uint64 `json:"canceled"`
}

// GetSummary fetches the Host operator telemetry summary for window (defaulting
// to Window5m when empty). Requires operator authorization or an internal
// non-public service scope.
func GetSummary(ctx context.Context, window Window) (Summary, error) {
	trimmed := Window(strings.TrimSpace(string(window)))
	if trimmed == "" {
		trimmed = Window5m
	}
	switch trimmed {
	case Window1m, Window5m, Window15m, Window60m:
	default:
		return Summary{}, errs.B().Code(errs.InvalidArgument).Msg("window must be one of 1m, 5m, 15m, 60m").Err()
	}
	if stub, ok := testSummaryFromContext(ctx); ok {
		return stub, nil
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return Summary{}, errs.B().Code(errs.Unavailable).Msg("telemetry summary capability requires the scenery runtime").Err()
	}
	raw, err := host.GetTelemetrySummary(ctx, string(trimmed))
	if err != nil {
		return Summary{}, err
	}
	var summary Summary
	if err := json.Unmarshal(raw, &summary); err != nil {
		return Summary{}, errs.B().Code(errs.Internal).Msg("decode telemetry summary response").Cause(err).Err()
	}
	return summary, nil
}

type testSummaryKey struct{}

// WithTestSummary attaches a fixed Summary to ctx so unit tests can exercise
// operator dashboards without starting the Scenery Host.
func WithTestSummary(ctx context.Context, summary Summary) context.Context {
	return context.WithValue(ctx, testSummaryKey{}, summary)
}

func testSummaryFromContext(ctx context.Context) (Summary, bool) {
	if ctx == nil {
		return Summary{}, false
	}
	summary, ok := ctx.Value(testSummaryKey{}).(Summary)
	return summary, ok
}
