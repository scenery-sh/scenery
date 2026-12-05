package contract

import (
	"errors"
	"fmt"
	"testing"
)

func TestProblemErrorConstructorsWrappingAndNormalization(t *testing.T) {
	t.Parallel()

	secretCause := errors.New("pq: password authentication failed")
	base := NotFound("project not found")
	enriched := base.WithCode("project_missing").WithPath("/id").WithCause(secretCause)

	// Builder methods must not mutate the base error.
	if base.Problem.Code != "not_found" || base.Problem.Path != "" || base.Cause != nil {
		t.Fatalf("base error mutated: %+v", base)
	}

	wrapped := fmt.Errorf("load workspace: %w", enriched)
	got, ok := AsProblemError(wrapped)
	if !ok {
		t.Fatal("AsProblemError failed to unwrap")
	}
	if got.Variant != "not_found" || got.Problem.Code != "project_missing" || got.Problem.Path != "/id" {
		t.Fatalf("unexpected extracted ProblemError: %+v", got)
	}
	if !errors.Is(wrapped, secretCause) {
		t.Fatal("errors.Is lost Cause through ProblemError.Unwrap")
	}

	// NormalizedProblem fills empty code/message from Variant, never from Cause.
	minimal := (&ProblemError{Variant: "conflict", Cause: secretCause}).NormalizedProblem()
	if minimal.Code != "conflict" || minimal.Message != "conflict" {
		t.Fatalf("NormalizedProblem = %+v, want conflict/conflict without leaking Cause", minimal)
	}

	// Typed nil or empty variant must not match.
	var typedNil *ProblemError
	if _, ok := AsProblemError(typedNil); ok {
		t.Fatal("AsProblemError matched typed nil")
	}
	if _, ok := AsProblemError(&ProblemError{}); ok {
		t.Fatal("AsProblemError matched empty variant")
	}
}
