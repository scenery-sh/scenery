package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"scenery.sh/internal/atomicfile"
	"scenery.sh/internal/playground"
)

// A locally installed validator opts this worktree into a private, separate
// origin. Never expose the full internal schema on the application's listener.
func (s *devSupervisor) startPlayground() (func(), error) {
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	const module = ".scenery/playground/validator.wasm"
	info, err := root.Stat(module)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return nil, fmt.Errorf("invalid Playground module %s", module)
	}
	wasm, err := root.ReadFile(module)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(wasm, []byte("\x00asm\x01\x00\x00\x00")) {
		return nil, fmt.Errorf("invalid Playground module %s", module)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := listener.Addr().String()
	server := &http.Server{
		Handler: playground.Handler(s.root, addr, wasm, func() string {
			s.mu.RLock()
			defer s.mu.RUnlock()
			if s.host == nil || s.current == nil {
				return ""
			}
			if serving := s.host.status.Serving; serving != nil {
				return serving.ContractRevision
			}
			if s.host.manifest != nil {
				return s.host.manifest.ContractRevision
			}
			return ""
		}),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	const path = ".scenery/playground/port"
	if err := atomicfile.WriteRoot(root, path, []byte(port), 0600, atomicfile.Options{}); err != nil {
		_ = listener.Close()
		return nil, err
	}
	s.playgroundURL = "http://" + addr
	go func() { _ = server.Serve(listener) }()
	return func() {
		_ = server.Close()
		if dir, err := os.OpenRoot(s.root); err == nil {
			defer func() { _ = dir.Close() }()
			if current, err := dir.ReadFile(path); err == nil && string(current) == port {
				_ = dir.Remove(path)
			}
		}
	}, nil
}

func playgroundURL(root string) string {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return ""
	}
	defer func() { _ = dir.Close() }()
	raw, err := dir.ReadFile(".scenery/playground/port")
	if err != nil {
		return ""
	}
	port, err := strconv.ParseUint(string(raw), 10, 16)
	if err != nil || port == 0 {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}
