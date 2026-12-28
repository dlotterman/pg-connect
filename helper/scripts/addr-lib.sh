#!/bin/bash
# Shared helpers for the addr-*.sh scenarios (address change mid-session, session replacement). Sourced.
# All containers are prefixed pgc-addr-. Binaries come from helper/work/addr/bin (scripts/addr-build.sh).
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
A="$ROOT/work/addr"; BIN="$A/bin"
R="${ADDR_RUN:-$A/run}"; mkdir -p "$R"
CLI=pgc-addr-cli PG=pgc-addr-pg HARNESS=pgc-addr-harness SUP=pgc-addr-sup SUP2=pgc-addr-sup2
PGIMG=docker.io/library/postgres:18
GOIMG=docker.io/library/golang:1.27-bookworm   # runtime base only; binaries are static
export PGPASSWORD=pgc-test

# One build (connect-go main). BUILD only labels the output files.
setbuild() {
  BUILD=${1:-main}
  HBIN=pg-connect-helper; HARNESS_BIN=pgc-addr-harness
  [ -n "${HBIN_OVERRIDE:-}" ] && HBIN=$HBIN_OVERRIDE
}
setbuild "${BUILD:-main}"

now() { date +%s.%N; }
rel() { awk -v a="$1" -v b="$2" 'BEGIN{printf "%+.2f", a-b}'; }   # seconds of a relative to b
log() { echo "[$(date +%T.%N | cut -c1-12)] $*" >&2; }
ev() { echo "$(now) $*" >> "$R/events.log"; }

down() { local n; for n in pgc-addr-cli pgc-addr-sup2 pgc-addr-sup pgc-addr-harness pgc-addr-pg pgc-addr-pg2 pgc-addr-harness2; do podman rm -f -v -t 0 $n >/dev/null 2>&1 || true; done; }

pg_up() { # [client_connection_check_interval]; Postgres 18 with TLS+SCRAM, hba allows 127.0.1.17 only
  podman run -d --name $PG -e POSTGRES_PASSWORD=$PGPASSWORD $PGIMG >/dev/null
  for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done; sleep 1
  podman exec -u root $PG bash -ec '
    d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 3 -subj "/CN=pgc test CA" -keyout ca.key -out ca.crt 2>/dev/null
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
    printf "subjectAltName=DNS:db.test\nkeyUsage=digitalSignature\nextendedKeyUsage=serverAuth\n" > ext.cnf
    openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 3 -extfile ext.cnf -out server.crt 2>/dev/null
    chown postgres:postgres *; chmod 600 server.key; chmod 644 ca.crt'
  podman exec -u postgres $PG bash -ec 'cat > $PGDATA/pg_hba.conf <<HBA
local       all      all                  trust
hostssl     all      all  127.0.1.17/32   scram-sha-256
host        all      all  127.0.0.0/8     reject
host        all      all  0.0.0.0/0       reject
HBA'
  podman exec $PG psql -X -q -U postgres -c "alter system set ssl=on" \
    -c "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'" \
    -c "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'" \
    -c "alter system set log_connections=on" -c "alter system set log_disconnections=on" \
    -c "alter system set max_connections=100" -c "alter user postgres password '$PGPASSWORD'" >/dev/null
  podman restart $PG >/dev/null
  for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done; sleep 1
}

policy() { cat > "$R/policy.txt" <<'P'
fd20:0:ff:a::/64     127.0.1.17
P
  chmod 644 "$R/policy.txt"; }

harness_start() { # extra harness args (e.g. --prefix)
  podman rm -f -v $HARNESS >/dev/null 2>&1 || true; rm -f "$R/info"
  podman run -d --name $HARNESS --network container:$PG -v "$BIN:/bin-h:ro" -v "$R:/work" $GOIMG \
    /bin-h/$HARNESS_BIN --ca-out /work/provider-ca.pem --grant-out /work/grant.json --info-out /work/info \
    --bridge 6432=fd20:0:ff:a::1 "$@" >/dev/null
  for i in $(seq 100); do [ -s "$R/info" ] && break; sleep 0.1; done
  [ -s "$R/info" ] || { podman logs $HARNESS >&2; return 1; }
  AUTH=$(sed -n 's/^authority=//p' "$R/info"); ENDP=$(sed -n 's/^endpoint=//p' "$R/info"); VPC=$(sed -n 's/^vpc=//p' "$R/info"); HADDR=$(sed -n 's/^helper_addr=//p' "$R/info")
  chmod 600 "$R/grant.json"
}
ctl() { podman exec $HARNESS /bin-h/$HARNESS_BIN ctl "$@"; }

