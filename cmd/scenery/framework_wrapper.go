package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"scenery.sh/internal/atomicfile"
)

const defaultFrameworkWrapperPath = "scripts/scenery"

type frameworkWrapperResult struct {
	cliPayloadIdentity
	OK      bool   `json:"ok"`
	AppRoot string `json:"app_root"`
	Path    string `json:"path"`
	Status  string `json:"status"`
	SHA256  string `json:"sha256"`
}

// canonicalFrameworkWrapperScript returns the minimal POSIX-sh thin wrapper
// managed by `scenery framework wrapper`. It requires no Bun/Node/Python runtime:
//   - Prebuilt apps (`framework_version` in .scenery.json) resolve or download a
//     SHA-256-verified release binary into the user cache without Go or Rust.
//   - Source/Go-module apps dispatch straight to `.scenery/build/framework.json`
//     (or `runtime-framework.json` for lifecycle commands) and bootstrap via Go
//     only on first preparation or `framework link`.
func canonicalFrameworkWrapperScript() []byte {
	return []byte(`#!/usr/bin/env sh
# Managed by "scenery framework wrapper" — do not hand-edit.
# Re-sync with: ./scripts/scenery framework wrapper
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
cd "$ROOT"

if [ -n "${SCENERY_BIN:-}" ]; then
  exec "$SCENERY_BIN" "$@"
fi

json_field() {
  sed -n "s/.*\"$2\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$1" 2>/dev/null | head -n 1
}

platform_slug() {
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  arch="$(uname -m)"
  case "$arch" in
    x86_64|amd64) arch="amd64" ;;
    arm64|aarch64) arch="arm64" ;;
    *) echo "scenery wrapper: unsupported architecture $arch" >&2; exit 2 ;;
  esac
  printf '%s-%s' "$os" "$arch"
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    echo "scenery wrapper: sha256sum or shasum is required to verify prebuilt releases" >&2
    exit 2
  fi
}

ensure_prebuilt() {
  ver="$1"
  plat="$(platform_slug)"
  if [ -n "${SCENERY_DEV_CACHE_DIR:-}" ]; then
    cache_root="$SCENERY_DEV_CACHE_DIR"
  elif [ "$(uname -s)" = "Darwin" ]; then
    cache_root="$HOME/Library/Caches/scenery"
  else
    cache_root="${XDG_CACHE_HOME:-$HOME/.cache}/scenery"
  fi
  rel_dir="$cache_root/releases/$ver/$plat"
  bin="$rel_dir/scenery"
  if [ -x "$bin" ] && [ ! -L "$bin" ]; then
    printf '%s' "$bin"
    return 0
  fi
  base_url="${SCENERY_RELEASE_BASE_URL:-https://github.com/scenery-sh/scenery/releases/download/$ver}"
  archive="scenery-$ver-$plat.tar.gz"
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT INT TERM
  curl -fsSL "$base_url/checksums.txt" -o "$tmp/checksums.txt"
  expected="$(awk -v f="$archive" '{ name=$2; sub(/^\*/, "", name); if (name == f) { print tolower($1); exit } }' "$tmp/checksums.txt")"
  if [ -z "$expected" ]; then
    echo "scenery wrapper: $archive not found in checksums.txt for $ver" >&2
    exit 2
  fi
  curl -fsSL "$base_url/$archive" -o "$tmp/$archive"
  actual="$(sha256_file "$tmp/$archive" | tr '[:upper:]' '[:lower:]')"
  if [ "$actual" != "$expected" ]; then
    echo "scenery wrapper: checksum mismatch for $archive (expected $expected, got $actual)" >&2
    exit 2
  fi
  mkdir -p "$tmp/extract"
  tar -xzf "$tmp/$archive" -C "$tmp/extract"
  mkdir -p "$(dirname "$rel_dir")"
  if [ ! -e "$rel_dir" ]; then
    mv "$tmp/extract" "$rel_dir"
  fi
  rm -rf "$tmp"
  trap - EXIT INT TERM
  printf '%s' "$bin"
}

if [ -f .scenery.json ]; then
  pinned="$(json_field .scenery.json framework_version || true)"
  if [ -n "$pinned" ]; then
    exec "$(ensure_prebuilt "$pinned")" "$@"
  fi
fi

if [ "${1:-}" = "framework" ] && [ "${2:-}" = "link" ] && [ -n "${3:-}" ] && [ -f "$3/cmd/scenery/main.go" ]; then
  link_src="$(CDPATH= cd -- "$3" && pwd -P)"
  if [ ! -f .scenery/build/framework.json ] || [ ! -f .scenery/framework/link.json ]; then
    shift 3
    exec env GOWORK=off go -C "$link_src" run ./cmd/scenery framework link "$link_src" --app-root "$ROOT" "$@"
  fi
fi

sel=".scenery/build/framework.json"
case "${1:-}" in
  ps|logs|traces|metrics|down)
    if [ -f .scenery/build/runtime-framework.json ]; then
      sel=".scenery/build/runtime-framework.json"
    fi
    ;;
esac

if [ -f "$sel" ] && [ ! -L "$sel" ]; then
  selected="$(json_field "$sel" executable || true)"
  if [ -n "$selected" ] && [ -x "$selected" ] && [ ! -L "$selected" ]; then
    exec "$selected" "$@"
  fi
fi

if [ -f go.mod ]; then
  replaced="$(GOWORK=off go list -m -f '{{if .Replace}}yes{{else}}no{{end}}' scenery.sh 2>/dev/null || echo no)"
  if [ "$replaced" = "yes" ]; then
    mod_dir="$(GOWORK=off go list -m -f '{{.Dir}}' scenery.sh)"
    exec env GOWORK=off go -C "$mod_dir" run ./cmd/scenery "$@"
  fi
  ver="$(GOWORK=off go list -m -f '{{.Version}}' scenery.sh 2>/dev/null || true)"
  if [ -n "$ver" ] && [ "$ver" != "v0.0.0" ]; then
    exec env GOWORK=off go run "scenery.sh/cmd/scenery@$ver" "$@"
  fi
fi

echo "scenery wrapper: no prepared framework found; set framework_version in .scenery.json or run 'scenery framework use'" >&2
exit 2
`)
}

