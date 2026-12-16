#!/bin/sh
# Write the license texts of everything linked into a Go binary: the Go standard
# library and runtime, then each module the binary's build information lists.
#   third-party-licenses.sh BINARY OUTPUT
# Run inside the Go container (helper/scripts/gocmd.sh), from the helper module,
# with the module cache filled. Fails if a module has no license file.
set -eu
bin=$1 out=$2
tmp=$out.tmp
{
  echo "Third-party software in pg-connect-helper"
  echo
  echo "pg-connect itself is under the Unlicense (LICENSE). The helper binary also"
  echo "contains the components below, each under its own license, reproduced here."
  echo "Generated from the binary's build information (go version -m)."
  echo
  echo "==== Go standard library and runtime, $(go env GOVERSION)"
  echo
  cat "$(go env GOROOT)/LICENSE"
} > "$tmp"
go version -m "$bin" | awk '$1 == "dep" { print $2, $3 }' > "$tmp.deps"
[ -s "$tmp.deps" ] || { echo "third-party-licenses: no modules listed in $bin" >&2; exit 1; }
while read -r mod ver; do
  dir=$(go list -m -f '{{.Dir}}' "$mod")
  files=$(find "$dir" -maxdepth 1 -type f \( -iname 'LICEN[CS]E*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) | sort)
  [ -n "$files" ] || { echo "third-party-licenses: no license file in $mod $ver" >&2; exit 1; }
  for f in $files; do
    printf '\n==== %s %s (%s)\n\n' "$mod" "$ver" "$(basename "$f")"
    cat "$f"
  done >> "$tmp"
done < "$tmp.deps"
rm -f "$tmp.deps"
mv "$tmp" "$out"
