#!/bin/bash
# End to end, UNDER THE SUPERVISOR: session replacement by a second client with the SAME credential
# (a misconfigured HA pair sharing a key/grant). Two PostgreSQL 18 containers, each with the real pg_connect extension
# supervising the real helper, share the harness's network namespace (PG2 listens on 5433,
# its helper's pg_connect.backend_address is 127.0.0.1:5433). Contract draft 3: exit 4 parks the supervisor (no restart until pg_reload_conf(), SIGINT or a server restart).
#   prerequisites: helper/scripts/addr-build.sh, image localhost/pgc-sup-pg18
#   env: OBSERVE=240 (seconds to watch after PG2 starts), HELPER=pg-connect-helper, HARNESSBIN=pgc-addr-harness
# Output: helper/work/addr/out/e2e-replace.out
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
A="$ROOT/helper/work/addr"; BIN="$A/bin"; OUT="$A/out"; W="$A/run-e2e-replace"; mkdir -p "$OUT"; rm -rf "$W"; mkdir -p "$W"
SNAP="$A/snap-ext"; rm -rf "$SNAP"; mkdir -p "$SNAP"; cp -r "$ROOT/Makefile" "$ROOT/pg_connect.control" "$ROOT/src" "$ROOT/sql" "$SNAP/"
exec > >(tee "$OUT/e2e-replace.out") 2>&1
HELPER=${HELPER:-pg-connect-helper}; HARNESSBIN=${HARNESSBIN:-pgc-addr-harness}; OBSERVE=${OBSERVE:-240}
PG1=pgc-addr-e2e-pg PG2=pgc-addr-e2e-pg2 HARNESS=pgc-addr-e2e-harness IMG=localhost/pgc-sup-pg18 GOIMG=docker.io/library/golang:1.27-bookworm
export PGPASSWORD=e2e
down() { podman rm -f -v -t 0 pgc-addr-e2e-cli >/dev/null 2>&1 || true; podman rm -f -v -t 5 $PG1 $PG2 >/dev/null 2>&1 || true; podman rm -f -v -t 0 $HARNESS >/dev/null 2>&1 || true; }
CLI=pgc-addr-e2e-cli
trap down EXIT
now() { date +%s.%N; }
epoch() { date -d "$1" +%s.%N; }
sql1() { podman exec $PG1 psql -X -qAt -U postgres -c "$1"; }
sql2() { podman exec $PG2 psql -X -qAt -U postgres -c "$1"; }
conn() { echo "host=db.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/var/lib/postgresql/certs/ca.crt channel_binding=require connect_timeout=5"; }
ctl() { podman exec $HARNESS /bin-h/$HARNESSBIN ctl "$@"; }

down
echo "### e2e (supervised) session replacement, two supervised helpers, one credential; helper=$HELPER; $(date -u +%FT%TZ)"
sha256sum "$BIN/$HELPER" "$BIN/$HARNESSBIN" | sed 's/^\(.\{16\}\).*bin\//\1.. /'
podman run -d --name $HARNESS --network=none -v "$BIN:/bin-h:ro" -v "$W:/work" $GOIMG \
  /bin-h/$HARNESSBIN --ca-out /work/provider-ca.pem --grant-out /work/grant.json --info-out /work/info --bridge 6432=fd20:0:ff:a::1 >/dev/null
for i in $(seq 100); do [ -s "$W/info" ] && break; sleep 0.1; done
AUTH=$(sed -n 's/^authority=//p' "$W/info"); VPC=$(sed -n 's/^vpc=//p' "$W/info"); ENDP=$(sed -n 's/^endpoint=//p' "$W/info")
printf 'fd20:0:ff:a::/64 127.0.1.17\n' > "$W/policy"

