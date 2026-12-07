package postgresdb

import (
	"context"
	"testing"
)

func TestWithTestBranchURLRoundTrip(t *testing.T) {
	if got := TestBranchURLFromContext(context.Background()); got != "" {
		t.Fatalf("expected empty branch URL on plain context, got %q", got)
	}
	ctx := WithTestBranchURL(context.Background(), " postgres://u:p@127.0.0.1:5432/scenery_tb_123 ")
	if got := TestBranchURLFromContext(ctx); got != "postgres://u:p@127.0.0.1:5432/scenery_tb_123" {
		t.Fatalf("unexpected branch URL: %q", got)
	}
}
