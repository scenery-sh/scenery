package scenery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

// ErrSuspended is returned by Sleep and WaitForEvent when the durable workflow
// cleanly suspends to release its worker until a timer or event resumes it.
// Handlers should return this error directly without running compensation logic.
var ErrSuspended = appsdk.ErrSuspended

// ErrWaitTimeout is returned by WaitForEvent when its optional timeout expires
// before a matching event arrives.
var ErrWaitTimeout = appsdk.ErrWaitTimeout

// IsSuspended reports whether err indicates that the durable workflow cleanly
// suspended to wait for a timer or external event.
func IsSuspended(err error) bool {
	return errors.Is(err, ErrSuspended)
}

// WaitForEventOptions configures correlation matching and optional timeout for
// WaitForEvent.
type WaitForEventOptions struct {
	// MatchField optionally names a top-level JSON field on the event payload
	// whose stringified value must equal MatchValue.
	MatchField string
	// MatchValue is the expected correlation value (compared against MatchField
	// on domain event payloads, or against the signal match key when MatchField
	// is empty).
	MatchValue string
	// Timeout optionally bounds how long the workflow waits before resuming
	// with ErrWaitTimeout. Zero waits indefinitely.
	Timeout time.Duration
}

// Step runs a named checkpointed step inside a durable execution.
//
// When executing under a durable job with a linked Scenery Host, Step checks
// `scenery.durable_steps` for a prior saved output under (execution_id, name).
// On a retry after crash or lease timeout, completed steps replay their saved
// JSON result without re-running fn. Outside a durable execution (for example
// in unit tests or direct calls), Step invokes fn directly.
func Step[T any](ctx context.Context, name string, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	stepName := strings.TrimSpace(name)
	if stepName == "" {
		return zero, errs.B().Code(errs.InvalidArgument).Msg("durable step name is required").Err()
	}
	if fn == nil {
		return zero, errs.B().Code(errs.InvalidArgument).Msg("durable step function is required").Err()
	}
	host := appsdk.CurrentHost()
	inv, hasInv := InvocationFromContext(ctx)
	if host == nil || !hasInv || strings.TrimSpace(inv.ExecutionID()) == "" {
		return fn(ctx)
	}
	raw, found, err := host.LoadDurableStep(ctx, stepName)
	if err != nil {
		return zero, err
	}
	if found {
		var cached T
		if err := json.Unmarshal(raw, &cached); err != nil {
			return zero, fmt.Errorf("decode durable step %q checkpoint: %w", stepName, err)
		}
		return cached, nil
	}
	result, err := fn(ctx)
	if err != nil {
		return zero, err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return zero, fmt.Errorf("encode durable step %q checkpoint: %w", stepName, err)
	}
	if err := host.SaveDurableStep(ctx, stepName, encoded); err != nil {
		return zero, err
	}
	return result, nil
}

// Sleep durably pauses the current workflow under the named checkpoint.
//
// Inside a durable execution with a linked Scenery Host, Sleep checks whether
// the timer already completed (replaying immediately from `scenery.durable_steps`)
// and otherwise registers the wake deadline in `scenery.durable_waits` and returns
// ErrSuspended so the worker releases its slot immediately. Outside a durable
// execution (e.g., unit tests), Sleep waits in-process honoring ctx cancellation.
func Sleep(ctx context.Context, name string, d time.Duration) error {
	stepName := strings.TrimSpace(name)
	if stepName == "" {
		return errs.B().Code(errs.InvalidArgument).Msg("durable sleep name is required").Err()
	}
	if d < 0 {
		return errs.B().Code(errs.InvalidArgument).Msg("durable sleep duration must be non-negative").Err()
	}
	host := appsdk.CurrentHost()
	inv, hasInv := InvocationFromContext(ctx)
	if host == nil || !hasInv || strings.TrimSpace(inv.ExecutionID()) == "" {
		if d == 0 {
			return nil
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	ms := d.Milliseconds()
	if d > 0 && ms == 0 {
		ms = 1
	}
	res, err := host.WaitDurable(ctx, appsdk.DurableWaitRequest{
		StepName:   stepName,
		Kind:       "sleep",
		DurationMS: &ms,
	})
	if err != nil {
		return err
	}
	switch res.Status {
	case "resolved":
		return nil
	case "suspended":
		return ErrSuspended
	default:
		return fmt.Errorf("unexpected durable sleep status %q", res.Status)
	}
}

// WaitForEvent durably suspends the current workflow under the named checkpoint
// until a matching event arrives (from a published Scenery domain event or
// SignalEvent) or opts.Timeout expires.
//
// On resume after the event arrives, WaitForEvent decodes and returns the
// memoized event payload without suspending again. On timeout, it returns
// ErrWaitTimeout. While waiting, it returns ErrSuspended so the worker releases
// its slot immediately.
func WaitForEvent[T any](ctx context.Context, name, eventName string, opts WaitForEventOptions) (T, error) {
	var zero T
	stepName := strings.TrimSpace(name)
	if stepName == "" {
		return zero, errs.B().Code(errs.InvalidArgument).Msg("durable wait name is required").Err()
	}
	event := strings.TrimSpace(eventName)
	if event == "" {
		return zero, errs.B().Code(errs.InvalidArgument).Msg("durable wait event name is required").Err()
	}
	if opts.Timeout < 0 {
		return zero, errs.B().Code(errs.InvalidArgument).Msg("durable wait timeout must be non-negative").Err()
	}
	host := appsdk.CurrentHost()
	inv, hasInv := InvocationFromContext(ctx)
	if host == nil || !hasInv || strings.TrimSpace(inv.ExecutionID()) == "" {
		return zero, errs.B().Code(errs.FailedPrecondition).Msg("durable wait requires an active durable execution").Err()
	}
	req := appsdk.DurableWaitRequest{
		StepName:   stepName,
		Kind:       "event",
		EventName:  event,
		MatchField: strings.TrimSpace(opts.MatchField),
		MatchValue: strings.TrimSpace(opts.MatchValue),
	}
	if opts.Timeout > 0 {
		ms := max(opts.Timeout.Milliseconds(), int64(1))
		req.TimeoutMS = &ms
	}
	res, err := host.WaitDurable(ctx, req)
	if err != nil {
		return zero, err
	}
	switch res.Status {
	case "resolved":
		if len(res.Output) == 0 {
			return zero, nil
		}
		var out T
		if err := json.Unmarshal(res.Output, &out); err != nil {
			return zero, fmt.Errorf("decode durable event %q payload: %w", event, err)
		}
		return out, nil
	case "timed_out":
		return zero, ErrWaitTimeout
	case "suspended":
		return zero, ErrSuspended
	default:
		return zero, fmt.Errorf("unexpected durable wait status %q", res.Status)
	}
}

// SignalEvent delivers an in-service workflow signal for eventName and optional
// matchKey with payload, waking any suspended durable workflows waiting for it.
// Returns the number of workflows woken.
func SignalEvent(ctx context.Context, eventName, matchKey string, payload any) (int, error) {
	event := strings.TrimSpace(eventName)
	if event == "" {
		return 0, errs.B().Code(errs.InvalidArgument).Msg("durable signal event name is required").Err()
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return 0, appsdk.ErrNoHost
	}
	var encoded []byte
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, fmt.Errorf("encode durable signal payload: %w", err)
		}
		encoded = raw
	}
	return host.SignalDurableEvent(ctx, event, strings.TrimSpace(matchKey), encoded)
}
