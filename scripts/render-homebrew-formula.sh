#!/bin/sh
# Render a Homebrew formula (Formula/scenery.rb) for a published release from
# its checksums.txt. Output is deterministic and written to stdout.
#
# Usage:
#   ./scripts/render-homebrew-formula.sh <version> <checksums.txt> > Formula/scenery.rb
#
# The binaries go to libexec and only `scenery` is symlinked into bin: the CLI
# resolves its own symlink (filepath.EvalSymlinks) and then finds the sibling
# scenery-kernel + scenery-kernel.digest, which must stay regular files.
set -eu

if [ $# -ne 2 ]; then
	echo "Usage: $0 <version> <checksums.txt>" >&2
	exit 2
fi
version="$1"
checksums="$2"
printf '%s\n' "$version" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$' || {
	echo "error: version must be an exact semantic version such as v0.4.0, got '$version'" >&2
	exit 2
}
[ -r "$checksums" ] || {
	echo "error: cannot read $checksums" >&2
	exit 1
}

download="https://github.com/scenery-sh/scenery/releases/download/$version"

# One pass over checksums.txt prints the darwin-arm64, linux-amd64, and
# linux-arm64 archive hashes in that order, or fails naming the missing one.
sums="$(awk -v v="$version" -v src="$checksums" '
	BEGIN { split("darwin-arm64 linux-amd64 linux-arm64", p, " ") }
	{ name = $2; sub(/^\*/, "", name) }
	length($1) == 64 && $1 ~ /^[0-9a-fA-F]+$/ { sum[name] = tolower($1) }
	END {
		for (i = 1; i <= 3; i++) {
			f = "scenery-" v "-" p[i] ".tar.gz"
			if (!(f in sum)) { print "error: " src " does not list " f > "/dev/stderr"; exit 1 }
			print sum[f]
		}
	}' "$checksums")"
# shellcheck disable=SC2086
set -- $sums
darwin_arm64="$1"
linux_amd64="$2"
linux_arm64="$3"

cat <<RUBY
class Scenery < Formula
  desc "Polyglot application framework with a native kernel and local dev runtime"
  homepage "https://github.com/scenery-sh/scenery"
  version "${version#v}"
  license "Apache-2.0"

  on_macos do
    depends_on arch: :arm64

    url "$download/scenery-$version-darwin-arm64.tar.gz"
    sha256 "$darwin_arm64"
  end

  on_linux do
    on_intel do
      url "$download/scenery-$version-linux-amd64.tar.gz"
      sha256 "$linux_amd64"
    end

    on_arm do
      url "$download/scenery-$version-linux-arm64.tar.gz"
      sha256 "$linux_arm64"
    end
  end

  def install
    libexec.install "scenery", "scenery-kernel", "scenery-kernel.digest"
    bin.install_symlink libexec/"scenery"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/scenery version")
  end
end
RUBY