# Standalone helper under the status-fd supervisor stand-in (pgc-harness sup: decodes + validates every datagram).
# $1 = container name; the rest = extra helper flags. The stand-in sends them over fd 4.
HF=(--grant-file /work/grant.json --max-connections 32 --max-connections-per-peer 16 --max-pending 8 --setup-timeout-ms 5000 --keepalive-ms 5000 --drain-timeout-ms 3000)
sup_start() {
  local name=$1; shift
  podman rm -f -v $name >/dev/null 2>&1 || true
  podman run -d --name $name --network container:$PG -v "$BIN:/bin-h:ro" -v "$R:/work" $GOIMG \
    /bin-h/pgc-harness sup -- /bin-h/$HBIN pgc-supervised-v2 \
    --authority "$AUTH" --endpoint "$ENDP" --vpc "$VPC" --ca-file /work/provider-ca.pem --policy /work/policy.txt "${HF[@]}" "$@" >/dev/null
}
suplog() { podman logs -t ${1:-$SUP} 2>&1; }        # every line prefixed with an RFC3339 timestamp
wait_log() { local c=$1 pat=$2 n=$(( ${3:-20} * 5 )); for i in $(seq $n); do podman logs $c 2>&1 | grep -q -- "$pat" && return 0; sleep 0.2; done; return 1; }

# psql through the tunnel. $1 = bridge port, $2 = extra conninfo, rest = psql args
conn() { echo "host=db.test hostaddr=127.0.0.1 port=${1:-6432} user=postgres dbname=postgres sslmode=verify-full sslrootcert=/var/lib/postgresql/certs/ca.crt channel_binding=require connect_timeout=10 ${2:-}"; }
tpsql() { local port=$1 extra=$2; shift 2; podman exec -e PGPASSWORD $PG psql -X -q -v ON_ERROR_STOP=1 "$(conn $port "$extra")" "$@"; }
pg_direct() { podman exec -e PGPASSWORD $PG psql -X -q -U postgres "$@"; }

# Poll pg_stat_activity for backends from the tunnel (client_addr 127.0.1.17) every 0.5 s -> $R/backends.log
poll_start() {
  ( while :; do
      n=$(podman exec $PG psql -X -At -U postgres -c "select count(*)||' '||coalesce(string_agg(pid||':'||coalesce(state,'?')||':'||coalesce(wait_event,'-')||':'||left(regexp_replace(query,'\s+',' ','g'),24), ' | '),'') from pg_stat_activity where client_addr='127.0.1.17' and backend_type='client backend'" 2>/dev/null)
      echo "$(now) $n"; sleep 0.5
    done ) > "$R/backends.log" 2>&1 &
  POLLPID=$!
}
poll_stop() { kill $POLLPID 2>/dev/null; wait $POLLPID 2>/dev/null; true; }

# Status words per second from the stand-in's log, for a window. Columns: wall clock, seq, state, bound(w10), addr(w11,12), open, accepted, closed_addr(w23), reconnects, dropped(w9), pkts_in/out
pktview() { # container
  podman logs -t ${1:-$SUP} 2>&1 | awk '/SUP PKT/ { t=$1; sub(/\.[0-9]+(\+|-|Z).*/,"",t); sub(/^[0-9-]+T/,"",t); split(t,_,":");
      out=t; for(i=3;i<=NF;i++){ split($i,kv,"="); v[kv[1]]=kv[2] }
      printf "%s seq=%s state=%s/%s bound=%s addr=%s open=%s accepted=%s closed_addr=%s reconnects=%s dropped=%s in=%s out=%s\n", t, v["seq"], v["state"], v["transport"], v["bound"], v["addr"], v["open"], v["accepted"], v["closed_addr"], v["reconnects"], v["dropped"], v["pkts_in"], v["pkts_out"] }'
}

# Client container: psql runs here, NOT via `podman exec` in the PostgreSQL container. A psql killed by `timeout -s KILL`
# inside the postgres container is reparented to PID 1 = the postmaster, which logs "untracked child process was terminated
# by signal 9" and crash-restarts the whole server (found while running the e2e variant). Shares the network namespace.
cli_up() { # $1 = postgres container whose certs to copy
  podman rm -f -v -t 0 $CLI >/dev/null 2>&1 || true
  podman run -d --name $CLI --network container:$HARNESS_NETNS_OWNER $PGIMG sleep infinity >/dev/null
  podman exec -u root $CLI mkdir -p /var/lib/postgresql/certs
  podman cp $1:/var/lib/postgresql/certs/ca.crt $R/pg-ca.crt && podman cp $R/pg-ca.crt $CLI:/var/lib/postgresql/certs/ca.crt
}
