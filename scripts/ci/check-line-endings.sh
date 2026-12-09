#!/usr/bin/env bash
# Fails when a tracked text file is not stored with LF endings.
set -euo pipefail

violations=$(git ls-files --eol | awk '$1 != "i/lf" && $1 != "i/-text" { print; count++ } END { exit (count > 0) }') || {
  printf '%s\n' "$violations"
  echo "tracked text files must use LF line endings" >&2
  exit 1
}

echo "line endings: every tracked text file is LF"
