#!/bin/bash
# Build the Containerfile and follow docs/container.md with the result:
#   start the plain image, load a certificate and settings from a volume, restart, set
#   up the tunnel with SQL, and check that PostgreSQL launches the packaged helper.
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
# The status passes through reading and starting; wait for the expected one.
status_is() { for _ in $(seq 40); do [ "$(sql "select mode, state from pg_connect_status()" 2>/dev/null)" = "$1" ] && return 0; sleep 0.5; done; return 1; }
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

  # The files a user prepares: no device key, no policy.
  config=$tmp/$n; mkdir "$config"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=db1.datum.internal" \
    -keyout "$config/server.key" -out "$config/server.crt" 2>/dev/null
  cat > "$config/server.conf" <<CONF
shared_preload_libraries = 'pg_connect'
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
  check "the worker waits for a SQL setup" '[ "$(sql "select mode, state from pg_connect_status()")" = "sql|not_configured" ]'
  check "pg_connect_public_key() creates the key with the packaged helper" \
    '[[ "$(sql "select pg_connect_public_key()")" =~ ^[0-9a-f]{64}$ ]]'
  # register prints this statement; there is no network, so the values are for tests.
  sql "select pg_connect_configure(authority => 'gw.example.invalid', vpc => 'ns/vpc')" >/dev/null
  check "the first prefix gets 127.0.1.17, as in pg_hba.conf" \
    '[ "$(sql "select pg_connect_allow('"'fd12:3456:789a::/48'"')")" = 127.0.1.17 ]'
  sql "select pg_connect_start()" >/dev/null
  check "PostgreSQL launches the packaged helper" 'logged "pg-connect-helper starting\" version=$version"'
  check "helper accepts the setup from SQL" 'logged "event=helper_entered"'
  check "status: sql, starting" 'status_is "sql|starting"'
  $podman restart "$name" >/dev/null
  check "the tunnel starts again after a restart" 'wait_up && status_is "sql|starting"'
  [ $fails = 0 ] || $podman logs "$name" 2>&1 | tail -20
  down
done
echo; [ $fails = 0 ] && echo "ALL CONTAINER CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