setup_pg() { # name port backend
  local n=$1 port=$2
  podman run -d --name $n --network container:$HARNESS -e POSTGRES_PASSWORD=e2e -e PGPORT=$port -v "$SNAP:/repo:ro" -v "$BIN:/helper-bin:ro" $IMG postgres -c port=$port >/dev/null
  for i in $(seq 60); do podman exec $n pg_isready -q -p $port -U postgres 2>/dev/null && break; sleep 0.5; done; sleep 1
  podman exec -u root $n bash -ec '
    rm -rf /build && mkdir /build && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /build/
    cd /build && make -s -j1 PG_OAUTH=no with_llvm=no >/dev/null && make -s PG_OAUTH=no with_llvm=no install >/dev/null
    install -d -o root -m 0755 /usr/local/lib/pg-connect
    install -o root -m 0755 /helper-bin/'$HELPER' /usr/local/lib/pg-connect/pg-connect-helper
    d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=e2e CA" -keyout ca.key -out ca.crt 2>/dev/null
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
    printf "subjectAltName=DNS:db.test\nextendedKeyUsage=serverAuth\n" > ext.cnf
    openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out server.crt 2>/dev/null
    chown postgres:postgres *; chmod 600 server.key ca.key
    install -d -o postgres -m 0700 /var/lib/postgresql/pgc' || { echo "FAIL: extension build failed in $n"; exit 1; }
  for f in grant.json provider-ca.pem policy; do podman cp "$W/$f" $n:/var/lib/postgresql/pgc/$f; done
  podman exec -u root $n sh -c 'cd /var/lib/postgresql/pgc && chown postgres:postgres * && chmod 600 grant.json && chmod 644 provider-ca.pem policy'
  podman exec -u postgres $n bash -ec 'cat > $PGDATA/pg_hba.conf <<HBA
local   all all                trust
hostssl all all 127.0.1.17/32  scram-sha-256
host    all all 0.0.0.0/0      reject
HBA'
  local s="podman exec $n psql -X -qAt -U postgres -p $port -c"
  $s "alter system set shared_preload_libraries = 'pg_connect'" >/dev/null
  for kv in "enabled=on" "helper_path='/usr/local/lib/pg-connect/pg-connect-helper'" "authority='$AUTH'" "endpoint='$ENDP'" "vpc='$VPC'" \
    "ca_file='/var/lib/postgresql/pgc/provider-ca.pem'" "grant_file='/var/lib/postgresql/pgc/grant.json'" \
    "policy_file='/var/lib/postgresql/pgc/policy'" "drain_timeout_ms=3000" "keepalive_ms=5000" "backend_address='127.0.0.1:$port'"; do $s "alter system set pg_connect.$kv" >/dev/null; done
  $s "alter system set ssl=on" >/dev/null; $s "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'" >/dev/null
  $s "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'" >/dev/null; $s "alter system set password_encryption='scram-sha-256'" >/dev/null
  $s "alter system set client_connection_check_interval='500ms'" >/dev/null
  $s "alter system set log_line_prefix='%m [%p] '" >/dev/null
  $s "alter user postgres password 'e2e'" >/dev/null
  podman restart -t 20 $n >/dev/null
  for i in $(seq 60); do podman exec $n pg_isready -q -p $port -U postgres 2>/dev/null && break; sleep 0.5; done
  $s "create extension pg_connect" >/dev/null
}
setup_pg $PG1 5432 || exit 1
setup_pg $PG2 5433 || exit 1
# client container (a psql killed by `timeout` inside the postgres container is reparented to the postmaster, which then crash-restarts the server)
podman run -d --name $CLI --network container:$HARNESS docker.io/library/postgres:18 sleep infinity >/dev/null
podman exec -u root $CLI mkdir -p /var/lib/postgresql/certs
podman cp $PG1:/var/lib/postgresql/certs/ca.crt $W/pg-ca.crt && podman cp $W/pg-ca.crt $CLI:/var/lib/postgresql/certs/ca.crt
echo "== both PostgreSQL servers configured; stopping PG2 so that PG1's helper holds the session alone first"
podman stop -t 10 $PG2 >/dev/null
for i in $(seq 150); do [ "$(sql1 'select pg_connect_ready()' 2>/dev/null)" = t ] && break; sleep 0.2; done
sleep 3
echo "PG1: $(sql1 "select 'gen='||generation||' state='||state||' ready='||pg_connect_ready()||' addr='||address from pg_connect_stats()")"
echo "baseline through PG1's helper: $(podman exec -e PGPASSWORD $PG1 psql -X -qAt "$(conn)" -c "select 'port '||inet_server_port()")"
echo "provider: $(ctl requests)"

# --- workload during the observation: 1 query/s; a long idle query and a trickling COPY IN, each restarted when it dies
: > "$W/events.log"; : > "$W/probe.log"
T0=$(now)
( while :; do out=$(podman exec -e PGPASSWORD $CLI timeout 8 psql -X -qAt "$(conn)" -c "select 'ok port '||inet_server_port()" 2>&1 | head -1); echo "$(now) $out"; sleep 1; done ) > "$W/probe.log" 2>&1 &
PROBE=$!
ctl peer-opts ka=3:2:3 uto=0 >/dev/null
( while :; do podman exec -e PGPASSWORD $CLI timeout -s KILL 300 psql -X -qAt "$(conn)" -c "select 'port '||inet_server_port(), pg_sleep(1000)" >"$W/idle.out" 2>"$W/idle.err"; echo "$(now) idle-query-client ended: $(head -c 90 $W/idle.err | tr '\n' ' ')" >> "$W/events.log"; sleep 1; done ) &
IDLE=$!
echo ">>> T0: starting PG2 (its helper presents the same credential)"
podman start $PG2 >/dev/null
echo "T0 = $(date -u -d @$T0 +%T.%N | cut -c1-12)"
# sample both supervisors' view every 2 s
( while :; do
    a=$(podman exec $PG1 psql -X -qAt -U postgres -c "select generation||' '||coalesce(state,'-')||' ready='||pg_connect_ready()||' stale='||stale||' rec='||coalesce(reconnects,0) from pg_connect_stats()" 2>/dev/null)
    b=$(podman exec $PG2 psql -X -qAt -U postgres -p 5433 -c "select generation||' '||coalesce(state,'-')||' ready='||pg_connect_ready()||' stale='||stale||' rec='||coalesce(reconnects,0) from pg_connect_stats()" 2>/dev/null)
    echo "$(now) PG1[$a] PG2[$b]"; sleep 2; done ) > "$W/samples.log" 2>&1 &
