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
  esac
  if [[ ! -L "$p" ]] && { [[ -d "$p" ]] || [[ ! -e "$p" && "$(git cat-file -t "HEAD:$p" 2>/dev/null)" == tree ]]; }; then
    echo "Expected a file, got directory '$p'." >&2
    exit 2
  fi
done

branch="$(git rev-parse --abbrev-ref HEAD)"
if [[ "$branch" != "main" ]]; then
  echo "Current branch is '$branch', expected 'main'. Fast-forward/rebase onto main first." >&2
  exit 2
fi

git --literal-pathspecs add -- "$@"

if git --literal-pathspecs diff --cached --quiet -- "$@"; then
  echo "Nothing staged to commit for the specified paths." >&2
  exit 1
fi

git --literal-pathspecs commit --only -m "$msg" -- "$@"
git -c stash.index=true pull --rebase --autostash origin main
git push origin main
