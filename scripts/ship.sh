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

present=()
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
  # Even a literal directory path selects every tracked file below it.
  if [[ "$p" == */ || "$p" == */. || "$p" == */.. || ( ! -L "$p" && -d "$p" ) ]]; then
    echo "Expected a file, got directory '$p'." >&2
    exit 2
  fi
  if [[ -e "$p" || -L "$p" ]]; then
    present+=("$p")
  fi
done

branch="$(git rev-parse --abbrev-ref HEAD)"
if [[ "$branch" != "main" ]]; then
  echo "Current branch is '$branch', expected 'main'. Fast-forward/rebase onto main first." >&2
  exit 2
fi

# Deleted directories are still recursive pathspecs in HEAD.
directories="$(git --literal-pathspecs ls-tree -d --name-only HEAD -- "$@")"
if [[ -n "$directories" ]]; then
  echo "Expected files, got directories in HEAD: $directories" >&2
  exit 2
fi

# A push would also publish every local commit missing from origin/main.
git fetch --quiet origin main
upstream="$(git rev-parse FETCH_HEAD)"
if ! git merge-base --is-ancestor HEAD "$upstream"; then
  echo "Local main has unpublished commits. Resolve them before shipping." >&2
  exit 1
fi

# commit --only handles deletions, including files already removed from the index.
if (( ${#present[@]} )); then
  git --literal-pathspecs add -- "${present[@]}"
fi

if git --literal-pathspecs diff --quiet HEAD -- "$@"; then
  echo "Nothing staged to commit for the specified paths." >&2
  exit 1
fi

git --literal-pathspecs commit --only -m "$msg" -- "$@"
# Autostash can turn unrelated staged changes into unstaged changes.
if [[ "$(git rev-parse HEAD^)" != "$upstream" ]] && git diff --cached --quiet; then
  git rebase --autostash "$upstream"
fi
git push origin main
