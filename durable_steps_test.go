package scenery

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/runtimeapi"
)

type stepTestHost struct {
	appsdk.Host
	saved    map[string][]byte
	waitFn   func(context.Context, appsdk.DurableWaitRequest) (appsdk.DurableWaitResult, error)
	signalFn func(context.Context, string, string, []byte) (int, error)
}

func (h *stepTestHost) LoadDurableStep(_ context.Context, name string) ([]byte, bool, error) {
	v, ok := h.saved[name]
	return v, ok, nil
}

func (h *stepTestHost) SaveDurableStep(_ context.Context, name string, output []byte) error {
	h.saved[name] = append([]byte(nil), output...)
	return nil
}

func (h *stepTestHost) WaitDurable(ctx context.Context, req appsdk.DurableWaitRequest) (appsdk.DurableWaitResult, error) {
	if h.waitFn != nil {
		return h.waitFn(ctx, req)
	}
	return appsdk.DurableWaitResult{Status: "suspended"}, nil
}

func (h *stepTestHost) SignalDurableEvent(ctx context.Context, eventName, matchKey string, payload []byte) (int, error) {
	if h.signalFn != nil {
		return h.signalFn(ctx, eventName, matchKey, payload)
	}
	return 0, nil
}

func TestStepCheckpointsInsideDurableExecutionAndFallsBackOutside(t *testing.T) {
	previous := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(previous) })

	// 1. Outside a durable execution (no host / no execution ID), Step runs fn directly.
	appsdk.RegisterHost(nil)
	calls := 0
	val, err := Step(context.Background(), "weather", func(_ context.Context) (string, error) {
		calls++
		return "direct-weather", nil
	})
	if err != nil || val != "direct-weather" || calls != 1 {
		t.Fatalf("direct fallback got (%q, %v, calls=%d)", val, err, calls)
	}

	// 2. Inside a durable execution, first call runs fn and saves checkpoint; second replays.
	host := &stepTestHost{saved: map[string][]byte{}}
	appsdk.RegisterHost(host)
	durableCtx := runtimeapi.WithInvocation(context.Background(), runtimeapi.NewInvocationWithMetadata(runtimeapi.InvocationMetadata{
		ID:          "inv-1",
		ExecutionID: "exec-1",
	}))

	type weatherResult struct {
		Station string `json:"station"`
		TempC   int    `json:"temp_c"`
	}
	runs := 0
	first, err := Step(durableCtx, "fetch_weather", func(_ context.Context) (weatherResult, error) {
		runs++
		return weatherResult{Station: "KDEN", TempC: 22}, nil
	})
	if err != nil || runs != 1 || first.Station != "KDEN" || first.TempC != 22 {
		t.Fatalf("first durable step failed: (%+v, %v, runs=%d)", first, err, runs)
	}

	second, err := Step(durableCtx, "fetch_weather", func(_ context.Context) (weatherResult, error) {
		runs++
		return weatherResult{Station: "SHOULD_NOT_RUN", TempC: 99}, nil
	})
	if err != nil || runs != 1 || second != first {
		t.Fatalf("expected checkpoint replay without rerunning fn, got (%+v, %v, runs=%d)", second, err, runs)
	}

	// 3. Failing step does not save a checkpoint.
	boom := errors.New("network timeout")
	_, err = Step(durableCtx, "failing_step", func(_ context.Context) (string, error) {
		return "", boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}
	if _, saved := host.saved["failing_step"]; saved {
		t.Fatal("failed step must not persist checkpoint")
	}
}

