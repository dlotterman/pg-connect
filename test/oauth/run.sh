#!/bin/bash
# The pg_connect_oauth validator against the real helper (oauth-serve), the fake issuer and a libpq
# client with the bearer-token hook, in one rootless-Podman container per PostgreSQL major.
#   prerequisites: helper/scripts/build.sh (helper/bin/{pg-connect-helper,oauthfake})
#   usage: test/oauth/run.sh [-o OUTDIR] [MAJOR...]     default majors: 18 19 (one at a time)
# Containers are named pgc-oauth-pg<N> and removed with their volumes; the image
# localhost/pgc-sup-pg<N>:oauth is built on demand from test/supervisor/Containerfile.
set -u
repo=$(cd "$(dirname "$0")/../.." && pwd)
out=${TMPDIR:-/tmp}/pgc-oauth-out
if [ "${1:-}" = "-o" ]; then out=$2; shift 2; fi
majors=${*:-18 19}
rc=0
for n in $majors; do
  name=pgc-oauth-pg$n; img=localhost/pgc-sup-pg$n:oauth; dir=$out/pg$n
  rm -rf "$dir"; mkdir -p "$dir"
  avail=$(df --output=avail -BG /var/tmp | tail -1 | tr -dc 0-9)
  [ "$avail" -ge 8 ] || { echo "only ${avail} GB free on /var/tmp; need 8"; exit 1; }
  podman image exists "$img" || podman build -q --build-arg PGMAJOR="$n" -t "$img" -f "$repo/test/supervisor/Containerfile" "$repo/test/supervisor" >"$dir/image-build.log" 2>&1
  podman rm -f -v "$name" >/dev/null 2>&1 || true
  podman run -d --name "$name" --network=none -v "$repo:/repo:ro" -v "$repo/helper/bin:/bin-h:ro" -v "$dir:/work:rw" "$img" \
    python3 /repo/test/supervisor/reaper.py >/dev/null
  podman exec "$name" bash /repo/test/oauth/in_container.sh "$n" >"$dir/run.log" 2>&1 || rc=1
  podman rm -f -v "$name" >/dev/null 2>&1 || true
  echo "PG$n: $(grep '^RESULT' "$dir/run.log" || echo 'no RESULT line') (log: $dir/run.log)"
done
exit $rc
