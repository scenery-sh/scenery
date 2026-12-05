package scenery_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	scenery "scenery.sh"
	"scenery.sh/errs"
	"scenery.sh/internal/contract"
)

// The contract surface is implemented in scenery.sh/internal/contract, but
// generated app code only ever spells it scenery.X. These tests pin that the
// app-facing spelling stays a true alias: same type identity, same methods.

func TestContractFacadeTypeIdentity(t *testing.T) {
	pairs := []struct {
		name   string
		facade any
		leaf   any
	}{
		{"Int", scenery.Int{}, contract.Int{}},
		{"Decimal", scenery.Decimal{}, contract.Decimal{}},
		{"UUID", scenery.UUID(""), contract.UUID("")},
		{"Date", scenery.Date(""), contract.Date("")},
		{"DateTime", scenery.DateTime{}, contract.DateTime{}},
		{"Duration", scenery.Duration{}, contract.Duration{}},
		{"Size", scenery.Size{}, contract.Size{}},
		{"URL", scenery.URL{}, contract.URL{}},
		{"RelativePath", scenery.RelativePath(""), contract.RelativePath("")},
		{"Unit", scenery.Unit{}, contract.Unit{}},
		{"SecretRef", scenery.SecretRef{}, contract.SecretRef{}},
		{"Problem", scenery.Problem{}, contract.Problem{}},
		{"ProblemError", scenery.ProblemError{}, contract.ProblemError{}},
		{"Optional", scenery.Optional[int]{}, contract.Optional[int]{}},
		{"Nullable", scenery.Nullable[int]{}, contract.Nullable[int]{}},
		{"Set", scenery.Set[int]{}, contract.Set[int]{}},
		{"ContractConstraints", scenery.ContractConstraints{}, contract.ContractConstraints{}},
		{"StandaloneInvocation", scenery.StandaloneInvocation{}, contract.StandaloneInvocation{}},
	}
	for _, pair := range pairs {
		facade, leaf := reflect.TypeOf(pair.facade), reflect.TypeOf(pair.leaf)
		if facade != leaf {
			t.Errorf("scenery.%s is %v, want identical to contract.%s (%v)", pair.name, facade, pair.name, leaf)
		}
	}
}

func TestContractFacadeMethodsRemainReachable(t *testing.T) {
	duration, err := scenery.ParseDuration("1h30m")
	if err != nil {
		t.Fatal(err)
	}
	if got := duration.String(); got != "PT1H30M" && got == "" {
		t.Fatalf("Duration.String() = %q", got)
	}
	if duration.Sign() != 1 || duration.Nanoseconds().Sign() != 1 {
		t.Fatalf("Duration.Sign()/Nanoseconds() lost through the facade")
	}
	encoded, err := duration.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var decoded scenery.Duration
	if err := decoded.UnmarshalJSON(encoded); err != nil {
		t.Fatal(err)
	}
	if duration.Cmp(decoded) != 0 {
		t.Fatalf("Duration JSON round trip through the facade changed the value")
	}

	size, err := scenery.ParseSize("10B")
	if err != nil {
		t.Fatal(err)
	}
	if size.Bytes().Int64() != 10 || size.String() != "10" {
		t.Fatalf("Size methods lost through the facade")
	}

	parsed, err := scenery.ParseURL("https://example.com/a")
	if err != nil {
		t.Fatal(err)
	}
	if parsed.String() == "" {
		t.Fatalf("URL.String() lost through the facade")
	}

	moment, err := scenery.ParseDateTime("2026-07-28T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if moment.String() != "2026-07-28T00:00:00Z" {
		t.Fatalf("DateTime.String() = %q", moment.String())
	}
}

func TestContractFacadeValuesCrossTheBoundary(t *testing.T) {
	optional := scenery.Some(42)
	if !optional.Set || optional.Value != 42 {
		t.Fatalf("Some() lost data through the facade")
	}
	if scenery.NoneOf[int]().Set {
		t.Fatalf("NoneOf() should be absent")
	}
	if scenery.ValueOf(7).Null {
		t.Fatalf("Nullable constructors lost meaning through the facade")
	}
	ctx := scenery.WithStandaloneInvocation(context.Background(), scenery.StandaloneInvocation{
		ID:        "rpt_test",
		Principal: "usr_1",
		TenantID:  "tnt_1",
	})
	inv, ok := scenery.InvocationFromContext(ctx)
	if !ok || inv.ID() != "rpt_test" || inv.Principal() != "usr_1" || inv.TenantID() != "tnt_1" || !inv.Standalone() {
		t.Fatalf("WithStandaloneInvocation round trip failed: ok=%v inv=%+v", ok, inv)
	}
}

