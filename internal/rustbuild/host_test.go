package rustbuild

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPruneOldHostDigestsKeepsActiveTargetAndNewest(t *testing.T) {
	t.Parallel()

	cache := t.TempDir()
	targetDir := filepath.Join(cache, "target")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	digests := []string{
		strings.Repeat("a", 64),
		strings.Repeat("b", 64),
		strings.Repeat("c", 64),
		strings.Repeat("d", 64),
		strings.Repeat("e", 64),
	}
	base := time.Now().Add(-5 * time.Hour)
	for i, d := range digests {
		dir := filepath.Join(cache, d)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(dir, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	pruneOldHostDigests(cache, digests[4], 3)

	for _, kept := range []string{"target", digests[4], digests[3], digests[2]} {
		if _, err := os.Stat(filepath.Join(cache, kept)); err != nil {
			t.Errorf("expected %s to be kept: %v", kept, err)
		}
	}
	for _, removed := range []string{digests[0], digests[1]} {
		if _, err := os.Stat(filepath.Join(cache, removed)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be pruned, stat err=%v", removed, err)
		}
	}
}

func TestResolvePrebuiltHostPrecedenceAndDigestVerification(t *testing.T) {
	digest, err := HostSourceDigest()
	if err != nil || len(digest) != 64 {
		t.Fatalf("HostSourceDigest() = %q, err=%v", digest, err)
	}

	// 1. Digest-matched sibling scenery-kernel beside scenery binary wins without Cargo.
	binDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fakeCLI := filepath.Join(binDir, "scenery")
	fakeKernel := filepath.Join(binDir, "scenery-kernel")
	if err := os.WriteFile(fakeCLI, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeKernel, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "scenery-kernel.digest"), []byte(digest+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := resolvePrebuiltHost(t.TempDir(), digest, func() (string, error) { return fakeCLI, nil })
	if err != nil || got != fakeKernel {
		t.Fatalf("sibling prebuilt = %q err=%v, want %q", got, err, fakeKernel)
	}

	// 2. Mismatched sibling digest is ignored, falling through to cache.
	if err := os.WriteFile(filepath.Join(binDir, "scenery-kernel.digest"), []byte(strings.Repeat("0", 64)), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheRoot := t.TempDir()
	cachedKernel := PrebuiltHostPath(cacheRoot, digest)
	if err := os.MkdirAll(filepath.Dir(cachedKernel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedKernel, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = resolvePrebuiltHost(cacheRoot, digest, func() (string, error) { return fakeCLI, nil })
	if err != nil || got != cachedKernel {
		t.Fatalf("cached prebuilt = %q err=%v, want %q", got, err, cachedKernel)
	}

	// 3. Explicit SCENERY_KERNEL_BIN takes precedence and fails closed if invalid.
	t.Setenv("SCENERY_KERNEL_BIN", "relative/path")
	if _, err := resolvePrebuiltHost(cacheRoot, digest, nil); err == nil {
		t.Fatal("expected error for relative SCENERY_KERNEL_BIN")
	}
	overrideKernel := filepath.Join(t.TempDir(), "custom-kernel")
	if err := os.WriteFile(overrideKernel, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCENERY_KERNEL_BIN", overrideKernel)
	got, err = resolvePrebuiltHost(cacheRoot, digest, nil)
	if err != nil || got != overrideKernel {
		t.Fatalf("override prebuilt = %q err=%v, want %q", got, err, overrideKernel)
	}
}
