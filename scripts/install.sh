#!/bin/sh
# Install prebuilt Scenery binaries (scenery, scenery-kernel, and
# scenery-kernel.digest) from a checksum-verified GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/scenery-sh/scenery/main/scripts/install.sh | sh
#   curl -fsSL .../install.sh | sh -s -- --version v0.4.0 --dir ~/.local/bin
#
# The three files are installed side by side so the CLI finds its sibling
# scenery-kernel (matched by digest) without invoking Cargo.
set -eu

umask 022
REPO="scenery-sh/scenery"
SUPPORTED_PLATFORMS="darwin-arm64, linux-amd64, linux-arm64"

usage() {
	cat <<'USAGE'
Install prebuilt Scenery binaries.

Usage: install.sh [--version <vX.Y.Z>] [--dir <install-dir>] [--base-url <url>]

Options:
  --version <vX.Y.Z>  Release to install (env SCENERY_VERSION; default: latest release)
  --dir <path>        Install directory (env SCENERY_INSTALL_DIR; default: $HOME/.local/bin)
  --base-url <url>    Directory serving checksums.txt and the release archives
                      (env SCENERY_RELEASE_BASE_URL; requires --version)
  -h, --help          Show this help

Supported platforms: darwin-arm64, linux-amd64, linux-arm64
USAGE
}

say() { printf 'scenery-install: %s\n' "$*" >&2; }
die() {
	say "error: $*"
	exit 1
}

version="${SCENERY_VERSION:-}"
install_dir="${SCENERY_INSTALL_DIR:-}"
base_url="${SCENERY_RELEASE_BASE_URL:-}"

while [ $# -gt 0 ]; do
	case "$1" in
	--version) [ $# -ge 2 ] || die "--version needs a value"; version="$2"; shift 2 ;;
	--version=*) version="${1#*=}"; shift ;;
	--dir) [ $# -ge 2 ] || die "--dir needs a value"; install_dir="$2"; shift 2 ;;
	--dir=*) install_dir="${1#*=}"; shift ;;
	--base-url) [ $# -ge 2 ] || die "--base-url needs a value"; base_url="$2"; shift 2 ;;
	--base-url=*) base_url="${1#*=}"; shift ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown argument: $1" ;;
	esac
done

if [ -z "$install_dir" ]; then
	[ -n "${HOME:-}" ] || die "HOME is unset; pass --dir"
	install_dir="$HOME/.local/bin"
fi

# fetch <url> <output-file> [<url> <output-file>...]
# URLs are passed with --url (curl) or after -- (wget) so none can be parsed
# as an option.
fetch() {
	if command -v curl >/dev/null 2>&1; then
		pairs=$(($# / 2))
		while [ "$pairs" -gt 0 ]; do
			url="$1"
			out="$2"
			shift 2
			set -- "$@" -o "$out" --url "$url"
			pairs=$((pairs - 1))
		done
		curl -fsSL "$@"
	elif command -v wget >/dev/null 2>&1; then
		while [ $# -gt 0 ]; do
			wget -q -O "$2" -- "$1" || return 1
			shift 2
		done
	else
		die "curl or wget is required"
	fi
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1"
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1"
	else
		die "sha256sum or shasum is required to verify the download"
	fi
}

# Sets platform to one of the published <os>-<arch> pairs or exits.
detect_platform() {
	# shellcheck disable=SC2046
	set -- $(uname -sm)
	os="${1:-}"
	arch="${2:-}"
	case "$os" in
	Darwin) os=darwin ;;
	Linux) os=linux ;;
	*) die "unsupported OS '$os'; supported platforms: $SUPPORTED_PLATFORMS" ;;
	esac
	case "$arch" in
	arm64 | aarch64) arch=arm64 ;;
	x86_64 | amd64) arch=amd64 ;;
	*) die "unsupported architecture '$arch'; supported platforms: $SUPPORTED_PLATFORMS" ;;
	esac
	# An x86_64 shell under Rosetta still runs on Apple silicon.
	if [ "$os-$arch" = darwin-amd64 ] &&
		[ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
		arch=arm64
	fi
	platform="$os-$arch"
	case "$platform" in
	darwin-arm64 | linux-amd64 | linux-arm64) ;;
	*) die "no prebuilt release for $platform; supported platforms: $SUPPORTED_PLATFORMS" ;;
	esac
}

detect_platform

tmp="$(mktemp -d 2>/dev/null || mktemp -d -t scenery-install)"
stage=""
trap 'rm -rf "$tmp" ${stage:+"$stage"}' EXIT
trap 'exit 130' INT TERM