func TestOptionalNullableJSONAndErrsBridge(t *testing.T) {
	if got := scenery.Some("ok").Or("fallback"); got != "ok" {
		t.Fatalf("Some.Or = %q", got)
	}
	if got := scenery.NoneOf[string]().Or("fallback"); got != "fallback" {
		t.Fatalf("NoneOf.Or = %q", got)
	}
	if got := scenery.Some(7).ValueOrZero(); got != 7 {
		t.Fatalf("Some.ValueOrZero = %d", got)
	}
	if got := scenery.NoneOf[int]().ValueOrZero(); got != 0 {
		t.Fatalf("NoneOf.ValueOrZero = %d", got)
	}
	if ptr := scenery.Some(9).Ptr(); ptr == nil || *ptr != 9 {
		t.Fatalf("Some.Ptr = %v", ptr)
	}
	if ptr := scenery.NoneOf[int]().Ptr(); ptr != nil {
		t.Fatalf("NoneOf.Ptr = %v, want nil", ptr)
	}

	if got := scenery.ValueOf("ok").Or("fallback"); got != "ok" {
		t.Fatalf("ValueOf.Or = %q", got)
	}
	if got := scenery.NullOf[string]().Or("fallback"); got != "fallback" {
		t.Fatalf("NullOf.Or = %q", got)
	}
	if got := scenery.NullOf[int]().ValueOrZero(); got != 0 {
		t.Fatalf("NullOf.ValueOrZero = %d", got)
	}
	if ptr := scenery.ValueOf(5).Ptr(); ptr == nil || *ptr != 5 {
		t.Fatalf("ValueOf.Ptr = %v", ptr)
	}
	if ptr := scenery.NullOf[int]().Ptr(); ptr != nil {
		t.Fatalf("NullOf.Ptr = %v, want nil", ptr)
	}

	type payload struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	raw, err := scenery.EncodeJSON(payload{Name: "solar", Count: 3})
	if err != nil {
		t.Fatalf("EncodeJSON: %v", err)
	}
	decoded, err := scenery.DecodeJSON[payload](raw)
	if err != nil || decoded != (payload{Name: "solar", Count: 3}) {
		t.Fatalf("DecodeJSON = %+v, err=%v", decoded, err)
	}
	if _, err := scenery.DecodeJSON[payload](nil); err == nil {
		t.Fatal("DecodeJSON(nil) should fail")
	}

	wrapped := fmt.Errorf("lookup: %w", errs.B().Code(errs.NotFound).Msg("item not found").Err())
	problemErr, ok := scenery.AsProblemError(wrapped)
	if !ok || problemErr.Variant != "not_found" || problemErr.Problem.Message != "item not found" {
		t.Fatalf("AsProblemError(errs.NotFound) = (%+v, %v)", problemErr, ok)
	}

	// Internal cause must never leak into Problem.Message when no explicit Msg was provided,
	// even after a JSON round-trip drops the unserialized Cause field.
	causeOnly := errs.B().Code(errs.Unavailable).Cause(fmt.Errorf("pg: password=secret")).Err()
	problemErr, ok = scenery.AsProblemError(causeOnly)
	if !ok || problemErr.Variant != "unavailable" || problemErr.Problem.Message != "unavailable" {
		t.Fatalf("AsProblemError(cause-only Unavailable) = (%+v, %v), want safe default message", problemErr, ok)
	}
	encodedErr, err := scenery.EncodeJSON(causeOnly)
	if err != nil {
		t.Fatalf("EncodeJSON(causeOnly): %v", err)
	}
	roundTripped, err := scenery.DecodeJSON[errs.Error](encodedErr)
	if err != nil {
		t.Fatalf("DecodeJSON(causeOnly): %v", err)
	}
	problemErr, ok = scenery.AsProblemError(&roundTripped)
	if !ok || problemErr.Variant != "unavailable" || problemErr.Problem.Message != "unavailable" {
		t.Fatalf("AsProblemError(round-tripped Unavailable) = (%+v, %v), want safe default message", problemErr, ok)
	}
	// Unmarshaling into a reused errs.Error must clear explicitMessage.
	reused, ok := errs.As(errs.B().Code(errs.NotFound).Msg("public").Err())
	if !ok {
		t.Fatal("errs.As failed on builder error")
	}
	if err := json.Unmarshal(encodedErr, reused); err != nil {
		t.Fatalf("json.Unmarshal into reused errs.Error: %v", err)
	}
	problemErr, ok = scenery.AsProblemError(reused)
	if !ok || problemErr.Variant != "unavailable" || problemErr.Problem.Message != "unavailable" {
		t.Fatalf("AsProblemError(reused Unmarshal) = (%+v, %v), want safe default message", problemErr, ok)
	}

	if _, ok := scenery.AsProblemError(errs.B().Code(errs.Internal).Msg("db down").Err()); ok {
		t.Fatal("AsProblemError must not expose errs.Internal")
	}
	if _, ok := scenery.AsProblemError(errs.B().Code(errs.Unknown).Msg("mystery").Err()); ok {
		t.Fatal("AsProblemError must not expose errs.Unknown")
	}
}
