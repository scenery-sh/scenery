package scenery

import (
	"context"
	"testing"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

type wakeTestHost struct {
	appsdk.Host
	wokeDurable int
	wokeEvents  []string
}

func (h *wakeTestHost) WakeDurable(context.Context) error {
	h.wokeDurable++
	return nil
}

func (h *wakeTestHost) WakeEvent(_ context.Context, eventName, eventID string) error {
	h.wokeEvents = append(h.wokeEvents, eventName+":"+eventID)
	return nil
}

func TestStagedCommitValidationAndWakeHelpers(t *testing.T) {
	// Deduplicated receipts are clean no-ops even with a nil tx.
	if err := CommitStagedJob(context.Background(), nil, StagedJobReceipt{Deduplicated: true}); err != nil {
		t.Fatalf("deduplicated CommitStagedJob failed: %v", err)
	}
	if err := CommitStagedEvent(context.Background(), nil, StagedEventReceipt{Deduplicated: true}); err != nil {
		t.Fatalf("deduplicated CommitStagedEvent failed: %v", err)
	}

	// Non-deduplicated receipts require tx and token/identity fields.
	for _, err := range []error{
		CommitStagedJob(context.Background(), nil, StagedJobReceipt{Service: "s", ExecutionID: "id", CommitToken: "tok"}),
		CommitStagedEvent(context.Background(), nil, StagedEventReceipt{EventID: "ev", CommitToken: "tok"}),
	} {
		if e, ok := errs.As(err); !ok || e.Code != errs.InvalidArgument {
			t.Fatalf("expected invalid_argument, got %v", err)
		}
	}

	previous := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(previous) })
	host := &wakeTestHost{}
	appsdk.RegisterHost(host)

	if err := WakeDurable(context.Background()); err != nil {
		t.Fatalf("WakeDurable failed: %v", err)
	}
	if err := WakeEvent(context.Background(), StagedEventReceipt{Event: "order.created", EventID: "ev_1"}); err != nil {
		t.Fatalf("WakeEvent failed: %v", err)
	}
	if err := WakeEvent(context.Background(), StagedEventReceipt{Event: "order.created", EventID: "ev_dup", Deduplicated: true}); err != nil {
		t.Fatalf("deduplicated WakeEvent failed: %v", err)
	}
	if host.wokeDurable != 1 || len(host.wokeEvents) != 1 || host.wokeEvents[0] != "order.created:ev_1" {
		t.Fatalf("unexpected wake calls: durable=%d events=%v", host.wokeDurable, host.wokeEvents)
	}
}
