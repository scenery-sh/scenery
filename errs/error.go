package errs

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"scenery.sh/internal/redact"
)

type ErrCode string

const (
	OK                 ErrCode = "ok"
	Canceled           ErrCode = "canceled"
	Unknown            ErrCode = "unknown"
	InvalidArgument    ErrCode = "invalid_argument"
	DeadlineExceeded   ErrCode = "deadline_exceeded"
	NotFound           ErrCode = "not_found"
	AlreadyExists      ErrCode = "already_exists"
	PermissionDenied   ErrCode = "permission_denied"
	ResourceExhausted  ErrCode = "resource_exhausted"
	FailedPrecondition ErrCode = "failed_precondition"
	Aborted            ErrCode = "aborted"
	OutOfRange         ErrCode = "out_of_range"
	Unimplemented      ErrCode = "unimplemented"
	Internal           ErrCode = "internal"
	Unavailable        ErrCode = "unavailable"
	DataLoss           ErrCode = "data_loss"
	Unauthenticated    ErrCode = "unauthenticated"
	Conflict           ErrCode = "conflict"

	ConnectionNotConfigured  ErrCode = "connection_not_configured"
	ConnectionNotConnected   ErrCode = "connection_not_connected"
	ConnectionReauthRequired ErrCode = "connection_reauth_required"
	ConnectionScopeMissing   ErrCode = "connection_scope_missing"
	ConnectionUnavailable    ErrCode = "connection_unavailable"
	ConnectionConfiguration  ErrCode = "connection_configuration"
)

type Metadata map[string]any

type Error struct {
	Code            ErrCode  `json:"code"`
	Message         string   `json:"message"`
	Meta            Metadata `json:"meta,omitempty"`
	Cause           error    `json:"-"`
	explicitMessage bool
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Code != "" {
		return string(e.Code)
	}
	return string(Unknown)
}

func (e *Error) ErrorMessage() string {
	if e == nil {
		return ""
	}
	if e.Cause == nil {
		return e.Error()
	}
	if e.Message == "" {
		return e.Cause.Error()
	}
	return e.Message + ": " + e.Cause.Error()
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *Error) MarshalJSON() ([]byte, error) {
	type alias Error
	return json.Marshal((*alias)(e))
}

func (e *Error) UnmarshalJSON(data []byte) error {
	type alias Error
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*e = Error(decoded)
	e.explicitMessage = false
	return nil
}

// SceneryProblem maps standard client/domain ErrCode values onto canonical
// Scenery problem variants so handlers can return *errs.Error directly and let
// generated worker adapters match declared `problems = [...]` variants.
// Internal and unknown codes return ok=false so they remain sanitized internal
// errors.
func (e *Error) SceneryProblem() (variant, code, message string, ok bool) {
	if e == nil {
		return "", "", "", false
	}
	switch e.Code {
	case InvalidArgument, OutOfRange:
		variant = "invalid_input"
	case Unauthenticated:
		variant = "unauthorized"
	case PermissionDenied:
		variant = "forbidden"
	case NotFound:
		variant = "not_found"
	case AlreadyExists, Conflict, Aborted:
		variant = "conflict"
	case FailedPrecondition:
		variant = "failed_precondition"
	case ResourceExhausted:
		variant = "rate_limited"
	case Unavailable:
		variant = "unavailable"
	case DeadlineExceeded:
		variant = "timeout"
	default:
		return "", "", "", false
	}
	msg := variant
	if e.explicitMessage && e.Message != "" {
		msg = e.Message
	}
	return variant, variant, msg, true
}

type Builder struct {
	err Error
}

func B() *Builder {
	return &Builder{err: Error{Code: Unknown}}
}

func (b *Builder) Code(code ErrCode) *Builder {
	b.err.Code = code
	return b
}

func (b *Builder) Msg(msg string) *Builder {
	b.err.Message = msg
	b.err.explicitMessage = msg != ""
	return b
}

func (b *Builder) Msgf(format string, args ...any) *Builder {
	b.err.Message = fmt.Sprintf(format, args...)
	b.err.explicitMessage = b.err.Message != ""
	return b
}

func (b *Builder) Cause(err error) *Builder {
	b.err.Cause = err
	return b
}

func (b *Builder) Err() error {
	err := b.err
	if err.Code == "" || err.Code == OK {
		err.Code = Unknown
	}
	if err.Message == "" && err.Cause != nil {
		err.Message = err.Cause.Error()
	}
	if err.Message == "" {
		err.Message = "unknown error"
	}
	return &err
}

func Wrap(err error, msg string, metaPairs ...any) error {
	if err == nil {
		return nil
	}
	if pe, ok := As(err); ok {
		clone := *pe
		if msg != "" {
			clone.Message = msg
			clone.explicitMessage = true
		}
		if len(metaPairs) > 0 {
			clone.Meta = mergeMeta(clone.Meta, metaPairs...)
		}
		return &clone
	}
	wrapped := &Error{
		Code:            Internal,
		Message:         msg,
		Cause:           err,
		explicitMessage: msg != "",
	}
	if wrapped.Message == "" {
		wrapped.Message = err.Error()
	}
	if len(metaPairs) > 0 {
		wrapped.Meta = mergeMeta(nil, metaPairs...)
	}
	return wrapped
}

func As(err error) (*Error, bool) {
	return errors.AsType[*Error](err)
}

func Code(err error) ErrCode {
	if err == nil {
		return OK
	}
	if pe, ok := As(err); ok {
		if pe.Code != "" {
			return pe.Code
		}
		return Unknown
	}
	return Internal
}

func HTTPStatus(err error) int {
	switch Code(err) {
	case OK:
		return http.StatusOK
	case Canceled:
		return 499
	case InvalidArgument, FailedPrecondition, OutOfRange,
		ConnectionNotConfigured, ConnectionNotConnected, ConnectionReauthRequired, ConnectionScopeMissing:
		return http.StatusBadRequest
	case DeadlineExceeded:
		return http.StatusGatewayTimeout
	case Unauthenticated:
		return http.StatusUnauthorized
	case PermissionDenied:
		return http.StatusForbidden
	case NotFound:
		return http.StatusNotFound
	case AlreadyExists, Aborted, Conflict:
		return http.StatusConflict
	case ResourceExhausted:
		return http.StatusTooManyRequests
	case Unimplemented:
		return http.StatusNotImplemented
	case Unavailable, ConnectionUnavailable, ConnectionConfiguration:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func HTTPError(w http.ResponseWriter, err error) {
	HTTPErrorWithCode(w, err, 0)
}

func HTTPErrorWithCode(w http.ResponseWriter, err error, status int) {
	if status == 0 {
		status = HTTPStatus(err)
	}
	if err == nil {
		err = &Error{Code: OK}
	}
	var meta Metadata
	if typed, ok := As(err); ok {
		meta = typed.Meta
	}
	payload := struct {
		Code    ErrCode  `json:"code"`
		Message string   `json:"message"`
		Meta    Metadata `json:"meta,omitempty"`
	}{
		Code:    Code(err),
		Message: err.Error(),
		Meta:    Metadata(redact.Metadata(map[string]any(meta))),
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func mergeMeta(base Metadata, kv ...any) Metadata {
	if len(kv) == 0 {
		return base
	}
	if base == nil {
		base = make(Metadata, len(kv)/2)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		key, ok := kv[i].(string)
		if !ok {
			continue
		}
		base[key] = kv[i+1]
	}
	return base
}
