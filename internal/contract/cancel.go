package contract

import (
	"context"
	"errors"
)

// CancelReason classifies why a Scenery invocation context was canceled.
type CancelReason string

const (
	CancelNone      CancelReason = ""
	CancelTimeout   CancelReason = "timeout"
	CancelShutdown  CancelReason = "shutdown"
	CancelLeaseLost CancelReason = "lease_lost"
	CancelExplicit  CancelReason = "cancel"
)

type cancelCauseError struct {
	reason CancelReason
	base   error
	msg    string
}

func (e *cancelCauseError) Error() string { return e.msg }
func (e *cancelCauseError) Unwrap() error { return e.base }

var (
	// ErrCanceledTimeout indicates an invocation exceeded its deadline/timeout.
	ErrCanceledTimeout error = &cancelCauseError{
		reason: CancelTimeout,
		base:   context.DeadlineExceeded,
		msg:    "scenery: invocation timed out",
	}
	// ErrCanceledShutdown indicates the host or worker is shutting down.
	ErrCanceledShutdown error = &cancelCauseError{
		reason: CancelShutdown,
		base:   context.Canceled,
		msg:    "scenery: host shutting down",
	}
	// ErrCanceledLeaseLost indicates a durable execution lost its lease.
	ErrCanceledLeaseLost error = &cancelCauseError{
		reason: CancelLeaseLost,
		base:   context.Canceled,
		msg:    "scenery: durable lease lost",
	}
	// ErrCanceled indicates an invocation was explicitly canceled.
	ErrCanceled error = &cancelCauseError{
		reason: CancelExplicit,
		base:   context.Canceled,
		msg:    "scenery: invocation canceled",
	}
)

// ParseCancelReason validates a wire cancel cause string.
func ParseCancelReason(raw string) (CancelReason, bool) {
	switch CancelReason(raw) {
	case CancelTimeout:
		return CancelTimeout, true
	case CancelShutdown:
		return CancelShutdown, true
	case CancelLeaseLost:
		return CancelLeaseLost, true
	case CancelExplicit:
		return CancelExplicit, true
	default:
		return CancelNone, false
	}
}

// CancelError returns the canonical sentinel error for a CancelReason, suitable
// for passing to context.WithCancelCause or context.WithDeadlineCause.
func CancelError(reason CancelReason) error {
	switch reason {
	case CancelTimeout:
		return ErrCanceledTimeout
	case CancelShutdown:
		return ErrCanceledShutdown
	case CancelLeaseLost:
		return ErrCanceledLeaseLost
	case CancelExplicit:
		return ErrCanceled
	default:
		return ErrCanceled
	}
}

// CancelCause returns the typed reason ctx was canceled, or CancelNone if ctx
// is still active. Standard Go contexts without a Scenery cancel cause fall
// back to CancelTimeout for context.DeadlineExceeded and CancelExplicit for
// context.Canceled.
func CancelCause(ctx context.Context) CancelReason {
	if ctx == nil || ctx.Err() == nil {
		return CancelNone
	}
	var typed *cancelCauseError
	if errors.As(context.Cause(ctx), &typed) {
		return typed.reason
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return CancelTimeout
	}
	return CancelExplicit
}
