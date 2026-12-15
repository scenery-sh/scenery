package repoinfo

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHashInputsOrderedRecords(t *testing.T) {
	root := t.TempDir()
	var paths []string
	var records string
	for i := range 19 {
		name := fmt.Sprintf("%02d", i)
		paths = append([]string{name}, paths...)
		if i == 3 {
			records += name + "\x00missing\x00"
			continue
		}
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		records += fmt.Sprintf("%s\x00%s\x00%x\x00", name, info.Mode(), sha256.Sum256([]byte(name)))
	}
	got, err := HashInputs(root, append(paths, "", "03", "08"))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(records))); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestInputDigestCacheInvalidation(t *testing.T) {
	root := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("HOME", cacheDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	file := filepath.Join(root, "input")
	if err := os.WriteFile(file, []byte("good"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"input"}
	check := func(c *InputDigests) string {
		t.Helper()
		got, err := c.HashInputs(root, paths)
		if err != nil {
			t.Fatal(err)
		}
		want, err := HashInputs(root, paths)
		if err != nil || got != want {
			t.Fatalf("cached %q, uncached %q, error %v", got, want, err)
		}
		return got
	}
	// Move the reuse cutoff past the fixture without waiting for a clock tick.
	c := LoadInputDigests(root)
	if c == nil {
		t.Skip("no user cache directory")
	}
	c.cutoff = time.Now().Add(time.Second).UnixNano()
	first := check(c)
	if len(c.entries) == 0 {
		t.Skip("no reliable file identity")
	}
	c.Save()
	c = LoadInputDigests(root)
	if len(c.entries) != 1 {
		t.Fatal("cached file was not loaded")
	}
	c.cutoff = time.Now().Add(time.Second).UnixNano()
	if check(c) != first {
		t.Fatal("unstable input revision")
	}
	if err := os.WriteFile(file, []byte("oops"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	c.cutoff = time.Now().UnixNano()
	if check(c) == first {
		t.Fatal("same-size edit was missed")
	}
	if err := os.Rename(file, file+"2"); err != nil {
		t.Fatal(err)
	}
	paths = append(paths, "input2")
	check(c)
	if err := os.WriteFile(c.path, make([]byte, 96), 0600); err != nil {
		t.Fatal(err)
	}
	if reloaded := LoadInputDigests(root); len(reloaded.entries) != 0 {
		t.Fatal("corrupt cache accepted")
	}
}
