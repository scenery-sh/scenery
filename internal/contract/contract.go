package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"time"

	"scenery.sh/internal/runtimeapi"
)

// Int is the arbitrary-precision integer used by Scenery contracts.
type Int struct{ big.Int }

// Decimal preserves an exact coefficient and base-10 scale.
type Decimal struct {
	Coefficient big.Int
	Scale       int32
}

type UUID string
type Date string
type DateTime time.Time
type Duration struct{ nanoseconds big.Int }
type Size struct{ bytes big.Int }
type URL url.URL
type RelativePath string

// HostPath is an absolute path on the execution target. It is a
// deployment-only scalar: it may type package inputs that deployments bind,
// never wire contracts.
type HostPath string
type JSON = json.RawMessage

// Unit is the canonical value for a contract with no semantic fields.
type Unit struct{}

// Optional distinguishes an absent field from a present zero value.
type Optional[T any] struct {
	Value T
	Set   bool
}

func Some[T any](value T) Optional[T] { return Optional[T]{Value: value, Set: true} }
func NoneOf[T any]() Optional[T]      { return Optional[T]{} }

// Or returns the present value when Set is true, or fallback otherwise.
func (o Optional[T]) Or(fallback T) T {
	if o.Set {
		return o.Value
	}
	return fallback
}

// ValueOrZero returns the present value when Set is true, or the zero value of T.
func (o Optional[T]) ValueOrZero() T {
	if o.Set {
		return o.Value
	}
	var zero T
	return zero
}

// Ptr returns a pointer to a copy of the present value, or nil when absent.
func (o Optional[T]) Ptr() *T {
	if !o.Set {
		return nil
	}
	v := o.Value
	return &v
}

// Nullable distinguishes a present null from a present concrete value.
type Nullable[T any] struct {
	Value T
	Null  bool
}

func ValueOf[T any](value T) Nullable[T] { return Nullable[T]{Value: value} }
func NullOf[T any]() Nullable[T]         { return Nullable[T]{Null: true} }

// Or returns the concrete value when non-null, or fallback when Null is true.
func (n Nullable[T]) Or(fallback T) T {
	if n.Null {
		return fallback
	}
	return n.Value
}

// ValueOrZero returns the concrete value when non-null, or the zero value of T.
func (n Nullable[T]) ValueOrZero() T {
	if n.Null {
		return *new(T)
	}
	return n.Value
}

// Ptr returns a pointer to a copy of the concrete value, or nil when Null is true.
func (n Nullable[T]) Ptr() *T {
	if n.Null {
		return nil
	}
	v := n.Value
	return &v
}

// EncodeJSON marshals value into a Scenery JSON payload.
func EncodeJSON(value any) (JSON, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return JSON(data), nil
}

// DecodeJSON unmarshals a Scenery JSON payload into T.
func DecodeJSON[T any](data JSON) (T, error) {
	var out T
	if len(data) == 0 {
		return out, fmt.Errorf("empty JSON payload")
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, err
	}
	return out, nil
}

// Set is represented canonically by generator/runtime adapters.
type Set[T any] []T

type SecretRef struct {
	Address string
}

var secretRevealer func(SecretRef) ([]byte, bool, error)

// SetSecretRevealer installs the runtime's secret resolution. Only the
// runtime calls it.
func SetSecretRevealer(reveal func(SecretRef) ([]byte, bool, error)) { secretRevealer = reveal }

// Reveal returns the plaintext of a secret the selected environment
// configured. The bytes belong to the caller; never log or return them.
func (ref SecretRef) Reveal() ([]byte, error) {
	value, ok, err := ref.Lookup()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("secret %s is not configured for this environment", ref.Address)
	}
	return value, nil
}

// Lookup returns the plaintext of an optional secret and whether the selected
// environment configured it.
func (ref SecretRef) Lookup() ([]byte, bool, error) {
	if secretRevealer == nil {
		return nil, false, fmt.Errorf("secret %s cannot be revealed outside a Scenery runtime", ref.Address)
	}
	return secretRevealer(ref)
}

type ExecutionReceipt = runtimeapi.ExecutionReceipt

type Problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Path    string `json:"path,omitempty"`
}

type Invocation = runtimeapi.Invocation

// StandaloneInvocation configures an offline Invocation for unit and regression tests.
type StandaloneInvocation struct {
	ID          string
	Principal   string
	TenantID    string
	ExecutionID string
	Binding     string
}

// WithStandaloneInvocation attaches an offline Invocation to ctx for unit and
// regression tests. Standalone invocations satisfy InvocationFromContext while
// remaining ineligible for live runtime capability calls.
func WithStandaloneInvocation(ctx context.Context, opts StandaloneInvocation) context.Context {
	id := opts.ID
	if id == "" {
		id = "standalone"
	}
	return runtimeapi.WithInvocation(ctx, runtimeapi.NewInvocationWithMetadata(runtimeapi.InvocationMetadata{
		ID:            id,
		Principal:     opts.Principal,
		TenantID:      opts.TenantID,
		ExecutionID:   opts.ExecutionID,
		CallerBinding: opts.Binding,
		Standalone:    true,
	}))
}

func InvocationFromContext(ctx context.Context) (Invocation, bool) {
	return runtimeapi.InvocationFromContext(ctx)
}

// Registry is the generated-adapter registration boundary.
type Registry = runtimeapi.Registry
