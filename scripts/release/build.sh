#!/bin/bash
# Build release tarballs: one per PostgreSQL major, Linux amd64.
#   scripts/release/build.sh [MAJOR...]        default: 15 16 17 18 19
# Output: release-output/<version>/pg-connect-<version>-pg<N>-linux-amd64.tar.gz and SHA256SUMS.
# Each tarball holds bin/pg-connect-helper (static Go binary, the same in every tarball),
# lib/ (pg_connect.so, and pg_connect_oauth.so on 18+), extension/ (control + SQL),
# LICENSE, THIRD_PARTY_LICENSES (the license texts of the Go modules and Go runtime
# linked into the helper), INSTALL and MANIFEST (versions, commit, toolchains, file hashes).
# The extension is built in localhost/pgc-sup-pg<N> (official postgres:N image + PGDG
# server headers, Debian; built from test/supervisor/Containerfile if missing). INSTALL
# states the oldest glibc that has every symbol the modules use. Needs Podman and network for Go modules once.
# Rootless Podman: files written in the container belong to the invoking user.
# Set ALLOW_DIRTY=1 to build from a tree with uncommitted changes (the manifest says so).
set -euo pipefail
repo=$(cd "$(dirname "$0")/../.." && pwd)
cd "$repo"
majors=${*:-15 16 17 18 19}
version=$(sed -n "s/^default_version = '\(.*\)'$/\1/p" pg_connect.control)
python3 test/ci/check_versions.py >/dev/null
commit=$(git rev-parse HEAD)
dirty=no
changes=$(git status --porcelain --untracked-files=normal)
if [ -n "$changes" ]; then
  dirty=yes
  [ "${ALLOW_DIRTY:-0}" = 1 ] || { echo "build.sh: the tree has uncommitted changes (ALLOW_DIRTY=1 to build anyway)" >&2; exit 1; }
fi
out=release-output/$version; rm -rf "$out"; mkdir -p "$out/work"
echo "== pg-connect $version from $commit (dirty=$dirty), majors: $majors"

echo "== helper (static, CGO off, -trimpath, no VCS stamp)"
OFFLINE=0 helper/scripts/gocmd.sh go mod download
OFFLINE=1 helper/scripts/gocmd.sh sh -c 'CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags=-buildid= -o bin/pg-connect-helper-release ./cmd/pg-connect-helper && go version > bin/go-version'
helper_bin=helper/bin/pg-connect-helper-release
OFFLINE=1 helper/scripts/gocmd.sh sh scripts/third-party-licenses.sh bin/pg-connect-helper-release bin/THIRD_PARTY_LICENSES
[ "$("$helper_bin" --version)" = "pg-connect-helper $version" ] || { echo "build.sh: helper reports $("$helper_bin" --version)" >&2; exit 1; }

for n in $majors; do
  img=localhost/pgc-sup-pg$n; [ "$n" -ge 18 ] && img=$img:oauth
  podman image exists "$img" || podman build -q --build-arg PGMAJOR="$n" -t "$img" -f test/supervisor/Containerfile test/supervisor >/dev/null
  name=pg-connect-$version-pg$n-linux-amd64; stage=$out/work/$name
  mkdir -p "$stage"
  echo "== PostgreSQL $n extension ($img)"
  podman run --rm --network=none -e PG_MAJOR="$n" -v "$repo:/repo:ro" -v "$repo/$stage:/stage" "$img" sh -ec '
    cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /tmp/ && cd /tmp
    # Use the same control file, SQL scripts and modules as a source install.
    make -s HELPER_BUILD=no with_llvm=no DESTDIR=/tmp/installed install >/dev/null
    cp -r "/tmp/installed$(pg_config --sharedir)/extension" /stage/extension
    libdir="/tmp/installed$(pg_config --pkglibdir)"
    mkdir -p /stage/lib
    cp "$libdir/pg_connect.so" /stage/lib/
    if [ "$PG_MAJOR" -ge 18 ]; then
      cp "$libdir/pg_connect_oauth.so" /stage/lib/
    fi
    objdump -T /stage/lib/*.so | grep -o "GLIBC_[0-9.]*" | sort -uV | tail -1 | cut -d_ -f2 > /stage/.glibc
    test -s /stage/.glibc
    pg_config --version > /stage/.pgversion; ldd --version | head -1 > /stage/.libc; gcc --version | head -1 > /stage/.cc'
  # docs/releases.md promises this glibc; a newer symbol (strlcpy, __isoc23_strtoul) breaks Debian 12.
  glibc=$(cat "$stage/.glibc"); max_glibc=2.33
  [ "$(printf '%s\n' "$glibc" "$max_glibc" | sort -V | tail -1)" = "$max_glibc" ] ||
    { echo "build.sh: the PostgreSQL $n modules need glibc $glibc, newer than $max_glibc" >&2; exit 1; }
  mkdir -p "$stage/bin"; install -m 0755 "$helper_bin" "$stage/bin/pg-connect-helper"
  cp LICENSE "$stage/"; cp helper/bin/THIRD_PARTY_LICENSES "$stage/"
  cat > "$stage/INSTALL" <<INS
pg-connect $version for PostgreSQL $n, Linux amd64.

Copy the files into the directories your PostgreSQL reports, as root:

  PG_CONFIG=/usr/lib/postgresql/$n/bin/pg_config   # adjust for your system
  install -m 0755 bin/pg-connect-helper "\$(\$PG_CONFIG --bindir)/"
  install -m 0755 lib/*.so "\$(\$PG_CONFIG --pkglibdir)/"
  install -m 0644 extension/* "\$(\$PG_CONFIG --sharedir)/extension/"

Without pg_config, the Debian/Ubuntu (PGDG) paths are /usr/lib/postgresql/$n/bin,
/usr/lib/postgresql/$n/lib and /usr/share/postgresql/$n/extension.
Then follow docs/install.md and docs/first-connection.md in the source repository.
The modules need glibc $(cat "$stage/.glibc") or later.
INS
  {
    echo "pg-connect $version"
    echo "commit $commit (dirty=$dirty)"
    echo "postgresql $(cat "$stage/.pgversion")"
    echo "libc $(cat "$stage/.libc")"
    echo "cc $(cat "$stage/.cc")"
    echo "go $(cat helper/bin/go-version)"
    echo "image $img $(podman image inspect --format '{{.Id}}' "$img")"
    echo "files (sha256):"
    (cd "$stage" && find bin lib extension LICENSE THIRD_PARTY_LICENSES INSTALL -type f | sort | xargs sha256sum)
  } > "$stage/MANIFEST"
  rm -f "$stage/.pgversion" "$stage/.libc" "$stage/.glibc" "$stage/.cc"
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@$(git log -1 --format=%ct)" \
      -C "$out/work" -czf "$out/$name.tar.gz" "$name"
done
rm -rf "$out/work" "$helper_bin" helper/bin/THIRD_PARTY_LICENSES
(cd "$out" && sha256sum *.tar.gz > SHA256SUMS && cat SHA256SUMS)
