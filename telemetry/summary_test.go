package telemetry

import (
	"context"
	"testing"

	"scenery.sh/internal/appsdk"
)

type mockTelemetryHost struct {
	appsdk.Host
	lastWindow string
	resp       []byte
}

func (m *mockTelemetryHost) GetTelemetrySummary(_ context.Context, window string) ([]byte, error) {
	m.lastWindow = window
	return m.resp, nil
}

func TestGetSummaryViaHostAndTestContext(t *testing.T) {
	ctx := WithTestSummary(context.Background(), Summary{
		Window:        "5m",
		WindowSeconds: 300,
		Activity:      ActivitySummary{ActiveActors: 7, ActiveTenants: 3},
	})
	stub, err := GetSummary(ctx, "")
	if err != nil {
		t.Fatalf("GetSummary stub: %v", err)
	}
	if stub.Activity.ActiveActors != 7 || stub.Activity.ActiveTenants != 3 {
		t.Fatalf("unexpected stub summary: %+v", stub)
	}

	prev := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(prev) })

	mock := &mockTelemetryHost{
		resp: []byte(`{
			"window":"15m",
			"window_seconds":900,
			"generated_at":"2026-12-07T12:00:00Z",
			"http":{"total_requests":120,"requests_per_second":0.13,"status_2xx":110,"status_3xx":0,"status_4xx":8,"status_5xx":2,"error_rate_4xx":0.0667,"error_rate_5xx":0.0167,"latency":{"avg_ms":14.5,"p50_ms":10,"p95_ms":40,"p99_ms":85},"services":[{"service":"orders","total_requests":120,"requests_per_second":0.13,"errors_4xx":8,"errors_5xx":2,"latency":{"avg_ms":14.5,"p50_ms":10,"p95_ms":40,"p99_ms":85}}]},
			"activity":{"active_actors":12,"active_tenants":4},
			"host":{"pid":100,"uptime_seconds":600,"rss_bytes":10485760,"cpu_time_ms":250},
			"workers":[{"process":"worker-orders","service":"orders/service/orders","runtime":"go","state":"ready","pid":101,"rss_bytes":20971520,"cpu_time_ms":120,"restarts":1}],
			"durable":{"available":true,"staged":0,"queued":5,"running":2,"failed":1,"dead_letter":1,"canceled":0}
		}`),
	}
	appsdk.RegisterHost(mock)

	summary, err := GetSummary(context.Background(), Window15m)
	if err != nil {
		t.Fatalf("GetSummary via host: %v", err)
	}
	if mock.lastWindow != "15m" {
		t.Fatalf("lastWindow = %q, want 15m", mock.lastWindow)
	}
	if summary.HTTP.TotalRequests != 120 || len(summary.Workers) != 1 || summary.Workers[0].Restarts != 1 || summary.Durable.DeadLetter != 1 {
		t.Fatalf("unexpected decoded summary: %+v", summary)
	}

	if _, err := GetSummary(context.Background(), Window("99m")); err == nil {
		t.Fatal("expected error for invalid window")
	}
}
