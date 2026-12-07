package scenery

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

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