func runFrameworkWrapper(stdout io.Writer, root string, opts frameworkOptions) error {
	relOut := strings.TrimSpace(opts.Output)
	if relOut == "" {
		relOut = defaultFrameworkWrapperPath
	}
	if filepath.IsAbs(relOut) {
		return usageErrorf("--output must be an app-root-relative path: %q", relOut)
	}
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(relOut)))
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
		return usageErrorf("--output must stay within the app root: %q", relOut)
	}

	target := filepath.Join(root, filepath.FromSlash(cleanRel))
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return preconditionErrorf("wrapper path %s must not be a symlink", cleanRel)
	}

	want := canonicalFrameworkWrapperScript()
	sum := sha256.Sum256(want)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	existing, readErr := os.ReadFile(target)
	exists := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}

	status := "written"
	if opts.Check {
		switch {
		case !exists:
			status = "missing"
		case bytes.Equal(existing, want):
			status = "current"
		default:
			status = "drifted"
		}
		res := frameworkWrapperResult{
			cliPayloadIdentity: newCLIPayloadIdentity("scenery.framework.wrapper"),
			OK:                 status == "current",
			AppRoot:            root,
			Path:               cleanRel,
			Status:             status,
			SHA256:             digest,
		}
		if opts.JSON {
			if err := writeCLIJSON(stdout, res); err != nil {
				return err
			}
		} else {
			_, _ = fmt.Fprintf(stdout, "framework wrapper %s: %s (%s)\n", status, cleanRel, digest)
		}
		if status != "current" {
			return &codedCLIError{err: fmt.Errorf("framework wrapper %s is %s; run scenery framework wrapper to update it", cleanRel, status), code: 3}
		}
		return nil
	}

	if exists && bytes.Equal(existing, want) {
		if info, err := os.Stat(target); err == nil && info.Mode()&0o111 != 0 {
			status = "current"
		}
	}
	if status != "current" {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := atomicfile.Write(target, want, 0o755, atomicfile.Options{SyncFile: true, SyncDir: true}); err != nil {
			return err
		}
	}
	res := frameworkWrapperResult{
		cliPayloadIdentity: newCLIPayloadIdentity("scenery.framework.wrapper"),
		OK:                 true,
		AppRoot:            root,
		Path:               cleanRel,
		Status:             status,
		SHA256:             digest,
	}
	if opts.JSON {
		return writeCLIJSON(stdout, res)
	}
	_, err := fmt.Fprintf(stdout, "framework wrapper %s: %s (%s)\n", status, cleanRel, digest)
	return err
}
