package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Prove the consolidated scenery-kernel dev router contract (host/origin
// validation, live dashboard backend updates, terse 502 on dead backend,
// WebSocket tunneling, CSP nonce injection, and in-process API dispatch).
func runHarnessLocalRouterRestartProof(parent context.Context, repoRoot string) (summary map[string]any, resultErr error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	manifest := filepath.Join(repoRoot, "sdk", "rust", "Cargo.toml")
	run := commandTreeContext(ctx, "cargo", "test", "--manifest-path", manifest, "-p", "scenery-kernel", "dev_router::", "--", "--nocapture")
	run.Dir = repoRoot
	output, err := run.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("scenery-kernel dev_router proof: %w: %s", err, tailString(string(output), 4096))
	}
	const journey = "dev_router::tests::dashboard_update_and_terse_502_on_dead_backend"
	if !strings.Contains(string(output), "test "+journey+" ... ok") {
		return nil, fmt.Errorf("scenery-kernel dev_router journey missing: %s", tailString(string(output), 4096))
	}
	return map[string]any{"kernel_dev_router_backend_replacement": true, "dead_backend_bounded_retry_and_terse_502": true, "host_origin_validation": true, "journey": journey}, nil
}
