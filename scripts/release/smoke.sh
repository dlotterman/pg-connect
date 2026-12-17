#!/bin/bash
# Install each release tarball into a clean official postgres:N image (no compiler, no
# headers) and check that it works there:
#   modules load (ldd, shared_preload_libraries), CREATE EXTENSION, pg_connect_version()
#   equals the package version, pg_connect_ready() is false, the helper runs, and the
#   supervisor launches the packaged helper (seen by its startup log line; there is no
#   network, so it cannot join a gVPC).
#   scripts/release/smoke.sh [release-output/<version>]
# DISTRO selects the image variant, for example DISTRO=bookworm for Debian 12.
set -euo pipefail
# Searches of "podman logs" avoid grep -q: with pipefail, a broken pipe would hide a match.
repo=$(cd "$(dirname "$0")/../.." && pwd)
version=$(sed -n "s/^default_version = '\(.*\)'$/\1/p" "$repo/pg_connect.control")
dir=${1:-$repo/release-output/$version}
(cd "$dir" && sha256sum -c --quiet SHA256SUMS)
fails=0
for t in "$dir"/pg-connect-"$version"-pg*-linux-amd64.tar.gz; do
  n=$(basename "$t" | sed -E 's/.*-pg([0-9]+)-linux.*/\1/')
  c=pgc-release-smoke-pg$n
  podman rm -f -v "$c" >/dev/null 2>&1 || true
  podman run -d --name "$c" --network=none -e POSTGRES_PASSWORD=smoke -v "$t:/pkg.tar.gz:ro" "docker.io/library/postgres:$n${DISTRO:+-$DISTRO}" >/dev/null
  if podman exec -e N="$n" -e V="$version" "$c" bash -ec '
    for i in $(seq 120); do pg_isready -q -h 127.0.0.1 -U postgres && break; sleep 0.5; done; pg_isready -h 127.0.0.1 -U postgres
    cd /tmp && tar -xzf /pkg.tar.gz && cd pg-connect-*
    grep -q "^==== gvisor.dev/gvisor " THIRD_PARTY_LICENSES || { echo "smoke: THIRD_PARTY_LICENSES missing or incomplete" >&2; exit 1; }
    install -m 0755 bin/pg-connect-helper /usr/lib/postgresql/$N/bin/
    install -m 0755 lib/*.so /usr/lib/postgresql/$N/lib/
    install -m 0644 extension/* /usr/share/postgresql/$N/extension/
    dependencies=$(ldd /usr/lib/postgresql/$N/lib/pg_connect*.so)
    if grep -F "not found" <<<"$dependencies" >&2; then
      echo "smoke: missing shared library for PostgreSQL $N" >&2
      exit 1
    fi
    hv=$(/usr/lib/postgresql/$N/bin/pg-connect-helper --version); [ "$hv" = "pg-connect-helper $V" ] || { echo "smoke: helper --version [$hv]" >&2; exit 1; }
    install -d -o postgres -m 0700 /var/lib/postgresql/pgc
    head -c 32 /dev/urandom | od -An -tx1 | tr -d " \n" > /var/lib/postgresql/pgc/key
    echo "fd20::/48 127.0.1.17" > /var/lib/postgresql/pgc/policy
    chown postgres /var/lib/postgresql/pgc/*; chmod 600 /var/lib/postgresql/pgc/key
    # Written to postgresql.conf, as the docs do: ALTER SYSTEM on 15/16 rejects a
    # pg_connect.* setting before the library is loaded.
    cat >> "$PGDATA/postgresql.conf" <<CONF
shared_preload_libraries = '"'"'pg_connect'"'"'
pg_connect.enabled = on
pg_connect.helper_path = '"'"'/usr/lib/postgresql/$N/bin/pg-connect-helper'"'"'
pg_connect.authority = '"'"'gw.example.invalid'"'"'
pg_connect.vpc = '"'"'ns/vpc'"'"'
pg_connect.key_file = '"'"'/var/lib/postgresql/pgc/key'"'"'
pg_connect.policy_file = '"'"'/var/lib/postgresql/pgc/policy'"'"'
CONF
    if [ "$N" -ge 18 ]; then echo "oauth_validator_libraries = '"'"'pg_connect_oauth'"'"'" >> "$PGDATA/postgresql.conf"; fi
  ' && podman restart -t 10 "$c" >/dev/null && podman exec -e N="$n" -e V="$version" "$c" bash -ec '
    for i in $(seq 120); do pg_isready -q -h 127.0.0.1 -U postgres && break; sleep 0.5; done; pg_isready -h 127.0.0.1 -U postgres
    p() { psql -X -qAt -U postgres -c "$1"; }
    want() { got=$(p "$1"); [ "$got" = "$2" ] || { echo "smoke: $1 returned [$got], want [$2]" >&2; exit 1; }; }
    p "create extension pg_connect"
    want "select pg_connect_version()" "$V"
    want "select extversion from pg_extension where extname = '"'"'pg_connect'"'"'" "$V"
    want "select pg_connect_ready()" f
    want "show shared_preload_libraries" pg_connect
  ' && for i in $(seq 40); do podman logs "$c" 2>&1 | grep "pg-connect-helper starting\" version=$version" >/dev/null && break; sleep 0.5; done \
    && podman logs "$c" 2>&1 | grep "pg-connect-helper starting\" version=$version" >/dev/null; then
    echo "PASS  PostgreSQL $n${DISTRO:+ on $DISTRO}: $(basename "$t")"
  else
    echo "FAIL  PostgreSQL $n${DISTRO:+ on $DISTRO}: $(basename "$t")"; podman logs "$c" 2>&1 | tail -15; fails=$((fails+1))
  fi
  podman rm -f -v -t 0 "$c" >/dev/null
done
exit $((fails > 0))
