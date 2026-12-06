#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 2 ]]; then
  echo "Usage: ./scripts/ship.sh \"<commit message>\" <path>..." >&2
  exit 2
fi

msg="$1"
shift

if [[ -z "${msg// /}" ]]; then
  echo "Commit message must not be empty." >&2
  exit 2
fi

for p in "$@"; do
  case "$p" in
    .|./|-A|--all|-a)
      echo "Refusing blanket path '$p'; pass explicit paths." >&2
      exit 2
      ;;
    .scenery|.scenery/*|*/.scenery/*|node_modules|node_modules/*|*/node_modules/*|coverage|coverage/*|*/coverage/*|.DS_Store|*/.DS_Store|.env|.env.*|*/.env|*/.env.*)
      echo "Refusing forbidden artifact path '$p'." >&2
      exit 2
      ;;
  esac
done

branch="$(git rev-parse --abbrev-ref HEAD)"
if [[ "$branch" != "main" ]]; then
  echo "Current branch is '$branch', expected 'main'. Fast-forward/rebase onto main first." >&2
  exit 2
fi

git add -- "$@"

if git diff --cached --quiet; then
  echo "Nothing staged to commit for the specified paths." >&2
  exit 1
fi

git commit -m "$msg"
git pull --rebase --autostash origin main
git push origin main
