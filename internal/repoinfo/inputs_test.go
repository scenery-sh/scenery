package repoinfo

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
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