func TestSleepWaitForEventAndSignalWorkflowLifecycle(t *testing.T) {
	previous := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(previous) })

	// Standalone fallback: Sleep waits in-process and WaitForEvent rejects cleanly.
	appsdk.RegisterHost(nil)
	if err := Sleep(context.Background(), "short", time.Millisecond); err != nil {
		t.Fatalf("standalone Sleep failed: %v", err)
	}
	if _, err := WaitForEvent[map[string]any](context.Background(), "w1", "payments.settled", WaitForEventOptions{}); err == nil {
		t.Fatal("expected standalone WaitForEvent to fail outside durable execution")
	}

	durableCtx := runtimeapi.WithInvocation(context.Background(), runtimeapi.NewInvocationWithMetadata(runtimeapi.InvocationMetadata{
		ID:          "inv-wf-1",
		ExecutionID: "exec-wf-1",
	}))

	type paymentEvent struct {
		OrderID string `json:"order_id"`
		Amount  int    `json:"amount"`
	}

	// Simulate multi-step workflow: Step("reserve") -> Sleep -> WaitForEvent -> Step("finalize").
	sleepResolved := false
	eventState := "suspended" // suspended -> timed_out -> resolved
	host := &stepTestHost{saved: map[string][]byte{}}
	host.waitFn = func(_ context.Context, req appsdk.DurableWaitRequest) (appsdk.DurableWaitResult, error) {
		switch req.Kind {
		case "sleep":
			if req.DurationMS == nil || *req.DurationMS != 60_000 {
				t.Fatalf("unexpected sleep duration_ms: %v", req.DurationMS)
			}
			if !sleepResolved {
				return appsdk.DurableWaitResult{Status: "suspended", WakeAt: "2026-12-08T00:00:00Z"}, nil
			}
			return appsdk.DurableWaitResult{Status: "resolved", Output: []byte(`{"woke_at":"2026-12-08T00:00:00Z"}`)}, nil
		case "event":
			if req.EventName != "payments.settled" || req.MatchField != "order_id" || req.MatchValue != "ord-42" {
				t.Fatalf("unexpected event wait request: %+v", req)
			}
			switch eventState {
			case "suspended":
				return appsdk.DurableWaitResult{Status: "suspended"}, nil
			case "timed_out":
				return appsdk.DurableWaitResult{Status: "timed_out"}, nil
			default:
				return appsdk.DurableWaitResult{Status: "resolved", Output: []byte(`{"order_id":"ord-42","amount":500}`)}, nil
			}
		default:
			t.Fatalf("unexpected wait kind %q", req.Kind)
			return appsdk.DurableWaitResult{}, nil
		}
	}
	host.signalFn = func(_ context.Context, eventName, matchKey string, payload []byte) (int, error) {
		if eventName != "payments.settled" || matchKey != "ord-42" {
			t.Fatalf("unexpected signal args (%q, %q)", eventName, matchKey)
		}
		var decoded paymentEvent
		if err := json.Unmarshal(payload, &decoded); err != nil || decoded.Amount != 500 {
			t.Fatalf("unexpected signal payload: %s (%v)", payload, err)
		}
		return 1, nil
	}
	appsdk.RegisterHost(host)

	reserveCalls := 0
	runWorkflow := func() (paymentEvent, error) {
		if _, err := Step(durableCtx, "reserve", func(_ context.Context) (string, error) {
			reserveCalls++
			return "res-1", nil
		}); err != nil {
			return paymentEvent{}, err
		}
		if err := Sleep(durableCtx, "cooldown", time.Minute); err != nil {
			return paymentEvent{}, err
		}
		return WaitForEvent[paymentEvent](durableCtx, "wait-payment", "payments.settled", WaitForEventOptions{
			MatchField: "order_id",
			MatchValue: "ord-42",
			Timeout:    time.Hour,
		})
	}

	// Pass 1: reserve runs once, Sleep suspends cleanly.
	if _, err := runWorkflow(); !IsSuspended(err) {
		t.Fatalf("pass 1: want ErrSuspended, got %v", err)
	}
	if reserveCalls != 1 {
		t.Fatalf("pass 1: reserveCalls = %d, want 1", reserveCalls)
	}

	// Pass 2: timer elapsed -> reserve replays from cache, Sleep resolves, WaitForEvent suspends.
	sleepResolved = true
	if _, err := runWorkflow(); !IsSuspended(err) {
		t.Fatalf("pass 2: want ErrSuspended at WaitForEvent, got %v", err)
	}
	if reserveCalls != 1 {
		t.Fatalf("pass 2: reserve must not re-run, reserveCalls = %d", reserveCalls)
	}

	// Pass 3: timeout branch returns ErrWaitTimeout (not ErrSuspended).
	eventState = "timed_out"
	if _, err := runWorkflow(); !errors.Is(err, ErrWaitTimeout) || IsSuspended(err) {
		t.Fatalf("pass 3: want ErrWaitTimeout, got %v", err)
	}

	// Pass 4: event arrives -> SignalEvent succeeds, WaitForEvent decodes payload.
	woken, err := SignalEvent(durableCtx, "payments.settled", "ord-42", paymentEvent{OrderID: "ord-42", Amount: 500})
	if err != nil || woken != 1 {
		t.Fatalf("SignalEvent = (%d, %v), want (1, nil)", woken, err)
	}
	eventState = "resolved"
	got, err := runWorkflow()
	if err != nil || got.OrderID != "ord-42" || got.Amount != 500 || reserveCalls != 1 {
		t.Fatalf("pass 4: got (%+v, %v, reserveCalls=%d)", got, err, reserveCalls)
	}
}
