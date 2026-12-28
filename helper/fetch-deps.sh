#!/bin/bash
# Test builds only. Reproduces third_party/connect-go: connect-go at the commit
# go.mod pins, with the test-only masquetest patch applied (it adds
# Options.CheckToken and Provider.CAPEM for the integration harness). go.harness.mod points at it; the production build uses the public
# module and never needs this. Fetches a public GitHub tarball with
# $PUBLIC_FETCH if set, else curl. third_party/ is gitignored.
set -euo pipefail
cd "$(dirname "$0")"
MAIN_SHA=5621ad6534059a99aa06ebea441f54edab73e760   # datum-cloud/connect-go main; must match go.mod
grep -q "connect-go v0.0.0-[0-9]*-${MAIN_SHA:0:12}\$" go.mod || { echo "fetch-deps.sh: MAIN_SHA does not match go.mod" >&2; exit 1; }
mkdir -p third_party/dl
fetch() { # name sha
  local name=$1 sha=$2
  if [ -f third_party/$name/.pinned-sha ] && [ "$(cat third_party/$name/.pinned-sha)" = "$sha" ]; then
    echo "$name already at $sha"; return
  fi
  local url="https://codeload.github.com/datum-cloud/connect-go/tar.gz/$sha"
  if [ -n "${PUBLIC_FETCH:-}" ]; then "$PUBLIC_FETCH" "$url" -o third_party/dl/$name.tgz
  else curl -fsSL --proto '=https' "$url" -o third_party/dl/$name.tgz; fi
  rm -rf third_party/$name third_party/dl/x-$name; mkdir third_party/dl/x-$name
  tar -xzf third_party/dl/$name.tgz -C third_party/dl/x-$name --strip-components=1
  mv third_party/dl/x-$name third_party/$name
  # third_party/ sits inside this repository, where git apply would read the
  # patch's paths from the repository's top and skip them; stop the search here.
  ( cd third_party/$name && GIT_CEILING_DIRECTORIES="$PWD/.." git apply -p1 --whitespace=nowarn ../../patches/masquetest-test-hooks-$name.patch )
  grep -q 'CheckToken func' third_party/$name/masque/masquetest/provider.go || { echo "fetch-deps.sh: the masquetest patch did not apply" >&2; exit 1; }
  echo "$sha" > third_party/$name/.pinned-sha
}
fetch connect-go "$MAIN_SHA"
rm -rf third_party/dl
echo done
