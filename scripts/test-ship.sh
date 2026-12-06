#!/usr/bin/env bash
set -euo pipefail

ship="$(cd "$(dirname "$0")" && pwd)/ship.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
git init -q --bare --initial-branch=main "$tmp/origin"
git init -q --initial-branch=main "$tmp/checkout"
cd "$tmp/checkout"
git config user.name "Test Fixture"
git config user.email "fixture@example.test"
git config commit.gpgsign false
git remote add origin "$tmp/origin"
mkdir app
touch app/staged
git add app/staged
git commit -qm initial
git push -qu origin main

echo unrelated > app/staged
git add app/staged
echo change > 'app/[literal]'
if "$ship" directory app; then
  echo "Accepted a directory" >&2
  exit 1
fi
"$ship" scoped 'app/[literal]'
[[ "$(git diff-tree --no-commit-id --name-only -r HEAD)" == 'app/[literal]' ]]
[[ "$(git diff --cached --name-only)" == app/staged ]]
[[ "$(git rev-parse HEAD)" == "$(git rev-parse origin/main)" ]]
