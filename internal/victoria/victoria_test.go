package victoria

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	localagent "scenery.sh/internal/agent"
	"scenery.sh/internal/devdash"
)

func TestResolveVictoriaBinaryPrefersExplicitEnv(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "victoria-traces-prod")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	spec := ComponentSpec{
		BinaryName: "victoria-traces-prod",
		EnvPrefix:  "SCENERY_VICTORIA_TRACES",
	}
	t.Setenv("SCENERY_VICTORIA_TRACES_BIN", binary)

	got, err := resolveBinary(context.Background(), spec, filepath.Join(dir, "bin"), false)
	if err != nil {
		t.Fatalf("resolveBinary: %v", err)
	}
	if got != binary {
		t.Fatalf("binary = %q, want %q", got, binary)
	}
}

func TestResolveVictoriaBinaryIgnoresPathBinary(t *testing.T) {
	dir := t.TempDir()
	pathBinary := filepath.Join(dir, "victoria-traces-prod")
	if err := os.WriteFile(pathBinary, []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	spec := ComponentSpec{
		DisplayName: "VictoriaTraces",
		ArchiveSlug: "victoria-traces",
		BinaryName:  "victoria-traces-prod",
		EnvPrefix:   "SCENERY_VICTORIA_TRACES",
	}
	_, err := resolveBinary(context.Background(), spec, filepath.Join(t.TempDir(), "bin"), false)
	if err == nil || !strings.Contains(err.Error(), "system PATH binaries are not used") {
		t.Fatalf("resolveBinary err = %v", err)
	}
}
func TestVictoriaStackSubstrateRoundTrip(t *testing.T) {
	t.Parallel()

	stack := &Stack{}
	for _, spec := range ComponentSpecs() {
		baseURL := fmt.Sprintf("http://127.0.0.1:%d", spec.DefaultPort)
		stack.components = append(stack.components, &Component{
			spec:        spec,
			baseURL:     baseURL,
			endpointURL: baseURL + spec.EndpointPath,
		})
	}
	req := stack.SubstrateRequest(123)
	if req.Kind != localagent.SubstrateVictoria || req.OwnerPID != 123 {
		t.Fatalf("substrate request = %+v", req)
	}
	substrate := localagent.Substrate{
		Kind:      req.Kind,
		URLs:      req.URLs,
		Endpoints: req.Endpoints,
	}
	roundTrip := FromSubstrate(substrate)
	if roundTrip == nil {
		t.Fatal("expected stack from substrate")
		return
	}
	env := roundTrip.Env()
	if !containsString(env, "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://127.0.0.1:8428/opentelemetry/v1/metrics") {
		t.Fatalf("env = %+v", env)
	}
	urls := roundTrip.URLs()
	if urls["metrics"] != "http://127.0.0.1:8428/vmui" {
		t.Fatalf("urls = %+v", urls)
	}
	roundTrip.MarkExternal()
	if !roundTrip.components[0].external {
		t.Fatal("component not marked external")
	}
}

func TestVictoriaStackFromSubstrateRequiresAllComponents(t *testing.T) {
	t.Parallel()

	substrate := localagent.Substrate{
		Kind: localagent.SubstrateVictoria,
		URLs: map[string]string{
			"metrics": "http://127.0.0.1:8428",
		},
		Endpoints: map[string]string{
			"metrics": "http://127.0.0.1:8428/opentelemetry/v1/metrics",
		},
	}
	if stack := FromSubstrate(substrate); stack != nil {
		t.Fatalf("expected incomplete Victoria substrate to be rejected: %+v", stack)
	}
}
func TestStartVictoriaComponentReusesOccupiedPort(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	port := ln.Addr().(*net.TCPAddr).Port
	root := t.TempDir()
	plan, err := prepareComponentStartWithBinaryPath(context.Background(), root, filepath.Join(t.TempDir(), "bin"), ComponentSpec{
		Name:               "traces",
		DisplayName:        "VictoriaTraces",
		DefaultPort:        port,
		EndpointPath:       "/insert/opentelemetry/v1/traces",
		StorageDir:         "traces-data",
		OTELVar:            "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		SceneryURLVar:      "SCENERY_VICTORIA_TRACES_URL",
		SceneryEndpointVar: "SCENERY_VICTORIA_TRACES_ENDPOINT",
	}, "", false, nil)
	if err != nil {
		t.Fatalf("prepareComponentStartWithBinaryPath: %v", err)
	}
	component, err := startComponentFromPlan(context.Background(), root, plan, nil)
	if err != nil {
		t.Fatalf("startComponentFromPlan: %v", err)
	}
	if !component.external {
		t.Fatal("component.external = false, want true")
	}
	if component.endpointURL == "" {
		t.Fatal("component endpoint URL is empty")
	}
}
func containsString(items []string, want string) bool {
	return slices.Contains(items, want)
}

func TestVictoriaQueryTraceSummariesFromJaegerAPI(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/select/jaeger/api/traces" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("limit"); got != "10" {
			t.Fatalf("limit = %q, want 10", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{
				map[string]any{
					"traceID": "00000000000000010000000000000002",
					"processes": map[string]any{
						"p1": map[string]any{"serviceName": "app"},
					},
					"spans": []any{
						map[string]any{
							"traceID":       "00000000000000010000000000000002",
							"spanID":        "0000000000000003",
							"operationName": "svc.Hello",
							"startTime":     time.Unix(10, 0).UnixMicro(),
							"duration":      int64(25_000),
							"processID":     "p1",
							"tags": []any{
								map[string]any{"key": "scenery.application_id", "type": "string", "value": "app"},
								map[string]any{"key": "scenery.service", "type": "string", "value": "svc"},
								map[string]any{"key": "scenery.endpoint", "type": "string", "value": "Hello"},
								map[string]any{"key": "scenery.session_id", "type": "string", "value": "session-a"},
								map[string]any{"key": "scenery.is_error", "type": "bool", "value": false},
							},
						},
					},
				},
			},
		})
	}))
	defer server.Close()

	stack := &Stack{components: []*Component{{
		spec:    ComponentSpec{Name: "traces"},
		baseURL: server.URL,
	}}}
	items, err := stack.QueryTraceSummaries(context.Background(), devdash.TraceQuery{
		AppID:     "app",
		SessionID: "session-a",
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("QueryTraceSummaries: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if items[0].ServiceName != "svc" || items[0].EndpointName == nil || *items[0].EndpointName != "Hello" {
		t.Fatalf("summary = %+v", items[0])
	}
	if items[0].SessionID != "session-a" {
		t.Fatalf("session = %q", items[0].SessionID)
	}
	if items[0].DurationNanos != uint64(25*time.Millisecond) {
		t.Fatalf("duration = %d", items[0].DurationNanos)
	}
}

func TestVictoriaQueryTraceSummariesClampsJaegerLimit(t *testing.T) {
	t.Parallel()

	var gotLimit string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{
				map[string]any{
					"traceID":   "00000000000000010000000000000002",
					"processes": map[string]any{"p1": map[string]any{"serviceName": "app"}},
					"spans": []any{
						map[string]any{
							"traceID":       "00000000000000010000000000000002",
							"spanID":        "0000000000000003",
							"operationName": "svc.Hello",
							"startTime":     time.Unix(10, 0).UnixMicro(),
							"duration":      int64(25_000),
							"processID":     "p1",
						},
					},
				},
			},
		})
	}))
	defer server.Close()

	stack := &Stack{components: []*Component{{
		spec:    ComponentSpec{Name: "traces"},
		baseURL: server.URL,
	}}}
	if _, err := stack.QueryTraceSummaries(context.Background(), devdash.TraceQuery{
		AppID: "app",
		Limit: 10000,
	}); err != nil {
		t.Fatalf("QueryTraceSummaries: %v", err)
	}
	if gotLimit != "1000" {
		t.Fatalf("limit = %q, want 1000", gotLimit)
	}
}
