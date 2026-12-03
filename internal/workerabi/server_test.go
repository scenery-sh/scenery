package workerabi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWorkerHandlerAttestsBeforeDispatch(t *testing.T) {
	identity := Identity{ABI: Version, Service: "quote/service/api", ContractRevision: "contract", ImplementationRevision: "implementation"}
	launch := Launch{Token: "private-test-token", Identity: identity}
	deadline := time.Now().Add(time.Minute).UTC()
	invocation := Invocation{Service: identity.Service, Operation: "quote/operation/price", Mode: "direct",
		Context: InvocationContext{ContractRevision: "wrong", InvocationID: "request", Scope: "scope", Deadline: &deadline},
		Input:   json.RawMessage(`{"amount":"9007199254740993"}`),
	}
	calls := 0
	handler := launch.Handler(func(ctx context.Context, call Invocation) (Result, error) {
		calls++
		actual, ok := ctx.Deadline()
		if !ok || !actual.Equal(deadline) || string(call.Input) != string(invocation.Input) {
			t.Fatalf("worker received deadline %v and input %s", actual, call.Input)
		}
		if call.Mode == "durable" {
			return Result{}, errors.New("private handler error")
		}
		return Result{Outcome: json.RawMessage(`{"kind":"result","name":"ok","value":{}}`), Stream: io.NopCloser(strings.NewReader("bytes")), StreamSize: 5}, nil
	})
	invoke := func(token string, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(invocation)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, InvokePath, strings.NewReader(string(data)))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != wantStatus {
			t.Fatalf("invoke returned %d, want %d", response.Code, wantStatus)
		}
		if token == launch.Token && (response.Header().Get(ContractHeader) != identity.ContractRevision ||
			response.Header().Get(ImplementationHeader) != identity.ImplementationRevision) {
			t.Fatal("authenticated response has no worker attestation")
		}
		return response
	}
	invoke("wrong token", http.StatusUnauthorized)
	invoke(launch.Token, http.StatusConflict)
	if calls != 0 {
		t.Fatal("rejected invocation reached the worker handler")
	}
	invocation.Context.ContractRevision = identity.ContractRevision
	response := invoke(launch.Token, http.StatusOK)
	result, err := (&Client{identity: identity}).readInvocationResult(response.Result())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Stream.Close() }()
	data, err := io.ReadAll(result.Stream)
	if err != nil || string(data) != "bytes" || result.StreamSize != 5 {
		t.Fatalf("invalid framed stream %q (size %d): %v", data, result.StreamSize, err)
	}
	invocation.Mode = "durable"
	fault := invoke(launch.Token, http.StatusInternalServerError)
	if strings.Contains(fault.Body.String(), "private") || calls != 2 {
		t.Fatalf("unexpected fault: %s", fault.Body)
	}
}

func TestWorkerHandlerLogsUnexpectedErrorAndPanicWithoutLeakingToWire(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(prev)

	identity := Identity{ABI: Version, Service: "solar/service/api", ContractRevision: "contract", ImplementationRevision: "implementation"}
	launch := Launch{Token: "private-test-token", Identity: identity}
	invocation := Invocation{
		Service:   identity.Service,
		Operation: "solar/operation/simulate",
		Mode:      "direct",
		Context: InvocationContext{
			ContractRevision: identity.ContractRevision,
			InvocationID:     "inv-42",
			Scope:            "scope",
			Traceparent:      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		},
		Input: json.RawMessage(`{}`),
	}
	send := func(handler http.Handler) *httptest.ResponseRecorder {
		data, err := json.Marshal(invocation)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, InvokePath, bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+launch.Token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	errResp := send(launch.Handler(func(context.Context, Invocation) (Result, error) {
		return Result{}, errors.New("connect postgres://admin:db-pass-secret@db.internal:5432/app failed: relation missing")
	}))
	if errResp.Code != http.StatusInternalServerError || strings.Contains(errResp.Body.String(), "relation missing") {
		t.Fatalf("unexpected error wire response: %d %s", errResp.Code, errResp.Body)
	}
	errLog := logged.String()
	for _, want := range []string{"solar/service/api", "solar/operation/simulate", "inv-42", "4bf92f3577b34da6a3ce929d0e0e4736", "relation missing"} {
		if !strings.Contains(errLog, want) {
			t.Fatalf("error log missing %q:\n%s", want, errLog)
		}
	}
	if strings.Contains(errLog, "db-pass-secret") {
		t.Fatalf("error log leaked password:\n%s", errLog)
	}

	logged.Reset()
	panicResp := send(launch.Handler(func(context.Context, Invocation) (Result, error) {
		panic("roof solver failed against postgres://admin:panic-pass-secret@db.internal:5432/app")
	}))
	if panicResp.Code != http.StatusInternalServerError || strings.Contains(panicResp.Body.String(), "roof solver") {
		t.Fatalf("unexpected panic wire response: %d %s", panicResp.Code, panicResp.Body)
	}
	panicLog := logged.String()
	for _, want := range []string{"solar/service/api", "solar/operation/simulate", "inv-42", "4bf92f3577b34da6a3ce929d0e0e4736", "roof solver failed", "stack="} {
		if !strings.Contains(panicLog, want) {
			t.Fatalf("panic log missing %q:\n%s", want, panicLog)
		}
	}
	if strings.Contains(panicLog, "panic-pass-secret") {
		t.Fatalf("panic log leaked password:\n%s", panicLog)
	}
}