SAMP=$!
sleep $OBSERVE
kill $PROBE $IDLE $SAMP 2>/dev/null; wait $PROBE $IDLE $SAMP 2>/dev/null
podman logs -t $PG1 > "$W/pg1.log" 2>&1; podman logs -t $PG2 > "$W/pg2.log" 2>&1
for n in 1 2; do
  echo; echo "--- PG$n server log, helper lifecycle + helper stderr key lines (s after T0):"
  grep -E 'lifecycle event=(child_forked|helper_exit|listener_ready|helper_stopping)|msg="tunnel up"|session replaced|msg=event|exit"' "$W/pg$n.log" | grep -v 'receive buffer' | while read -r ts rest; do
    e=$(epoch "$ts" 2>/dev/null) || continue
    printf '  %+8.2f  %s\n' "$(awk -v a=$e -v b=$T0 'BEGIN{print a-b}')" "$(echo "$rest" | sed 's/^[0-9-]* [0-9:.]* [A-Z]* \[[0-9]*\] //; s/time=[^ ]* //' | cut -c1-170)"
  done | awk '$1+0>-1' | head -${LOGLINES:-80}
done
echo; echo "=== restarts (helper_exit events) ==="
for n in 1 2; do
  echo "PG$n: $(grep -c 'lifecycle event=helper_exit' $W/pg$n.log) helper exits in ${OBSERVE}s after T0+startup window; exit codes: $(grep -o 'helper_exit generation=[0-9]* pid=[0-9]* exit_code=[0-9]*' $W/pg$n.log | sed 's/.*exit_code=//' | sort | uniq -c | tr '\n' ' ')"
  echo "    per minute after T0:"
  grep 'lifecycle event=helper_exit' $W/pg$n.log | while read -r ts rest; do e=$(epoch "$ts"); awk -v a=$e -v b=$T0 'BEGIN{print int((a-b)/60)}'; done | sort -n | uniq -c | awk '{printf "      minute %d: %d exit(s)\n",$2,$1}'
done
echo; echo "=== workload as seen by clients ==="
echo "probe (1 query/s via the tunnel): ok=$(grep -c ' ok ' $W/probe.log) failed=$(grep -vc ' ok ' $W/probe.log) of $(wc -l < $W/probe.log)"
echo "  PG2 serving: $(grep -c 'certificate verify failed' $W/probe.log) probes failed TLS verification because PG2 has its own CA (this is how PG2 answering shows up); other failures (no helper serving / reset): $(grep -v ' ok ' $W/probe.log | grep -vc 'certificate verify failed')"
echo "  answers by backend port: $(grep -o 'ok port [0-9]*' $W/probe.log | sort | uniq -c | tr '\n' ' ')"
echo "  failure messages:"; grep -v ' ok ' $W/probe.log | sed 's/^[0-9.]* //' | cut -c1-110 | sort | uniq -c | sort -rn | head -6 | sed 's/^/     /'
echo "  longest run of consecutive failures: $(awk '/ ok /{if(c>m)m=c;c=0;next}{c++}END{if(c>m)m=c;print m+0}' $W/probe.log) s"
echo "  switches of serving backend (probe answers): $(grep -o 'ok port [0-9]*' $W/probe.log | uniq | wc -l) runs"
echo "idle-query client: ended $(grep -c . $W/events.log) times; times after T0:"
awk -v t=$T0 '{printf "     %+.1f %s\n", $1-t, substr($0, index($0,$2), 100)}' "$W/events.log" | head -12
echo; echo "=== sampled supervisor view (every 2 s; first 20 samples and the changes afterwards) ==="
awk -v t=$T0 '{ts=$1; $1=""; if (NR<=20 || $0!=prev) printf "  %+7.1f %s\n", ts-t, $0; prev=$0}' "$W/samples.log" | head -70
