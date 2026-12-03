package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
)

func harnessAppEnvWithVictoria(ctx context.Context, repoRoot, home string) ([]string, error) {
	env := envWithOverrides(harnessAppEnv(home), "SCENERY_TOOLCHAIN_DIR="+filepath.Join(repoRoot, ".scenery/harness/worktree-runtime/victoria-toolchain"))
	for name, envName := range map[string]string{"metrics": "SCENERY_VICTORIA_METRICS_BIN", "logs": "SCENERY_VICTORIA_LOGS_BIN", "traces": "SCENERY_VICTORIA_TRACES_BIN"} {
		cmd := commandTreeContext(ctx, harnessLocalSceneryBinaryPath(repoRoot), "system", "toolchain", "sync", "--tool", "victoria-"+name, "-o", "json")
		cmd.Dir, cmd.Env = repoRoot, env
		var output, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("prepare managed Victoria %s: %w: %s", name, err, tailString(stderr.String(), 8192))
		}
		var status struct {
			Artifacts []struct {
				ManagedPath string `json:"managed_path"`
			} `json:"artifacts"`
		}
		if err := decodeCLIJSON(output.Bytes(), &status); err != nil {
			return nil, err
		}
		if len(status.Artifacts) != 1 || status.Artifacts[0].ManagedPath == "" {
			return nil, fmt.Errorf("managed Victoria %s did not identify one binary", name)
		}
		env = envWithOverrides(env, envName+"="+status.Artifacts[0].ManagedPath)
	}
	return envWithOverrides(env, "SCENERY_DEV_VICTORIA=1"), nil
}
