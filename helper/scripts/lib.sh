#!/bin/bash
# Shared helpers for integration.sh. Sourced, not run.
# Everything runs in rootless Podman. Postgres, the harness (patched
# masquetest provider + peer netstack) and the helper (under the status-fd
# supervisor stand-in) share one network namespace (--network container:...),
# so loopback sources like 127.0.1.17 and the bridge ports on 127.0.0.1 work.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
W="$ROOT/work"; mkdir -p "$W"
PG=pgc-helper-pg HARNESS=pgc-helper-harness SUP=pgc-helper-sup
PGIMG=docker.io/library/postgres:18
GOIMG=docker.io/library/golang:1.27-bookworm   # runtime base only; binaries are static
export PGPASSWORD=pgc-test
FAILS=0

log() { echo "[$(date +%T)] $*" >&2; }
section() { echo; echo "=== $* ==="; }
check() { # description, command...  (PASS if the command succeeds)
  local what=$1; shift
  if "$@"; then echo "PASS  $what"; else echo "FAIL  $what"; FAILS=$((FAILS+1)); fi
}

pg_up() {
  down
  podman run -d --name $PG -e POSTGRES_PASSWORD=$PGPASSWORD $PGIMG >/dev/null
  for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done
  sleep 1
  # CA + db.test leaf (CA-issued, SAN db.test), server TLS on, our pg_hba.
  podman exec -u root $PG bash -ec '
    d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 3 \
      -subj "/CN=pgc test CA" -keyout ca.key -out ca.crt 2>/dev/null
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" \
      -keyout server.key -out server.csr 2>/dev/null
    printf "subjectAltName=DNS:db.test\nkeyUsage=digitalSignature\nextendedKeyUsage=serverAuth\n" > ext.cnf
    openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 3 -extfile ext.cnf -out server.crt 2>/dev/null
    chown postgres:postgres *; chmod 600 server.key; chmod 644 ca.crt
  '
  pg_hba
  podman exec $PG psql -X -q -U postgres -c "alter system set ssl=on" \
    -c "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'" \
    -c "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'" \
    -c "alter system set log_connections=on" -c "alter system set log_disconnections=on" \
    -c "alter system set max_connections=100" \
    -c "alter system set client_connection_check_interval='500ms'" \
    -c "alter user postgres password '$PGPASSWORD'" >/dev/null
  podman restart $PG >/dev/null   # max_connections needs a restart
  for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done
  sleep 1
}

# 127.0.1.17 (peer A) and 127.0.1.20 (peer D) may log in with TLS + SCRAM;
# 127.0.1.18 (peer B) is rejected explicitly; everything else is rejected.
pg_hba() {
  podman exec -u postgres $PG bash -ec 'cat > $PGDATA/pg_hba.conf <<HBA
# TYPE      DATABASE USER ADDRESS         METHOD
local       all      all                  trust
hostssl     all      all  127.0.1.17/32   scram-sha-256
host        all      all  127.0.1.17/32   reject
hostssl     all      all  127.0.1.20/32   scram-sha-256
host        all      all  127.0.1.20/32   reject
host        all      all  127.0.0.0/8     reject
host        all      all  0.0.0.0/0       reject
HBA'
}

policy_default() {
  cat > "$W/policy.txt" <<POLICY
# peer prefix        loopback source for the backend dial
fd20:0:ff:a::/64     127.0.1.17    # peer A: pg_hba allows
fd20:0:ff:b::/64     127.0.1.18    # peer B: pg_hba rejects
fd20:0:ff:d::/64     127.0.1.20    # peer D: pg_hba allows
# peer C fd20:0:ff:c::/64 is deliberately absent
POLICY
  chmod 644 "$W/policy.txt"
}

BRIDGES='6432=fd20:0:ff:a::1,6433=fd20:0:ff:b::1,6434=fd20:0:ff:c::1,6435=fd20:0:ff:d::1'
HBIN=${HBIN:-pg-connect-helper}
HARNESS_BIN=${HARNESS_BIN:-pgc-harness}

