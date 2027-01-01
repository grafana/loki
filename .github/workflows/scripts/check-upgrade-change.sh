#!/usr/bin/env bash
# Checks the staged change (git diff --cached) before the dependency upgrade workflow turns it into a pull request. It
# fails unless the change is a small, ordinary edit. It runs once after Claude has written the files and once more, on
# the patch itself, in the job that holds the write token.
set -euo pipefail

max_files="${MAX_FILES:-15}"
max_lines="${MAX_LINES:-500}"

changed=$(git diff --cached --name-only --no-renames)
if [ -z "$changed" ]; then
  echo "::error::The change is empty."
  exit 1
fi

fail=0

# Files that must never change, and paths that leave the repository.
forbidden=$(printf '%s\n' "$changed" | grep -E '^(\.github/|\.finding/|vendor/)|^go\.(mod|sum)$|(^|/)\.\.(/|$)|^/' || true)
if [ -n "$forbidden" ]; then
  echo "::error::The change touches files that are off limits: $(echo "$forbidden" | tr '\n' ' ')"
  fail=1
fi

# Only ordinary source, documentation and data files.
unexpected=$(printf '%s\n' "$changed" | grep -v -E '\.(go|md|yaml|yml|json)$' || true)
if [ -n "$unexpected" ]; then
  echo "::error::The change touches file types that are not allowed: $(echo "$unexpected" | tr '\n' ' ')"
  fail=1
fi

files=$(printf '%s\n' "$changed" | wc -l | tr -d ' ')
if [ "$files" -gt "$max_files" ]; then
  echo "::error::The change touches $files files, more than the limit of $max_files."
  fail=1
fi

# Added plus deleted lines. A binary file shows "-" and counts as too large.
lines=$(git diff --cached --numstat --no-renames | awk '{ if ($1 == "-" || $2 == "-") s += 1000000; else s += $1 + $2 } END { print s + 0 }')
if [ "$lines" -gt "$max_lines" ]; then
  echo "::error::The change touches $lines lines, more than the limit of $max_lines."
  fail=1
fi

# No symlinks, submodules, executables or mode changes.
modes=$(git diff --cached --summary --no-renames | grep -E 'mode change|create mode (120000|160000|100755)' || true)
if [ -n "$modes" ]; then
  echo "::error::The change adds or changes symlinks, submodules or executable files."
  fail=1
fi

# Go files must be formatted.
unformatted=""
while IFS= read -r f; do
  case "$f" in
  *.go)
    if [ -f "$f" ]; then
      out=$(gofmt -l "$f" 2>&1) || out="$f"
      unformatted="$unformatted$out "
    fi
    ;;
  esac
done <<<"$changed"
if [ -n "${unformatted// /}" ]; then
  echo "::error::These files are not gofmt-formatted: $unformatted"
  fail=1
fi

exit "$fail"
