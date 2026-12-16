#!/bin/bash
# Exercise the release guard in a disposable repository without running Podman.
set -euo pipefail
cd "$(dirname "$0")/../.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/repo"
version=$(sed -n "s/^default_version = '\(.*\)'$/\\1/p" pg_connect.control)
cp --parents CHANGELOG.md Makefile pg_connect.control src/pg_connect.c \
  helper/cmd/pg-connect-helper/version.go "sql/pg_connect--$version.sql" \
  scripts/release/build.sh test/ci/check_versions.py "$tmp/repo/"
cd "$tmp/repo"
git init -q --template=
git config status.showUntrackedFiles no
git add -f .
git -c user.name=Test -c user.email=test@example.invalid commit -qm fixture --no-gpg-sign

# A local Git preference must not hide an extra script from the build.
touch sql/pg_connect--scratch.sql
if ALLOW_DIRTY=0 scripts/release/build.sh 18 >"$tmp/log" 2>&1; then
  echo "release build accepted an untracked SQL file" >&2
  exit 1
fi
if ! grep -qF "tree has uncommitted changes" "$tmp/log"; then
  cat "$tmp/log" >&2
  exit 1
fi
echo "release build rejected an untracked SQL file"
