package workerabi

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkerGroupHostsMultipleServicesOverOneSocket(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("/tmp", "scn-wg-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "group.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	launch := Launch{
		WorkerSocket: socket,
		Token:        "secret-token-for-worker-group-test",
		Identity: Identity{
			ABI:                    Version,
			Service:                "group/core",
			ContractRevision:       "rev-group",
			ImplementationRevision: "impl-1",
		},
	}
	hosted := map[string]bool{
		"orders/service/orders":   true,
		"billing/service/billing": true,
	}
	handler := launch.HandlerForServices(hosted, func(_ context.Context, inv Invocation) (Result, error) {
		raw, _ := json.Marshal(map[string]any{"handled_by": inv.Service, "op": inv.Operation})
		return Result{Outcome: raw}, nil
	})
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Handler:   handler,
		Protocols: &protocols,
	}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	client := &http.Client{
		Transport: &http.Transport{
			Protocols: &protocols,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}

	callService := func(service, op string) (int, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(Invocation{
			Service:   service,
			Operation: op,
			Mode:      "direct",
			Context: InvocationContext{
				InvocationID:     "inv-1",
				Scope:            "scope-1",
				Generation:       1,
				ContractRevision: "rev-group",
			},
			Input: json.RawMessage(`{}`),
		})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://worker"+InvokePath, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+launch.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var envelope struct {
			Outcome map[string]any `json:"outcome"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&envelope)
		return resp.StatusCode, envelope.Outcome
	}

	status, body := callService("orders/service/orders", "orders/operation/list")
	if status != http.StatusOK || body["handled_by"] != "orders/service/orders" {
		t.Fatalf("orders call = %d %v", status, body)
	}
	status, body = callService("billing/service/billing", "billing/operation/charge")
	if status != http.StatusOK || body["handled_by"] != "billing/service/billing" {
		t.Fatalf("billing call = %d %v", status, body)
	}
	status, _ = callService("other/service/other", "other/operation/ping")
	if status != http.StatusConflict {
		t.Fatalf("unhosted service status = %d, want 409", status)
	}
}
