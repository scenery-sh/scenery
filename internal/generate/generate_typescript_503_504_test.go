package generate

import (
	"strings"
	"testing"
)

func TestTSRuntimeInvokeMaps503And504ToTypedClientErrors(t *testing.T) {
	src := renderTSRuntimeInvoke()
	if !strings.Contains(src, `response.status === 503`) || !strings.Contains(src, `new ClientError("unavailable"`) {
		t.Fatalf("expected 503 to map to ClientError(\"unavailable\")")
	}
	if !strings.Contains(src, `response.status === 504`) || !strings.Contains(src, `new ClientError("timeout"`) {
		t.Fatalf("expected 504 to map to ClientError(\"timeout\")")
	}
}
