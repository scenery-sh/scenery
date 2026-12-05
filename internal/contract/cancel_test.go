package contract

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCancelCauseDistinguishesTypedAndStdlibContexts(t *testing.T) {
	t.Parallel()

	if got := CancelCause(context.Background()); got != CancelNone {
		t.Fatalf("active ctx = %q, want %q", got, CancelNone)
	}
	var nilCtx context.Context
	if got := CancelCause(nilCtx); got != CancelNone {
		t.Fatalf("nil ctx = %q, want %q", got, CancelNone)
	}

	cases := []struct {
		reason CancelReason
		base   error
	}{
		{CancelTimeout, context.DeadlineExceeded},
		{CancelShutdown, context.Canceled},
		{CancelLeaseLost, context.Canceled},
		{CancelExplicit, context.Canceled},
	}
	for _, tc := range cases {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(CancelError(tc.reason))
		if got := CancelCause(ctx); got != tc.reason {
			t.Fatalf("CancelCause(%q) = %q, want %q", tc.reason, got, tc.reason)
		}
		if !errors.Is(context.Cause(ctx), tc.base) {
			t.Fatalf("cause for %q does not wrap %v: %v", tc.reason, tc.base, context.Cause(ctx))
		}
	}

	plainCtx, plainCancel := context.WithCancel(context.Background())
	plainCancel()
	if got := CancelCause(plainCtx); got != CancelExplicit {
		t.Fatalf("plain canceled ctx = %q, want %q", got, CancelExplicit)
	}

	dlCtx, dlCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer dlCancel()
	if got := CancelCause(dlCtx); got != CancelTimeout {
		t.Fatalf("deadline ctx = %q, want %q", got, CancelTimeout)
	}
}
