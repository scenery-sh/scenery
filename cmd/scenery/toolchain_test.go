package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunToolchainUnknownToolFailsClosed(t *testing.T) {
	t.Setenv("SCENERY_TOOLCHAIN_DIR", t.TempDir())
	for _, args := range [][]string{
		{"sync", "-o", "json", "--tool", "missing"},
		{"path", "-o", "json", "--tool", "missing"},
	} {
		var out bytes.Buffer
		err := runToolchain(t.Context(), &out, args)
		if err == nil || !strings.Contains(err.Error(), `unknown toolchain artifact "missing"`) {
			t.Fatalf("runToolchain(%v) unknown tool error = %v", args, err)
		}
		if out.Len() != 0 {
			t.Fatalf("runToolchain(%v) wrote output: %s", args, out.String())
		}
	}
}
