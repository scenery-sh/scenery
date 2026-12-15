package repoinfo

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
)

// HashInputs binds an explicit inventory, file contents, modes, deletions and
// symlink targets. It never follows symlinks or executes an inventory command.
func HashInputs(root string, paths []string) (string, error) {
	return (*InputDigests)(nil).HashInputs(root, paths)
}

func (c *InputDigests) HashInputs(root string, paths []string) (string, error) {
	paths = slices.Clone(paths)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	// Read files concurrently, but fold records and report errors in path order.
	type record struct {
		key, sum digest
		value    string
		err      error
	}
	records := make([]record, len(paths))
	workers := min(8, runtime.GOMAXPROCS(0), len(paths))
	var wg sync.WaitGroup
	for start := range workers {
		wg.Go(func() {
			buf := make([]byte, 256*1024)
			for i := start; i < len(paths); i += workers {
				records[i].value, records[i].err = c.inputRecord(root, paths[i], buf, &records[i].key, &records[i].sum)
				if records[i].err != nil {
					return
				}
			}
		})
	}
	wg.Wait()
	var next map[digest]digest
	if c != nil {
		next = make(map[digest]digest, len(records))
	}
	hash := sha256.New()
	for _, r := range records {
		if r.err != nil {
			return "", r.err
		}
		if r.key != (digest{}) {
			next[r.key] = r.sum
		}
		_, _ = io.WriteString(hash, r.value)
	}
	if c != nil {
		c.entries = next
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func (c *InputDigests) inputRecord(root, path string, buf []byte, key, sum *digest) (string, error) {
	if path == "" {
		return "", nil
	}
	if !filepath.IsLocal(path) {
		return "", fmt.Errorf("validation input is outside repository: %q", path)
	}
	abs := filepath.Join(root, path)
	info, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		return path + "\x00missing\x00", nil
	}
	if err != nil {
		return "", err
	}
	var value string
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		value, err = os.Readlink(abs)
		if err != nil {
			return "", err
		}
	case info.Mode().IsRegular():
		if c != nil {
			*key = c.inputKey(path, info)
			if hit, ok := c.entries[*key]; ok && *key != (digest{}) {
				*sum = hit
				value = hex.EncodeToString(hit[:])
				break
			}
		}
		file, err := os.Open(abs)
		if err != nil {
			return "", err
		}
		content := sha256.New()
		// Hide File.WriteTo so CopyBuffer reuses the worker's buffer.
		_, copyErr := io.CopyBuffer(content, struct{ io.Reader }{file}, buf)
		closeErr := file.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		*sum = digest(content.Sum(nil))
		if *key != (digest{}) {
			after, err := os.Lstat(abs)
			if err != nil || c.inputKey(path, after) != *key {
				return "", fmt.Errorf("validation input changed while reading: %s", path)
			}
		}
		value = hex.EncodeToString(sum[:])
	default:
		return "", fmt.Errorf("unsupported validation input: %s", path)
	}
	return path + "\x00" + info.Mode().String() + "\x00" + value + "\x00", nil
}
