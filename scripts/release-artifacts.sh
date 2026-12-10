#!/usr/bin/env bash
# Package prebuilt Scenery CLI + scenery-kernel release archives with SHA-256
# checksums so applications pinning `framework_version` run with zero Go or
# Rust prerequisites. Builds for the host platform only; the release workflow
# runs it once per supported platform and merges checksums.txt afterwards.
#
# Usage:
#   ./scripts/release-artifacts.sh <version> [output-dir]
# Example:
#   ./scripts/release-artifacts.sh v0.4.0 dist/releases
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "Usage: $0 <version> [output-dir]" >&2
  exit 2
fi

VERSION="$1"
OUT_DIR="${2:-dist/releases}"
# Prebuilt resolution (internal/build/prebuilt_release.go) only accepts
# canonical semantic versions such as v0.4.0 or v0.4.0-rc.1.
if [[ ! "$VERSION" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "error: version must be an exact semantic version such as v0.4.0, got '${VERSION}'" >&2
  exit 2
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "$ROOT"
mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd -P)"

HOST_OS="$(go env GOOS)"
HOST_ARCH="$(go env GOARCH)"
PLATFORM="${HOST_OS}-${HOST_ARCH}"
case "$PLATFORM" in
  darwin-arm64 | linux-amd64 | linux-arm64) ;;
  *)
    echo "error: prebuilt releases support darwin-arm64, linux-amd64, and linux-arm64 (host is ${PLATFORM})" >&2
    exit 1
    ;;
esac

TOOLCHAIN="$(awk -F'"' '/channel/{print $2; exit}' rust-toolchain.toml)"
# The kernel digest embeds rustbuild.HostToolchain; a kernel compiled with any
# other toolchain would be recorded under a digest it does not match.
HOST_TOOLCHAIN="$(awk -F'"' '/^const HostToolchain = /{print $2; exit}' internal/rustbuild/host.go)"
if [[ -z "$TOOLCHAIN" || "$TOOLCHAIN" != "$HOST_TOOLCHAIN" ]]; then
  echo "error: rust-toolchain.toml channel '${TOOLCHAIN}' does not match rustbuild.HostToolchain '${HOST_TOOLCHAIN}'" >&2
  exit 1
fi
COMMIT="$(git rev-parse HEAD 2>/dev/null || echo unknown)"
BUILT_AT="$(git log -1 --format=%cI 2>/dev/null || true)"

STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

echo "==> Building scenery ${VERSION} (${PLATFORM})"
# Static (CGO-free) build so the CLI runs on any libc; names match cmd/scenery/version.go.
CGO_ENABLED=0 go build -trimpath -buildvcs=false \
  -ldflags="-X=main.sceneryVersion=${VERSION} -X=main.sceneryCommit=${COMMIT} -X=main.sceneryBuiltAt=${BUILT_AT}" \
  -o "${STAGE}/scenery" ./cmd/scenery

echo "==> Building scenery-kernel (rust ${TOOLCHAIN})"
cargo "+${TOOLCHAIN}" build --locked --release \
  --manifest-path sdk/rust/scenery-kernel/Cargo.toml \
  --target-dir "${STAGE}/rust-target"
cp "${STAGE}/rust-target/release/scenery-kernel" "${STAGE}/scenery-kernel"
chmod 0755 "${STAGE}/scenery" "${STAGE}/scenery-kernel"

# Record the exact embedded host source digest so the released CLI recognizes
# its sibling scenery-kernel without invoking Cargo. Fail closed: an archive
# without the digest would silently fall back to compiling with Cargo.
DIGEST="$(go run ./scripts/host-digest)"
if [[ ! "$DIGEST" =~ ^[0-9a-f]{64}$ ]]; then
  echo "error: scripts/host-digest returned an invalid digest: '${DIGEST}'" >&2
  exit 1
fi
printf '%s\n' "$DIGEST" > "${STAGE}/scenery-kernel.digest"
chmod 0644 "${STAGE}/scenery-kernel.digest"

ARCHIVE="scenery-${VERSION}-${PLATFORM}.tar.gz"
# COPYFILE_DISABLE keeps macOS tar from adding AppleDouble `._*` entries, which
# the prebuilt extractor rejects as unexpected.
COPYFILE_DISABLE=1 tar -C "$STAGE" -czf "${OUT_DIR}/${ARCHIVE}" \
  scenery scenery-kernel scenery-kernel.digest

(
  cd "$OUT_DIR"
  shopt -s nullglob
  archives=(scenery-"${VERSION}"-*.tar.gz)
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "${archives[@]}" > checksums.txt
  else
    shasum -a 256 "${archives[@]}" > checksums.txt
  fi
)

echo "Packaged ${OUT_DIR}/${ARCHIVE}"
