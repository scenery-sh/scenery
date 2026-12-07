package scenery

import (
	"context"
	"errors"
	"testing"

	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/runtimeapi"
)

type stepTestHost struct {
	appsdk.Host
	saved map[string][]byte
}

func (h *stepTestHost) LoadDurableStep(_ context.Context, name string) ([]byte, bool, error) {
	v, ok := h.saved[name]
	return v, ok, nil
}

func (h *stepTestHost) SaveDurableStep(_ context.Context, name string, output []byte) error {
	h.saved[name] = append([]byte(nil), output...)
	return nil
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