harness_start() { # extra harness args...
  podman rm -f $HARNESS >/dev/null 2>&1 || true
  rm -f "$W/info"
  podman run -d --name $HARNESS --network container:$PG -v "$ROOT/bin:/bin-h:ro" -v "$W:/work" \
    $GOIMG /bin-h/$HARNESS_BIN --ca-out /work/provider-ca.pem --grant-out /work/grant.json \
    --info-out /work/info --bridge "$BRIDGES" "$@" >/dev/null
  for i in $(seq 100); do [ -s "$W/info" ] && break; sleep 0.1; done
  [ -s "$W/info" ] || { podman logs $HARNESS >&2; return 1; }
  AUTH=$(sed -n 's/^authority=//p' "$W/info"); VPC=$(sed -n 's/^vpc=//p' "$W/info")
  chmod 600 "$W/grant.json"
}

SUPLOG="$W/helper-all.log"   # every helper run's stderr + SUP lines, for the token-leak check
sup_stop() {
  if podman container exists $SUP; then podman logs $SUP >> "$SUPLOG" 2>&1 || true; podman rm -f $SUP >/dev/null 2>&1 || true; fi
}

# Starts the helper under the status-fd supervisor stand-in; extra args are
# appended to the helper's flags. The helper is exec'd by blockhup, so it starts
# with SIGHUP blocked like under the real supervisor. (credential flags must be among them).
sup_start() {
  sup_stop
  podman run -d --name $SUP --network container:$PG -v "$ROOT/bin:/bin-h:ro" -v "$W:/work" \
    $GOIMG /bin-h/$HARNESS_BIN sup -- /bin-h/blockhup /bin-h/$HBIN pgc-supervised-v1 \
    --authority "$AUTH" --vpc "$VPC" --ca-file /work/provider-ca.pem --policy /work/policy.txt \
    --status-fd 3 "$@" >/dev/null
}
sup_wait() { # pattern [seconds]  wait for a line in the supervisor/helper log
  local n=$(( ${2:-20} * 5 ))
  for i in $(seq $n); do podman logs $SUP 2>&1 | grep -q -- "$1" && return 0; sleep 0.2; done
  return 1
}
sup_ready() { sup_wait '^SUP R' 30 || { podman logs $SUP >&2; return 1; }; }
suplog() { podman logs $SUP 2>&1; }
lastpkt() { suplog | grep '^SUP PKT' | tail -1; }
field() { lastpkt | tr ' ' '\n' | sed -n "s/^$1=//p"; }   # value of a word in the latest packet
wait_field() { # name value [seconds]: wait until the latest packet has name=value
  local n=$(( ${3:-8} * 5 ))
  for i in $(seq $n); do [ "$(field $1)" = "$2" ] && return 0; sleep 0.2; done
  return 1
}
exit_code() { suplog | sed -n 's/^SUP EXIT code=//p' | tail -1; }
wait_exit() { sup_wait '^SUP EXIT' "${1:-20}"; }

ctl() { podman exec $HARNESS /bin-h/$HARNESS_BIN ctl "$@"; }
# psql through the tunnel on bridge port $1 (6432=peer A, 6433=B, 6434=C, 6435=D)
tpsql() { local port=$1; shift
  podman exec -e PGPASSWORD -e PGCONNECT_TIMEOUT=10 $PG psql -X -q -v ON_ERROR_STOP=1 \
    "host=db.test hostaddr=127.0.0.1 port=$port user=postgres dbname=postgres sslmode=verify-full sslrootcert=/var/lib/postgresql/certs/ca.crt channel_binding=require" "$@"
}
pg_direct() { podman exec -e PGPASSWORD $PG psql -X -q -U postgres "$@"; }
# How many TCP connections postgres has been offered from 127.0.1.x sources.
backend_conns() { podman logs $PG 2>&1 | grep -c 'connection received: host=127\.0\.1\.' || true; }
down() { local n; for n in $SUP $HARNESS $PG; do podman rm -f $n >/dev/null 2>&1 || true; done; }
kill_sleepers() { pg_direct -Atc "select pg_terminate_backend(pid) from pg_stat_activity where query like 'select pg_sleep%' and pid<>pg_backend_pid()" >/dev/null; }
eventually() { local n=$1; shift; for i in $(seq $((n*5))); do "$@" && return 0; sleep 0.2; done; return 1; }
n_sleepers() { # how many pg_sleep backends are alive for client address $1 (any if empty)
  pg_direct -Atc "select count(*) from pg_stat_activity where query like 'select pg_sleep(120)%' and pid<>pg_backend_pid() ${1:+and client_addr='$1'}"; }
