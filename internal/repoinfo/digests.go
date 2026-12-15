package repoinfo

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"scenery.sh/internal/atomicfile"
	"scenery.sh/internal/filemeta"
)

type digest = [sha256.Size]byte

// InputDigests is a best-effort per-checkout cache. Each scan still enumerates
// the workspace and checks the metadata of every file, including untracked files.
type InputDigests struct {
	path    string
	cutoff  int64
	entries map[digest]digest
}

func LoadInputDigests(root string) *InputDigests {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	path := filepath.Join(dir, "scenery", "validation-v1", fmt.Sprintf("%x", sha256.Sum256([]byte(root))))
	c := &InputDigests{path: path, cutoff: time.Now().Add(-time.Second).UnixNano()}
	data, err := os.ReadFile(path)
	if err != nil || len(data)%64 != 32 || sha256.Sum256(data[32:]) != digest(data[:32]) {
		return c
	}
	c.entries = make(map[digest]digest, len(data)/64)
	for data = data[32:]; len(data) > 0; data = data[64:] {
		c.entries[digest(data[:32])] = digest(data[32:64])
	}
	return c
}

func (c *InputDigests) inputKey(path string, info os.FileInfo) digest {
	id, ok := filemeta.Read(info)
	// Never retain a timestamp still within a coarse filesystem clock tick.
	if !ok || id.ChangeTimeNano == 0 || id.Inode == 0 || id.ChangeTimeNano >= c.cutoff {
		return digest{}
	}
	var b [48]byte
	for i, v := range [...]uint64{id.Device, id.Inode, uint64(id.ChangeTimeNano), uint64(info.ModTime().UnixNano()), uint64(info.Size()), uint64(info.Mode())} {
		binary.LittleEndian.PutUint64(b[i*8:], v)
	}
	h := sha256.New()
	h.Write(b[:])
	h.Write([]byte(path))
	return digest(h.Sum(nil))
}

// Save replaces the previous inventory atomically. Partial or corrupt files are misses.
func (c *InputDigests) Save() {
	if c == nil || c.entries == nil {
		return
	}
	data := make([]byte, 32, 32+64*len(c.entries))
	for key, value := range c.entries {
		data = append(data, key[:]...)
		data = append(data, value[:]...)
	}
	sum := sha256.Sum256(data[32:])
	copy(data, sum[:])
	_ = atomicfile.Write(c.path, data, 0600, atomicfile.Options{})
}
