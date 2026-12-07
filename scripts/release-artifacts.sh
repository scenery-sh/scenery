#!/usr/bin/env bash
# Package prebuilt Scenery CLI + scenery-kernel release archives with SHA-256
# checksums so applications pinning `framework_version` run with zero Go or
# Rust prerequisites.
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
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "$ROOT"

HOST_OS="$(go env GOOS)"
HOST_ARCH="$(go env GOARCH)"
PLATFORM="${HOST_OS}-${HOST_ARCH}"
TOOLCHAIN="$(awk -F'"' '/channel/{print $2; exit}' rust-toolchain.toml)"
COMMIT="$(git rev-parse HEAD 2>/dev/null || echo unknown)"

mkdir -p "$OUT_DIR"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

echo "==> Building scenery ${VERSION} (${PLATFORM})"
go build -trimpath -buildvcs=false \
  -ldflags="-X=main.sceneryVersion=${VERSION} -X=main.sceneryCommit=${COMMIT}" \
  -o "${STAGE}/scenery" ./cmd/scenery

echo "==> Building scenery-kernel (rust ${TOOLCHAIN})"
cargo "+${TOOLCHAIN}" build --locked --release \
  --manifest-path sdk/rust/scenery-kernel/Cargo.toml \
  --target-dir "${STAGE}/rust-target"
cp "${STAGE}/rust-target/release/scenery-kernel" "${STAGE}/scenery-kernel"
chmod 0755 "${STAGE}/scenery" "${STAGE}/scenery-kernel"

# Record the exact embedded host source digest so the released CLI recognizes
# its sibling scenery-kernel without invoking Cargo.
DIGEST="$(go run ./scripts/host-digest 2>/dev/null || true)"
if [[ -n "$DIGEST" ]]; then
  printf '%s\n' "$DIGEST" > "${STAGE}/scenery-kernel.digest"
fi

ARCHIVE="scenery-${VERSION}-${PLATFORM}.tar.gz"
FILES=(scenery scenery-kernel)
if [[ -f "${STAGE}/scenery-kernel.digest" ]]; then
  FILES+=(scenery-kernel.digest)
fi
tar -C "$STAGE" -czf "${OUT_DIR}/${ARCHIVE}" "${FILES[@]}"

(
  cd "$OUT_DIR"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum scenery-"${VERSION}"-*.tar.gz > checksums.txt
  else
    shasum -a 256 scenery-"${VERSION}"-*.tar.gz > checksums.txt
  fi
)

echo "Packaged ${OUT_DIR}/${ARCHIVE}"