if [ -z "$version" ]; then
	[ -z "$base_url" ] || die "--base-url requires --version"
	say "resolving latest release of $REPO"
	fetch "https://api.github.com/repos/$REPO/releases/latest" "$tmp/latest.json" ||
		die "could not resolve the latest release; pass --version"
	version="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$tmp/latest.json")"
	version="${version%%[!0-9A-Za-z.-]*}"
	[ -n "$version" ] || die "could not resolve the latest release; pass --version"
fi
case "$version" in
[0-9]*) version="v$version" ;;
esac
# Shell-only shape check (vMAJOR.MINOR.PATCH[-PRERELEASE]); the release server
# decides whether the version exists.
case "$version" in
v[0-9]*.[0-9]*.[0-9]* | v[0-9]*.[0-9]*.[0-9]*-[0-9A-Za-z]*) ;;
*) die "version must be an exact semantic version such as v0.4.0, got '$version'" ;;
esac
case "${version#v}" in
*[!0-9A-Za-z.-]*) die "version must be an exact semantic version such as v0.4.0, got '$version'" ;;
esac

if [ -z "$base_url" ]; then
	base_url="https://github.com/$REPO/releases/download/$version"
fi
base_url="${base_url%/}"
case "$base_url" in
https://* | http://* | file://*) ;;
*) die "--base-url must be an https://, http://, or file:// URL, got '$base_url'" ;;
esac
archive="scenery-$version-$platform.tar.gz"

say "downloading $archive"
fetch "$base_url/checksums.txt" "$tmp/checksums.txt" "$base_url/$archive" "$tmp/$archive" ||
	die "could not download checksums.txt and $archive from $base_url"

expected="$(awk -v f="$archive" '($2 == f || $2 == "*" f) && length($1) == 64 && $1 ~ /^[0-9a-fA-F]+$/ {print tolower($1); exit}' "$tmp/checksums.txt")"
[ -n "$expected" ] || die "checksums.txt does not list $archive"
actual="$(sha256_of "$tmp/$archive")"
actual="${actual%% *}"
[ "$actual" = "$expected" ] || die "checksum mismatch for $archive: expected $expected, got $actual"

# Only the three flat release files are accepted; anything else (paths,
# traversal, extra files) is rejected before extraction.
tar -tzf "$tmp/$archive" >"$tmp/entries" || die "$archive is not a valid tar.gz archive"
seen=""
while IFS= read -r entry; do
	case "${entry#./}" in
	scenery | scenery-kernel | scenery-kernel.digest) seen="$seen ${entry#./}" ;;
	"" | .) ;;
	*) die "$archive contains unexpected entry '$entry'" ;;
	esac
done <"$tmp/entries"
for name in scenery scenery-kernel scenery-kernel.digest; do
	case "$seen " in
	*" $name "*) ;;
	*) die "$archive is missing regular file '$name'" ;;
	esac
done

# Extract into a staging directory beside the destination, then rename each
# file into place so every file is replaced atomically. scenery goes last: it
# only trusts a sibling kernel whose digest matches, so a partial update never
# runs a stale pair.
mkdir -p "$install_dir" || die "could not create $install_dir"
stage="$(mktemp -d "$install_dir/.scenery-install.XXXXXX")" || die "could not create a staging directory in $install_dir"
# -o keeps the archive's owner IDs from being restored when run as root.
tar -xzof "$tmp/$archive" -C "$stage" || die "could not extract $archive"
for name in scenery scenery-kernel scenery-kernel.digest; do
	if [ -L "$stage/$name" ] || [ ! -f "$stage/$name" ]; then
		die "$archive is missing regular file '$name'"
	fi
done
chmod 0755 "$stage/scenery" "$stage/scenery-kernel" || die "could not set permissions in $stage"
chmod 0644 "$stage/scenery-kernel.digest" || die "could not set permissions in $stage"
# mv renames the sources into place in argument order, each atomically.
mv -f "$stage/scenery-kernel.digest" "$stage/scenery-kernel" "$stage/scenery" "$install_dir/" ||
	die "could not install into $install_dir"

say "installed scenery $version ($platform) to $install_dir"
case ":${PATH:-}:" in
*":$install_dir:"*) ;;
*)
	say "$install_dir is not on your PATH; add it with:"
	printf '\n  export PATH="%s:$PATH"\n\n' "$install_dir" >&2
	;;
esac
say "get started: scenery new myapp && cd myapp && go mod tidy && scenery up"
