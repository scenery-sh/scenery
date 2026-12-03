package main

import (
	"os"
	"path/filepath"
	"testing"

	"scenery.sh/internal/testlimit"
)

// TestMain keeps the testlimit GOMAXPROCS cap (set by the import's init) but
// raises -test.parallel: this package's parallel tests mostly wait on
// subprocesses, so more in-flight tests shorten the run without adding
// scheduler threads.
//
// It also isolates the test binary from the developer's real machine state by
// pinning SCENERY_AGENT_HOME to a temp home.
func TestMain(m *testing.M) {
	testlimit.RaiseTestParallelism(8)
	home, err := os.MkdirTemp("", "scenery-cmd-test-agent-home-*")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("SCENERY_AGENT_HOME", filepath.Join(home, ".scenery")); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
