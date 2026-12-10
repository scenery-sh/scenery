package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"scenery.sh/internal/repoinfo"
)

// Inventory includes tracked deletions and non-ignored untracked files. Hash
// link targets rather than following them outside the repository.
func harnessInputRevision(ctx context.Context, root string) (string, error) {
	output, err := runHarnessGit(ctx, root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("inventory validation inputs: %w", err)
	}
	return hashHarnessInputs(root, strings.Split(output, "\x00"))
}

func hashHarnessInputs(root string, paths []string) (string, error) {
	return repoinfo.HashInputs(root, paths)
}

// Publish all run observations together. Later runs only replace navigation
// copies; acceptance links always identify the immutable archive directory.
func publishHarnessRun(root string, resp harnessSelfResponse, contextPack harnessAgentContext) error {
	if resp.Run == nil || resp.Run.ID == "" || filepath.Base(resp.Run.ID) != resp.Run.ID || resp.Run.ID == "." || resp.Run.ID == ".." {
		return fmt.Errorf("invalid validation run identity")
	}
	if contextPack.Run == nil || *contextPack.Run != *resp.Run || resp.Run.ArchivePath != filepath.ToSlash(filepath.Join(".scenery", "harness", "runs", resp.Run.ID)) {
		return fmt.Errorf("report and context must share the same run archive and input identity")
	}
	runs := filepath.Join(root, ".scenery", "harness", "runs")
	if err := os.MkdirAll(runs, 0o755); err != nil {
		return err
	}
	destination := filepath.Join(runs, resp.Run.ID)
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		return fmt.Errorf("validation run already exists or cannot be inspected: %s", destination)
	}
	staging, err := os.MkdirTemp(runs, ".pending-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	for _, item := range []struct {
		name  string
		value any
	}{
		{"self.json", resp},
		{"verification.json", resp.Verification},
		{"summary.json", buildHarnessSelfSummary(resp)},
		{"agent-context.json", contextPack},
		{"agent-context-summary.json", buildHarnessAgentContextSummary(resp, contextPack)},
	} {
		if err := writeHarnessJSONFile(filepath.Join(staging, item.name), item.value); err != nil {
			return err
		}
	}
	if err := os.Rename(staging, destination); err != nil {
		return err
	}
	if err := writeHarnessJSONFile(filepath.Join(root, ".scenery", "harness", "self-latest.json"), resp); err != nil {
		return err
	}
	if err := writeHarnessSelfOracleArtifacts(root, resp, contextPack); err != nil {
		return err
	}
	return pruneHarnessRuns(runs, harnessRunRetention, harnessReferencedRuns(resp))
}

// harnessRunRetention bounds how many timestamped run archives stay on disk.
const harnessRunRetention = 20

// harnessRunIDLayout is the fixed-width, lexically sortable run identity.
const harnessRunIDLayout = "20060102T150405.000000000Z"

// harnessReferencedRuns lists archives the published report still links to:
// the run itself, its timing baseline, and verification lane proofs.
func harnessReferencedRuns(resp harnessSelfResponse) map[string]bool {
	keep := map[string]bool{resp.Run.ID: true}
	if resp.TestTiming != nil && resp.TestTiming.BaselineRun != "" {
		keep[resp.TestTiming.BaselineRun] = true
	}
	if resp.Verification != nil {
		for _, lane := range resp.Verification.Lanes {
			if lane.RunID != "" {
				keep[lane.RunID] = true
			}
		}
	}
	return keep
}

// pruneHarnessRuns removes the oldest run archive directories beyond limit.
// Only directories named by the run-id timestamp layout are candidates. Runs
// in keep, the newest qualified fresh timing baseline and the runs
// test-timing-latest.json names survive even outside the newest limit, so
// cached or quick runs never evict the history a fresh run compares against.
func pruneHarnessRuns(runs string, limit int, keep map[string]bool) error {
	entries, err := os.ReadDir(runs)
	if err != nil {
		return err
	}
	var ids []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := time.Parse(harnessRunIDLayout, entry.Name()); err != nil || len(entry.Name()) != len(harnessRunIDLayout) {
			continue
		}
		ids = append(ids, entry.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	keep = harnessTimingRetainedRuns(runs, ids, keep)
	for i, id := range ids {
		if i < limit || keep[id] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(runs, id)); err != nil {
			return err
		}
	}
	return nil
}

// harnessTimingRetainedRuns extends keep with the newest run that qualifies as
// a fresh timing baseline, scanning ids newest first, and with the run and
// baseline test-timing-latest.json beside runs references.
func harnessTimingRetainedRuns(runs string, ids []string, keep map[string]bool) map[string]bool {
	retained := make(map[string]bool, len(keep)+3)
	for id := range keep {
		retained[id] = true
	}
	for _, id := range ids {
		run, err := readHarnessJSON[harnessSelfResponse](filepath.Join(runs, id, "self.json"))
		if err == nil && qualifiedHarnessTimingBaseline(run) != nil {
			retained[id] = true
			break
		}
	}
	if latest, err := readHarnessJSON[harnessTestTimingReport](filepath.Join(filepath.Dir(runs), "test-timing-latest.json")); err == nil {
		for _, id := range []string{latest.RunID, latest.BaselineRun} {
			if id != "" {
				retained[id] = true
			}
		}
	}
	return retained
}

// Scope is part of identity: equal files checked against different bases do
// not certify the same integration command union.
func harnessScopedInputRevision(ctx context.Context, root, base string) (string, error) {
	input, err := harnessInputRevision(ctx, root)
	if err != nil || base == "" {
		return input, err
	}
	head, err := runHarnessGit(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(input + "\x00" + base + "\x00" + strings.TrimSpace(head)))
	return "sha256:" + hex.EncodeToString(hash[:]), nil
}
