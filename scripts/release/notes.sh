#!/bin/bash
# Print a version's section of CHANGELOG.md as release notes, with repository links
# made absolute. Fails if the section is missing or empty.
#   scripts/release/notes.sh [VERSION]        default: the version in pg_connect.control
set -euo pipefail
cd "$(dirname "$0")/../.."
version=${1:-$(sed -n "s/^default_version = '\(.*\)'$/\1/p" pg_connect.control)}
url=https://github.com/dlotterman/pg-connect/blob/v$version
notes=$(awk -v h="## [$version]" '
  /^## / { on = (index($0, h) == 1); next }
  on' CHANGELOG.md | sed -E "s#\]\(([^):]+)\)#](${url}/\1)#g")
if [ -z "${notes//[[:space:]]/}" ]; then
  echo "notes.sh: CHANGELOG.md has no entries under [$version]" >&2
  exit 1
fi
printf '%s\n' "$notes"
