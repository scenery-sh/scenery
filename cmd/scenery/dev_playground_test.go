package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPlaygroundIsWorktreeScopedAndStopsWithSupervisor(t *testing.T) {
	root := t.TempDir()
	supervisor := &devSupervisor{root: root}
	stop, err := supervisor.startPlayground()
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if supervisor.playgroundURL != "" {
		t.Fatal("unexpected listener without a locally installed validator")
	}
	dir := filepath.Join(root, ".scenery", "playground")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "validator.wasm"), []byte("\x00asm\x01\x00\x00\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	stop, err = supervisor.startPlayground()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	url := playgroundURL(root)
	if url == "" || url != supervisor.playgroundURL {
		t.Fatal("detached and foreground URLs differ")
	}
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal(response.Status)
	}
	stop()
	if playgroundURL(root) != "" {
		t.Fatal("stale detached URL after shutdown")
	}
	if response, err = client.Get(url); err == nil {
		_ = response.Body.Close()
		t.Fatal("listener survived shutdown")
	}
}
