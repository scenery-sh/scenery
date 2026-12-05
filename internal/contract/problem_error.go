package contract

import "errors"

// ProblemError represents a declared `std.type.problem` operation error variant.
// Go handlers may return it directly through `error`; the generated worker
// adapter matches `Variant` against the operation's declared problem errors and
// encodes the corresponding wire outcome. Undeclared variants fall through as
// internal errors so the operation's closed contract is preserved.
type ProblemError struct {
	Variant string
	Problem Problem
	Cause   error
}

// NewProblemError constructs a ProblemError for the given declared error
// variant name and user-facing message.
func NewProblemError(variant, message string) *ProblemError {
	return &ProblemError{
		Variant: variant,
		Problem: Problem{
			Code:    variant,
			Message: message,
		},
	}
}

func InvalidInput(message string) *ProblemError { return NewProblemError("invalid_input", message) }
func Unauthorized(message string) *ProblemError { return NewProblemError("unauthorized", message) }
func Forbidden(message string) *ProblemError    { return NewProblemError("forbidden", message) }
func NotFound(message string) *ProblemError     { return NewProblemError("not_found", message) }
func Conflict(message string) *ProblemError     { return NewProblemError("conflict", message) }
func FailedPrecondition(message string) *ProblemError {
	return NewProblemError("failed_precondition", message)
}
func UnprocessableEntity(message string) *ProblemError {
	return NewProblemError("unprocessable_entity", message)
}
func PreconditionRequired(message string) *ProblemError {
	return NewProblemError("precondition_required", message)
}
func RateLimited(message string) *ProblemError { return NewProblemError("rate_limited", message) }
func Unavailable(message string) *ProblemError { return NewProblemError("unavailable", message) }
func Timeout(message string) *ProblemError     { return NewProblemError("timeout", message) }

// Error implements error.
func (e *ProblemError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Problem.Message != "" {
		return e.Problem.Message
	}
	if e.Problem.Code != "" {
		return e.Problem.Code
	}
	if e.Variant != "" {
		return e.Variant
	}
	return "problem"
}

// Unwrap returns the internal server-side cause, which is never emitted on the
// HTTP wire.
func (e *ProblemError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WithCode returns a shallow copy with an explicit domain problem code.
func (e *ProblemError) WithCode(code string) *ProblemError {
	if e == nil {
		return nil
	}
	clone := *e
	clone.Problem.Code = code
	return &clone
}

// WithPath returns a shallow copy with an explicit problem path.
func (e *ProblemError) WithPath(path string) *ProblemError {
	if e == nil {
		return nil
	}
	clone := *e
	clone.Problem.Path = path
	return &clone
}

// WithCause returns a shallow copy attaching an internal cause for Go error
// inspection without exposing it in Problem.Message.
func (e *ProblemError) WithCause(cause error) *ProblemError {
	if e == nil {
		return nil
	}
	clone := *e
	clone.Cause = cause
	return &clone
}

// NormalizedProblem returns a wire-safe Problem with non-empty code and
// message derived from Problem and Variant, never from Cause.
func (e *ProblemError) NormalizedProblem() Problem {
	if e == nil {
		return Problem{Code: "error", Message: "error"}
	}
	problem := e.Problem
	if problem.Code == "" {
		if e.Variant != "" {
			problem.Code = e.Variant
		} else {
			problem.Code = "error"
		}
	}
	if problem.Message == "" {
		problem.Message = problem.Code
	}
	return problem
}

type problemErrorSource interface {
	error
	SceneryProblem() (variant, code, message string, ok bool)
}

// AsProblemError extracts a non-nil ProblemError with a non-empty variant from
// err's error chain. Explicit *ProblemError values take precedence; errors
// implementing SceneryProblem() (such as *errs.Error with a client/domain code)
// are converted into a ProblemError whose Variant is still gated against the
// operation's declared problem variants.
func AsProblemError(err error) (*ProblemError, bool) {
	if err == nil {
		return nil, false
	}
	if problemErr, ok := errors.AsType[*ProblemError](err); ok && problemErr != nil && problemErr.Variant != "" {
		return problemErr, true
	}
	if source, ok := errors.AsType[problemErrorSource](err); ok && source != nil {
		if variant, code, message, matched := source.SceneryProblem(); matched && variant != "" {
			if code == "" {
				code = variant
			}
			if message == "" {
				message = code
			}
			return &ProblemError{
				Variant: variant,
				Problem: Problem{
					Code:    code,
					Message: message,
				},
				Cause: err,
			}, true
		}
	}
	return nil, false
}
