#!/bin/bash
# Build the Containerfile and follow docs/container.md with the result:
#   start the plain image, load a device key, policy, certificate and settings from a
#   volume, restart, and check that PostgreSQL launches the packaged helper.
# There is no network at run time, so the helper cannot join a gVPC. To test the tunnel
# in the same image: IMG=localhost/pgc-container-pg18 test/e2e/run.sh
#   test/container/run.sh [MAJOR...]           default: 18
# PODMAN selects another command with the same interface (for example, docker).
set -euo pipefail
cd "$(dirname "$0")/../.."
podman=${PODMAN:-podman}
version=$(sed -n "s/^default_version = '\(.*\)'$/\1/p" pg_connect.control)
tmp=$(mktemp -d)
name=pgc-container-test
down() {
  $podman rm -f "$name" >/dev/null 2>&1 || true
  $podman volume rm "$name-data" "$name-config" >/dev/null 2>&1 || true
}
trap 'down; rm -rf "$tmp"' EXIT
fails=0
check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fails=$((fails+1)); fi; }
sql() { $podman exec "$name" psql -X -qAt -U postgres -c "$1"; }
# The entrypoint's temporary server does not listen on TCP, so this waits for the real one.
wait_up() { for _ in $(seq 120); do $podman exec "$name" pg_isready -q -h 127.0.0.1 && return 0; sleep 0.5; done; return 1; }
# grep reads to the end (no -q): with pipefail, a broken pipe in "podman logs" would hide a match.
logged() { for _ in $(seq 40); do $podman logs "$name" 2>&1 | grep -F "$1" >/dev/null && return 0; sleep 0.5; done; return 1; }

for n in "${@:-18}"; do
  img=localhost/pgc-container-pg$n
  echo "== PostgreSQL $n: build $img"
  $podman build -q --build-arg PG_MAJOR="$n" -f Containerfile -t "$img" . >/dev/null
  down

  check "image holds the helper, its licenses and CA certificates, and no compiler" \
    '$podman run --rm --network=none "$img" sh -ec "
       [ \"\$(pg-connect-helper --version)\" = \"pg-connect-helper $version\" ]
       grep -q \"^==== gvisor.dev/gvisor \" /usr/share/doc/pg-connect/THIRD_PARTY_LICENSES
       test -s /usr/share/doc/pg-connect/LICENSE
       test -s /etc/ssl/certs/ca-certificates.crt
       ! command -v gcc && ! command -v go"'

  # The files a user prepares. register writes the host path of the key, as here;
  # server.conf replaces it with the path in the container.
  config=$tmp/$n; mkdir "$config"
  head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$config/device.key"
  printf "%s\n" "pg_connect.key_file = '$config/device.key'" "pg_connect.authority = 'gw.example.invalid'" \
    "pg_connect.vpc = 'ns/vpc'" > "$config/pg-connect.conf"
  echo 'fd12:3456:789a::/48 127.0.1.17' > "$config/policy"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=db1.datum.internal" \
    -keyout "$config/server.key" -out "$config/server.crt" 2>/dev/null
  cat > "$config/server.conf" <<CONF
include 'pg-connect.conf'
shared_preload_libraries = 'pg_connect'
pg_connect.enabled = on
pg_connect.helper_path = '/usr/lib/postgresql/$n/bin/pg-connect-helper'
pg_connect.key_file = '/etc/pg-connect/device.key'
pg_connect.policy_file = '/etc/pg-connect/policy'
client_connection_check_interval = 1000
ssl = on
ssl_cert_file = '/etc/pg-connect/server.crt'
ssl_key_file = '/etc/pg-connect/server.key'
hba_file = '/etc/pg-connect/pg_hba.conf'
CONF
  cat > "$config/pg_hba.conf" <<'HBA'
local   all all                trust
hostssl all all 127.0.1.17/32  scram-sha-256
host    all all all            reject
HBA
  $podman run --rm --network=none -v "$name-config:/etc/pg-connect" -v "$config:/source:ro" "$img" \
    sh -c 'install -o postgres -g postgres -m 0600 /source/* /etc/pg-connect/'

  data=/var/lib/postgresql; [ "$n" -ge 18 ] || data=$data/data
  POSTGRES_PASSWORD=container-test $podman run -d --name "$name" --network=none -e POSTGRES_PASSWORD \
    -v "$name-data:$data" -v "$name-config:/etc/pg-connect" "$img" >/dev/null
  check "server starts" wait_up
  check "worker is off until it is configured" '[ -z "$(sql "show shared_preload_libraries")" ]'

  echo "include '/etc/pg-connect/server.conf'" | $podman exec -i "$name" sh -c 'cat >> "$PGDATA/postgresql.conf"'
  $podman restart "$name" >/dev/null
  check "server restarts with the settings" wait_up
  check "CREATE EXTENSION works" 'sql "create extension pg_connect"'
  check "module reports $version" '[ "$(sql "select pg_connect_version()")" = "$version" ]'
  check "pg_hba.conf has the three rules and no errors" \
    '[ "$(sql "select count(*), count(error) from pg_hba_file_rules")" = "3|0" ]'
  check "PostgreSQL launches the packaged helper" 'logged "pg-connect-helper starting\" version=$version"'
  check "helper accepts the key and policy" 'logged "event=helper_entered"'
  [ $fails = 0 ] || $podman logs "$name" 2>&1 | tail -20
  down
done
echo; [ $fails = 0 ] && echo "ALL CONTAINER CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
