#!/bin/bash
# Lifecycle events on a real server: the real pg_connect extension supervises the real
# pg-connect-helper in PostgreSQL 18 (or PG_MAJOR), against the local test provider.
# Each case prints PASS/FAIL lines and MEASURE lines. See test/lifecycle/README.md.
#
#   test/lifecycle/run.sh                     # every case, PostgreSQL 18, about 9 minutes
#   CASES="1 2 9" test/lifecycle/run.sh       # some cases; the setup always runs
#   PG_MAJOR=19 OLD_MAJOR=18 test/lifecycle/run.sh
#
# Prerequisites: helper/scripts/build.sh (helper/bin); the images localhost/pgc-sup-pg<N>
# (test/supervisor/run_matrix.sh builds them) for PG_MAJOR and, for case 8, OLD_MAJOR; the
# official images postgres:<PG_MAJOR> and alpine:3.22; for case 11 the 0.2.0 release
# tarball in release-output/0.2.0/. The servers run the official image with the built
# files bind-mounted, so the run builds no image. Output: test/lifecycle/work/ (ignored).
# KEEP=1 leaves the containers and volumes for a look afterward.
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
W="$ROOT/test/lifecycle/work"; rm -rf "$W"; mkdir -p "$W/u"
exec > >(tee "$W/lifecycle.out") 2>&1
PG_MAJOR=${PG_MAJOR:-18}; OLD_MAJOR=${OLD_MAJOR:-$((PG_MAJOR - 1))}
HIMG=docker.io/library/alpine:3.22 PGIMG=docker.io/library/postgres:$PG_MAJOR
H=pgc-life-harness P=pgc-life-pg S=pgc-life-b C=pgc-life-cli HU=pgc-life-harness-u U=pgc-life-upgrade
VOLS="pgc-life-archive pgc-life-bdata pgc-life-etc pgc-life-etc-u"
CASES=" ${CASES:-1 2 3 4 5 6 7 8 9 10 11} "
REL=${REL:-$ROOT/release-output/0.2.0/pg-connect-0.2.0-pg18-linux-amd64.tar.gz}
export PGPASSWORD=life

fails=0
check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fails=$((fails + 1)); fi; }
info() { echo "INFO  $*"; }
measure() { echo "MEASURE  $1 = $2"; printf '%s\t%s\n' "$1" "$2" >> "$W/measures.tsv"; }
want() { case "$CASES" in *" $1 "*) return 0 ;; esac; return 1; }
now() { date +%s.%N; }
secs() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.2f", b - a }'; }
# waitfor SECONDS CONDITION: poll every 0.1 s.
waitfor() {
  local end; end=$(awk -v n="$(now)" -v t="$1" 'BEGIN { printf "%.1f", n + t }')
  while :; do eval "$2" && return 0; awk -v n="$(now)" -v e="$end" 'BEGIN { exit !(n > e) }' && return 1; sleep 0.1; done
}

down() {
  for c in $P $S $U; do podman logs "$c" > "$W/$c.log" 2>&1 || true; done
  [ "${KEEP:-0}" = 1 ] && return
  for c in $P $S $U $C $H $HU; do podman rm -f -v -t 3 "$c" >/dev/null 2>&1 || true; done
  podman volume rm -f $VOLS >/dev/null 2>&1 || true
}
trap down EXIT

# q CONTAINER PORT SQL: a superuser over the local socket.
q() { podman exec "$1" psql -X -qAt -U postgres -p "$2" -c "$3" 2>/dev/null; }
pg_up() { waitfor "${3:-60}" "podman exec $1 pg_isready -q -U postgres -p $2 2>/dev/null"; }
ready() { [ "$(q "$1" "$2" 'select pg_connect_ready()')" = t ]; }
st() { q "$1" "$2" "select concat_ws('/', mode, state) from pg_connect_status()"; }
detail() { q "$1" "$2" "select detail from pg_connect_status()"; }
gen() { q "$1" "$2" "select generation from pg_connect_stats()"; }
hpid() { podman exec "$1" pgrep -f 'pg-connect-helper pgc-supervised' 2>/dev/null | head -1; }
started() { q "$1" "$2" "select pg_postmaster_start_time()"; }
# Sessions the provider admitted: each helper that joins adds one.
admitted() { podman exec "${1:-$H}" /bin-h/pgc-harness ctl admitted | tr ',' '\n' | grep -c .; }
# tq SQL: through the tunnel, as peer A (127.0.1.17), with full TLS verification.
TUN="host=db.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/etc/pgc/ca.crt"
DIRECT="host=127.0.0.1 port=5432 user=postgres dbname=postgres sslmode=disable"
tq() { podman exec -e PGPASSWORD -e PGCONNECT_TIMEOUT=5 $C psql -X -qAt -v ON_ERROR_STOP=1 "$TUN" -c "$1" 2>/dev/null; }
# session NAME CONNINFO SLEEP: an open session in the client container that sleeps, then
# answers 42. done_ok NAME: it ended normally.
session() {
  podman exec -d -e PGPASSWORD $C sh -c "psql -X -qAt -v ON_ERROR_STOP=1 '$2 application_name=$1' \
    -c 'select pg_sleep($3)' -c 'select 42' > /tmp/$1.out 2>&1; echo rc=\$? >> /tmp/$1.out" >/dev/null
}
backends() { q "$1" "${2:-5432}" "select count(*) from pg_stat_activity where application_name = '$3'"; }
open_on() { waitfor 15 "[ \"\$(q $2 ${3:-5432} \"select count(*) from pg_stat_activity where application_name = '$1'\")\" = 1 ]"; }
finished() { podman exec $C grep -q '^rc=' /tmp/$1.out 2>/dev/null; }
done_ok() { podman exec $C sh -c "grep -qx 42 /tmp/$1.out && grep -qx rc=0 /tmp/$1.out"; }
outcome() { podman exec $C sh -c "tr '\n' ' ' < /tmp/$1.out" 2>/dev/null | cut -c1-200; }
# The time of the last server log line matching a pattern, in epoch seconds (log_line_prefix %m).
log_epoch() {
  local l; l=$(podman logs "$1" 2>&1 | grep -E "$2" | tail -1) || return 1
  date -d "$(awk '{ print $1, $2, $3 }' <<<"$l")" +%s.%N
}
# after EPOCH CONTAINER PATTERN: matching log lines (server or helper), with seconds since EPOCH.
after() {
  podman logs "$2" 2>&1 | grep -E "$3" | while read -r l; do
    ts=$(sed -nE 's/^time=([0-9-]+)T([0-9:.]+)Z.*/\1 \2 UTC/p; s/^([0-9-]+ [0-9:.]+ UTC) .*/\1/p' <<<"$l" | head -1)
    [ -n "$ts" ] || continue
    awk -v a="$1" -v b="$(date -d "$ts" +%s.%N)" -v l="$l" 'BEGIN { if (b > a) printf "      +%6.2f s  %s\n", b - a, substr(l, 1, 150) }'
  done
}
pm_epoch() { q "$1" "$2" "select extract(epoch from pg_postmaster_start_time())"; }
# Postmaster start to the last listener_ready in the log.
pm_to_ready() { secs "$(pm_epoch "$1" "$2")" "$(log_epoch "$1" 'event=listener_ready')"; }
# Every process in a container's PID namespace, by host PID.
ns_pids() {
  local init ns p; init=$(podman inspect --format '{{.State.Pid}}' "$1"); ns=$(readlink "/proc/$init/ns/pid")
  for p in /proc/[0-9]*; do [ "$(readlink "$p/ns/pid" 2>/dev/null)" = "$ns" ] && echo "${p#/proc/}"; done
}
# Signal host PIDs. Processes of the container's postgres user need the container's user namespace.
hostkill() { local sig=$1; shift; kill "-$sig" "$@" 2>/dev/null || podman unshare kill "-$sig" "$@"; }
pg_conf() { # CONTAINER PORT: the settings every server here shares
  local c=$1 p=$2 kv
  for kv in "shared_preload_libraries = 'pg_connect'" "ssl = on" "ssl_cert_file = '/etc/pgc/server.crt'" \
    "ssl_key_file = '/etc/pgc/server.key'" "password_encryption = 'scram-sha-256'" "log_line_prefix = '%m [%p] '" \
    "pg_connect.ca_file = '/etc/pgc/provider-ca.pem'" "pg_connect.endpoint = '$ENDP'" "pg_connect.drain_timeout_ms = 3000"; do
    q "$c" "$p" "alter system set $kv" >/dev/null || return 1
  done
}
# pgc_vol VOLUME CA: the TLS files and a provider CA, owned by the server user, in a volume
# that the containers mount at /etc/pgc.
pgc_vol() {
  podman volume create "$1" >/dev/null
  podman run --rm -v "$1:/etc/pgc" -v "$W/b$PG_MAJOR:/in:ro" -v "$2:/in/provider-ca.pem:ro" $PGIMG sh -ec '
    cd /etc/pgc && cp /in/ca.crt /in/server.crt /in/server.key /in/provider-ca.pem .
    chown postgres:postgres * && chmod 0600 server.key && chmod 0644 ca.crt server.crt provider-ca.pem'
}
HBA='local   all         all                  trust
local   replication all                  trust
host    replication postgres 127.0.0.1/32    trust
host    all         postgres 127.0.0.1/32    trust
hostssl all         all      127.0.1.0/24    scram-sha-256
host    all         all      0.0.0.0/0       reject'
# fresh_copy [-R]: a base backup of the primary into the volume pgc-life-bdata.
fresh_copy() {
  podman rm -f -v -t 3 $S >/dev/null 2>&1; podman volume rm -f pgc-life-bdata >/dev/null 2>&1
  podman volume create pgc-life-bdata >/dev/null
  podman run --rm --network container:$H -v pgc-life-bdata:/var/lib/postgresql $PGIMG bash -ec \
    "mkdir -p \$PGDATA && chown -R postgres:postgres /var/lib/postgresql && chmod 0700 \$PGDATA
     gosu postgres pg_basebackup -h 127.0.0.1 -p 5432 -U postgres -D \$PGDATA -X stream -c fast $*" >/dev/null
}
# run_b ARGS...: start the copy in pgc-life-b on port 5433; ARGS go to postgres.
run_b() {
  podman run -d --name $S --network container:$H -v pgc-life-bdata:/var/lib/postgresql -v pgc-life-archive:/archive \
    -v pgc-life-etc:/etc/pgc:ro "${EXTV[@]}" $PGIMG postgres -c port=5433 -c archive_mode=off "$@" >/dev/null
}
# Holder of the tunnel: the port of the server that answers through it.
holder() { tq "select inet_server_port()"; }
is() { [ "$(st "$1" "$2")" = "$3" ]; }        # is CONTAINER PORT MODE/STATE
gen_above() { ready "$1" "$2" && [ "$(gen "$1" "$2")" -gt "$3" ]; }
fresh_up() { [ "$(q "$1" "$2" "select stale = false and state = 'up' from pg_connect_stats()")" = t ]; }
notes() { q "$1" "$2" "select count(*) from life where note = '$3'"; }
archived() { [ "$(q $P 5432 "select last_archived_wal >= '$1' from pg_stat_archiver")" = t ]; }
running() { [ "$(podman inspect --format '{{.State.Running}}' "$1")" = true ]; }
primary_back() { # make sure the primary is up and holds the tunnel
  pg_up $P 5432 && { ready $P 5432 || q $P 5432 "select pg_connect_start()" >/dev/null; } &&
    waitfor 30 "ready $P 5432 && [ \"\$(holder)\" = 5432 ]"
}

echo "== $(date -u +%FT%TZ) lifecycle tests, PostgreSQL $PG_MAJOR, Linux $(uname -r), cases:$CASES"
down; rm -f "$W/measures.tsv"

echo "== build the extension for PostgreSQL $PG_MAJOR (and $OLD_MAJOR for case 8), and TLS certificates"
# The images are the official ones: the containers bind-mount the built files, because
# image layers cost a full copy each with the vfs storage driver.
CTX="$W/src"; mkdir -p "$CTX"
cp -r "$ROOT/Makefile" "$ROOT/pg_connect.control" "$ROOT/src" "$ROOT/sql" "$CTX/"
cp "$ROOT/helper/bin/pg-connect-helper" "$CTX/"
build() { # MAJOR OUT [EXTRA]: make install into OUT; EXTRA runs after, in the same container
  mkdir -p "$2"
  podman run --rm -v "$CTX:/src:ro" -v "$2:/out" "localhost/pgc-sup-pg$1:${4:-latest}" bash -ec "
    cp -r /src /build && cd /build
    make -s -j4 with_llvm=no PG_OAUTH=no HELPER_BUILD=no HELPER=/build/pg-connect-helper install DESTDIR=/out/ext >/dev/null
    $3"
}
TAG=latest; podman image exists localhost/pgc-sup-pg$PG_MAJOR:latest || TAG=oauth
build "$PG_MAJOR" "$W/b$PG_MAJOR" 'cd /out && openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 7 -subj "/CN=life CA" -keyout ca.key -out ca.crt 2>/dev/null
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
    printf "subjectAltName=DNS:db.test\nextendedKeyUsage=serverAuth\n" > ext.cnf
    openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 7 -extfile ext.cnf -out server.crt 2>/dev/null
    rm ca.key server.csr ext.cnf ca.srl' $TAG || { echo "FAIL  build for PostgreSQL $PG_MAJOR"; exit 1; }
EXT="$W/b$PG_MAJOR/ext"
# Mount each installed file at its place; the files keep the host user, root in the container.
EXTV=(); for f in $(cd "$EXT" && find . -type f); do EXTV+=(-v "$EXT/${f#./}:/${f#./}:ro"); done
if want 8; then
  OTAG=latest; podman image exists localhost/pgc-sup-pg$OLD_MAJOR:latest || OTAG=oauth
  build "$OLD_MAJOR" "$W/b$OLD_MAJOR" "cp -a /usr/lib/postgresql/$OLD_MAJOR /out/lib && cp -a /usr/share/postgresql/$OLD_MAJOR /out/share
    cp -a /out/ext/usr/lib/postgresql/$OLD_MAJOR/. /out/lib/ && cp -a /out/ext/usr/share/postgresql/$OLD_MAJOR/. /out/share/" $OTAG ||
    { echo "FAIL  build for PostgreSQL $OLD_MAJOR"; fails=$((fails + 1)); }
fi

echo "== the local test provider; every server joins its network namespace"
# Contract 0.2 too, so that the 0.2.0 helper in case 11 gets as far as its status packet.
podman run -d --name $H --network=none -v "$ROOT/helper/bin:/bin-h:ro" -v "$W:/work" $HIMG \
  /bin-h/pgc-harness --ca-out /work/provider-ca.pem --info-out /work/info --bridge 6432=fd20:0:ff:a::1 \
  --contract-versions 0.3,0.2 >/dev/null
waitfor 10 "[ -s '$W/info' ]"
AUTH=$(sed -n 's/^authority=//p' "$W/info"); VPC=$(sed -n 's/^vpc=//p' "$W/info"); ENDP=$(sed -n 's/^endpoint=//p' "$W/info")
pgc_vol pgc-life-etc "$W/provider-ca.pem"
podman run -d --name $C --network container:$H -v pgc-life-etc:/etc/pgc:ro --entrypoint sleep $PGIMG infinity >/dev/null
for v in pgc-life-archive pgc-life-bdata; do podman volume create $v >/dev/null; done

echo "== the primary: PostgreSQL $PG_MAJOR on port 5432, WAL archive, set up from SQL"
podman run -d --name $P --network container:$H -e POSTGRES_PASSWORD=life -v pgc-life-archive:/archive \
  -v pgc-life-etc:/etc/pgc:ro "${EXTV[@]}" $PGIMG >/dev/null
pg_up $P 5432 || { echo "FAIL  the primary did not start"; exit 1; }
sleep 1; pg_up $P 5432
podman exec -u root $P chown postgres:postgres /archive
podman exec -u postgres -e HBA="$HBA" $P bash -c 'printf "%s\n" "$HBA" > $PGDATA/pg_hba.conf'
pg_conf $P 5432
q $P 5432 "alter system set archive_mode = on" >/dev/null
q $P 5432 "alter system set archive_command = 'test ! -f /archive/%f && cp %p /archive/%f'" >/dev/null
q $P 5432 "alter user postgres password 'life'" >/dev/null
podman restart -t 20 $P >/dev/null; pg_up $P 5432
q $P 5432 "create extension pg_connect" >/dev/null
PUB=$(q $P 5432 "select pg_connect_public_key()")
[[ "$PUB" =~ ^[0-9a-f]{64}$ ]] || { echo "FAIL  setup: no device key"; exit 1; }
podman exec $H /bin-h/pgc-harness ctl allow-key "$PUB" >/dev/null
q $P 5432 "select pg_connect_configure('$AUTH', '$VPC')" >/dev/null
q $P 5432 "select pg_connect_allow('fd20:0:ff:a::/64')" >/dev/null
q $P 5432 "select pg_connect_start()" >/dev/null
check "setup: the primary is ready and answers through the tunnel" 'waitfor 30 "ready $P 5432" && [ "$(holder)" = 5432 ]'
[ $fails = 0 ] || exit 1
q $P 5432 "create table life (id serial primary key, note text, at timestamptz default now())" >/dev/null

if want 1; then
  echo; echo "== 1. clean restart (podman restart)"
  t0=$(now); podman restart -t 20 $P >/dev/null; pg_up $P 5432
  check "the tunnel comes back by itself" 'waitfor 60 "ready $P 5432"'
  measure "1 restart: command to ready (s)" "$(secs "$t0" "$(now)")"
  measure "1 restart: postmaster start to listener_ready (s)" "$(pm_to_ready $P 5432)"
  info "status: $(st $P 5432)"
  check "status sql/ready, and peers reach the primary" '[ "$(st $P 5432)" = sql/ready ] && [ "$(holder)" = 5432 ]'
fi

if want 2; then
  echo; echo "== 2. the helper is killed (SIGKILL)"
  session direct2 "$DIRECT" 15; session tun2 "$TUN" 15
  open_on direct2 $P && open_on tun2 $P
  h=$(hpid $P); g0=$(gen $P 5432); s0=$(started $P 5432)
  bpid=$(q $P 5432 "select pid from pg_stat_activity where application_name = 'direct2'")
  oh=$(podman exec -u root $P cat /proc/$h/oom_score_adj); ob=$(podman exec -u root $P cat /proc/$bpid/oom_score_adj)
  measure "2 oom_score_adj: helper / backend" "$oh / $ob"
  check "the helper's OOM score is 1000, a backend's is lower" '[ "$oh" = 1000 ] && [ "$ob" -lt 1000 ]'
  t0=$(now); podman exec -u root $P kill -9 "$h"
  check "a new generation is ready" 'waitfor 60 "gen_above $P 5432 $g0"'
  measure "2 helper SIGKILL: kill to ready (s)" "$(secs "$t0" "$(now)")"
  after "$t0" $P 'event=(helper_exit|child_forked|listener_ready)'
  check "pg_postmaster_start_time() unchanged" '[ "$(started $P 5432)" = "$s0" ]'
  waitfor 20 "finished direct2"
  check "the direct loopback session survives" 'done_ok direct2'
  check "the backend of the tunnelled session ends when its sleep ends" 'waitfor 10 "[ \"\$(backends $P 5432 tun2)\" = 0 ]"'
  info "the tunnelled session at the client, 20 s after the kill: $(outcome tun2 | grep . || echo 'no answer yet (the test provider keeps the client side open)')"
  check "peers reach the primary again" '[ "$(holder)" = 5432 ]'
fi

if want 3; then
  echo; echo "== 3a. crash restart: a backend is killed (SIGKILL), the postmaster reinitializes"
  session victim "$DIRECT" 30; open_on victim $P
  h=$(hpid $P); s0=$(started $P 5432)
  bpid=$(q $P 5432 "select pid from pg_stat_activity where application_name = 'victim'")
  t0=$(now); podman exec -u root $P kill -9 "$bpid"
  check "the old helper is gone" 'waitfor 15 "[ \"\$(hpid $P)\" != $h ]"'
  measure "3a old helper gone after (s)" "$(secs "$t0" "$(now)")"
  check "a new helper is ready after crash recovery" 'waitfor 60 "ready $P 5432"'
  measure "3a backend SIGKILL: kill to ready (s)" "$(secs "$t0" "$(now)")"
  after "$t0" $P 'terminated by signal|reinitializing|helper_exit|ready to accept|child_forked|listener_ready'
  info "postmaster start time: before $s0, after $(started $P 5432) (a crash restart keeps the postmaster)"
  check "status sql/ready, and peers reach the primary" '[ "$(st $P 5432)" = sql/ready ] && [ "$(holder)" = 5432 ]'

  echo; echo "== 3b. the postmaster is killed (SIGKILL): the container stops, start it again"
  init=$(podman inspect --format '{{.State.Pid}}' $P); h=$(hpid $P)
  hosth=$(for p in $(ns_pids $P); do grep -q pg-connect-helper /proc/$p/cmdline 2>/dev/null && echo $p; done | head -1)
  hostkill KILL "$init"
  check "the container stopped and its helper is gone" \
    'waitfor 15 "! running $P" && [ ! -e "/proc/$hosth" ]'
  t0=$(now); podman start $P >/dev/null; pg_up $P 5432
  check "the tunnel comes back by itself after crash recovery" 'waitfor 60 "ready $P 5432"'
  measure "3b postmaster SIGKILL: start to ready (s)" "$(secs "$t0" "$(now)")"
  measure "3b postmaster start to listener_ready (s)" "$(pm_to_ready $P 5432)"
  check "the server ran crash recovery" '[ "$(after "$t0" $P "not properly shut down; automatic recovery" | wc -l)" -ge 1 ]'
  check "peers reach the primary" '[ "$(holder)" = 5432 ]'
fi

if want 4; then
  # Status packets queued while the supervisor is stopped are more than 3 s old when it
  # reads them: it drops them (status_dropped) and keeps the channel open.
  # recover: SIGINT to the supervisor starts a new helper with a new channel.
  wpid() { podman exec $P pgrep -f 'pg_connect supervisor' | head -1; }
  recover() {
    local g; g=$(gen $P 5432); podman exec -u root $P kill -INT "$(wpid)"
    waitfor 30 "gen_above $P 5432 ${g:-0} && fresh_up $P 5432"
  }
  echo; echo "== 4a. a stalled supervisor: SIGSTOP to the pg_connect supervisor alone for 5 s"
  g0=$(gen $P 5432); w=$(wpid); podman exec -u root $P kill -STOP "$w"; sleep 5
  t0=$(now); podman exec -u root $P kill -CONT "$w"
  if waitfor 10 "fresh_up $P 5432 && ready $P 5432"; then echo "PASS  status and readiness come back after the stall"
    check "the same helper keeps running" '[ "$(gen $P 5432)" = "$g0" ]'
    info "log: $(podman logs $P 2>&1 | grep 'event=status_resumed' | tail -1 | cut -c1-170)"
  else
    echo "FAIL  status and readiness come back after the stall"; fails=$((fails + 1))
    info "status: $(st $P 5432); ready: $(q $P 5432 'select pg_connect_ready()'); same generation: $([ "$(gen $P 5432)" = "$g0" ] && echo yes || echo no); helper running: $([ -n "$(hpid $P)" ] && echo yes || echo no); tunnel answered by port $(holder || echo none)"
    info "log: $(podman logs $P 2>&1 | grep 'event=status_unavailable' | tail -1 | cut -c1-170)"
    check "SIGINT to the supervisor recovers with a new helper" recover
  fi

  for fs in ${FREEZES:-10 30}; do
    echo; echo "== 4b. frozen host: SIGSTOP to every process of the server for $fs s, then SIGCONT"
    session frozen$fs "$TUN" $((fs + 10)); open_on frozen$fs $P
    h0=$(hpid $P); a0=$(admitted); tf=$(now)
    hostkill STOP "$(podman inspect --format '{{.State.Pid}}' $P)"
    for i in 1 2 3; do hostkill STOP $(ns_pids $P); sleep 0.2; done
    info "stopped $(ns_pids $P | wc -l) processes"
    sleep "$fs"
    t0=$(now); hostkill CONT $(ns_pids $P)
    measure "4b $fs s freeze: first SIGSTOP to SIGCONT (s)" "$(secs "$tf" "$t0")"
    check "a new session through the tunnel works" 'waitfor 90 "[ \"\$(holder)\" = 5432 ]"'
    measure "4b $fs s freeze: SIGCONT to a new tunnelled session (s)" "$(secs "$t0" "$(now)")"
    waitfor 60 "finished frozen$fs"
    if done_ok frozen$fs; then echo "PASS  the tunnelled session open across the $fs s freeze survives"
    else echo "FAIL  the tunnelled session open across the $fs s freeze survives"; fails=$((fails + 1)); fi
    info "the session: $(outcome frozen$fs)"
    info "log lines after SIGCONT:"; after "$t0" $P 'tunnel down|tunnel up|session closed|event=status_unavailable|event=helper_exit'
    measure "4b $fs s freeze: same helper process; tunnel reconnects; provider sessions +" \
      "$([ "$(hpid $P)" = "$h0" ] && echo yes || echo no); $(after "$t0" $P 'tunnel down' | wc -l); $(($(admitted) - a0))"
    if fresh_up $P 5432 && ready $P 5432; then echo "PASS  status and readiness are back after the $fs s freeze"
    else
      echo "FAIL  status and readiness are back after the $fs s freeze"; fails=$((fails + 1))
      info "status: $(st $P 5432); ready: $(q $P 5432 'select pg_connect_ready()')"
      check "SIGINT to the supervisor recovers with a new helper" recover
    fi
  done
fi

if want 5; then
  echo; echo "== 5. streaming standby (pg_basebackup -R) next to the primary, then promoted"
  a0=$(admitted); g0=$(gen $P 5432)
  fresh_copy -R; run_b; pg_up $S 5433
  check "the standby is in recovery" '[ "$(q $S 5433 "select pg_is_in_recovery()")" = t ]'
  q $P 5432 "insert into life (note) values ('on the primary')" >/dev/null
  check "the standby replays the primary" "waitfor 15 '[ \"\$(notes $S 5433 \"on the primary\")\" = 1 ]'"
  sleep 3
  info "standby status: $(st $S 5433) ($(detail $S 5433))"
  check "the standby runs no helper" '[ -z "$(hpid $S)" ]'
  check "no new provider session; the primary keeps the tunnel" '[ "$(admitted)" = "$a0" ] && [ "$(gen $P 5432)" = "$g0" ] && [ "$(holder)" = 5432 ]'
  echo "-- stop the primary, promote the standby"
  podman stop -t 20 $P >/dev/null
  t0=$(now); q $S 5433 "select pg_promote()" >/dev/null
  check "the promoted standby is held" 'waitfor 30 "is $S 5433 sql/held"'
  measure "5 promote to held (s)" "$(secs "$t0" "$(now)")"
  info "detail: $(detail $S 5433)"
  check "held: no helper, no provider session" '[ -z "$(hpid $S)" ] && [ "$(admitted)" = "$a0" ]'
  t0=$(now); q $S 5433 "select pg_connect_start()" >/dev/null
  check "pg_connect_start() on the new primary brings the tunnel up with the same key" \
    'waitfor 30 "ready $S 5433" && [ "$(holder)" = 5433 ] && [ "$(q $S 5433 "select pg_connect_public_key()")" = "$PUB" ]'
  measure "5 pg_connect_start() to ready on the promoted standby (s)" "$(secs "$t0" "$(now)")"
  echo "-- the old primary comes back without fencing"
  a1=$(admitted); podman start $P >/dev/null; pg_up $P 5432
  waitfor 30 "ready $P 5432 || [ \"\$(admitted)\" -gt $a1 ]"; sleep 3
  info "old primary: $(st $P 5432); new primary: $(st $S 5433); tunnel answered by port $(holder)"
  check "the old primary starts the tunnel by itself and the new primary parks (same timeline as recorded: as designed; fence the old primary)" \
    '[ "$(st $P 5432)" = sql/ready ] && [ "$(st $S 5433)" = sql/parked ]'
  podman rm -f -v -t 5 $S >/dev/null
  check "the primary holds the tunnel again" primary_back
fi

if want 6; then
  echo; echo "== 6a. a copy started without recovery, with another pg_connect.instance"
  q $P 5432 "alter system set pg_connect.instance = 'life-primary'" >/dev/null; q $P 5432 "select pg_reload_conf()" >/dev/null
  sleep 1.5
  info "primary after setting instance live, before pg_connect_start(): $(st $P 5432) ($(detail $P 5432))"
  # By design in the worker (event=tunnel_stopping reason=held), but the guide doesn't say so.
  check "setting pg_connect.instance live holds the running tunnel until pg_connect_start()" \
    'is $P 5432 sql/held && [ -z "$(hpid $P)" ] && podman logs $P 2>&1 | tail -20 | grep -q "event=tunnel_stopping .*reason=held"'
  q $P 5432 "select pg_connect_start()" >/dev/null
  check "pg_connect_start() records the instance; ready" 'waitfor 30 "ready $P 5432"'
  a0=$(admitted); g0=$(gen $P 5432); p0=$(podman logs $P 2>&1 | grep -c "event=parked")
  fresh_copy; run_b -c pg_connect.instance=life-copy; pg_up $S 5433
  check "the copy is held" 'waitfor 30 "is $S 5433 sql/held"'
  info "copy: $(detail $S 5433)"
  sleep 3
  check "the copy runs no helper; the primary keeps the tunnel, same generation, no park" \
    '[ -z "$(hpid $S)" ] && [ "$(admitted)" = "$a0" ] && [ "$(gen $P 5432)" = "$g0" ] && [ "$(holder)" = 5432 ] && [ "$(podman logs $P 2>&1 | grep -c "event=parked")" = "$p0" ]'
  podman rm -f -v -t 5 $S >/dev/null

  echo; echo "== 6b. a copy started without recovery; neither server sets pg_connect.instance"
  q $P 5432 "alter system reset pg_connect.instance" >/dev/null; q $P 5432 "select pg_reload_conf()" >/dev/null; sleep 1
  check "the primary keeps the tunnel with instance unset" 'ready $P 5432'
  a0=$(admitted)
  fresh_copy; t0=$(now); run_b; pg_up $S 5433
  waitfor 30 "ready $S 5433"; t1=$(now); sleep 3
  info "copy: $(st $S 5433); primary: $(st $P 5432); tunnel answered by port $(holder); provider sessions +$(($(admitted) - a0))"
  check "as documented: the copy starts the tunnel and takes it, and the primary parks" \
    '[ "$(st $S 5433)" = sql/ready ] && [ "$(st $P 5432)" = sql/parked ] && [ "$(holder)" = 5433 ]'
  measure "6b copy start to ready (s)" "$(secs "$t0" "$t1")"
  podman rm -f -v -t 5 $S >/dev/null
  t0=$(now)
  check "pg_connect_start() on the primary resumes it" primary_back
  measure "6b primary pg_connect_start() after park to ready (s)" "$(secs "$t0" "$(now)")"
fi

if want 7; then
  echo; echo "== 7. point-in-time restore from a base backup and archived WAL"
  fresh_copy
  q $P 5432 "insert into life (note) values ('before the target')" >/dev/null
  q $P 5432 "select pg_create_restore_point('life_target')" >/dev/null
  q $P 5432 "insert into life (note) values ('after the target')" >/dev/null
  seg=$(q $P 5432 "select pg_walfile_name(pg_switch_wal())")
  check "the WAL with the target is archived" 'waitfor 30 "archived $seg"'
  podman run --rm -v pgc-life-bdata:/var/lib/postgresql $PGIMG gosu postgres bash -ec "touch \$PGDATA/recovery.signal
    printf \"%s\n\" \"restore_command = 'cp /archive/%f %p'\" \"recovery_target_name = 'life_target'\" \
      \"recovery_target_action = 'promote'\" >> \$PGDATA/postgresql.auto.conf"
  a0=$(admitted); g0=$(gen $P 5432)
  t0=$(now); run_b; pg_up $S 5433 120
  check "the restore promotes to a new timeline and is held" 'waitfor 60 "is $S 5433 sql/held"'
  measure "7 restore start to held (s)" "$(secs "$t0" "$(now)")"
  info "restore: $(detail $S 5433)"
  rows=$(q $S 5433 "select string_agg(note, ', ' order by id) from life where note like '%the target'")
  info "rows in the restore: $rows"
  check "the restore stopped at the target" '[ "$rows" = "before the target" ]'
  check "no helper, no provider session; the primary keeps the tunnel" \
    '[ -z "$(hpid $S)" ] && [ "$(admitted)" = "$a0" ] && [ "$(gen $P 5432)" = "$g0" ] && [ "$(holder)" = 5432 ]'
  podman rm -f -v -t 5 $S >/dev/null
fi

if want 8; then
  echo; echo "== 8. major upgrade: pg_upgrade $OLD_MAJOR -> $PG_MAJOR with a SQL setup (own provider)"
  podman run -d --name $HU --network=none -v "$ROOT/helper/bin:/bin-h:ro" -v "$W/u:/work" $HIMG \
    /bin-h/pgc-harness --ca-out /work/provider-ca.pem --info-out /work/info --bridge 6432=fd20:0:ff:a::1 >/dev/null
  waitfor 10 "[ -s '$W/u/info' ]"
  UAUTH=$(sed -n 's/^authority=//p' "$W/u/info"); UVPC=$(sed -n 's/^vpc=//p' "$W/u/info"); UENDP=$(sed -n 's/^endpoint=//p' "$W/u/info")
  pgc_vol pgc-life-etc-u "$W/u/provider-ca.pem"
  podman run -d --name $U --network container:$HU -v pgc-life-etc-u:/etc/pgc:ro "${EXTV[@]}" \
    -v "$W/b$OLD_MAJOR/lib:/usr/lib/postgresql/$OLD_MAJOR:ro" -v "$W/b$OLD_MAJOR/share:/usr/share/postgresql/$OLD_MAJOR:ro" \
    --entrypoint sleep $PGIMG infinity >/dev/null
  info "PostgreSQL $OLD_MAJOR libraries missing in the $PG_MAJOR image: $(podman exec $U sh -c "ldd /usr/lib/postgresql/$OLD_MAJOR/bin/postgres | grep -c 'not found'")"
  OB=/usr/lib/postgresql/$OLD_MAJOR/bin NB=/usr/lib/postgresql/$PG_MAJOR/bin UD=/var/lib/postgresql/up
  ux() { podman exec -u postgres -w /tmp $U bash -ec "$1"; }
  uq() { podman exec $U psql -X -qAt -U postgres -h /tmp -c "$1" 2>/dev/null; }
  uready() { [ "$(uq "select pg_connect_ready()")" = t ]; }
  ustate() { uq "select state from pg_connect_status()"; }
  conf="shared_preload_libraries = 'pg_connect'
log_line_prefix = '%m [%p] '
unix_socket_directories = '/tmp'
pg_connect.ca_file = '/etc/pgc/provider-ca.pem'
pg_connect.endpoint = '$UENDP'
pg_connect.drain_timeout_ms = 3000"
  ux "mkdir -p $UD && $OB/initdb -k -U postgres -A trust -D $UD/old >/dev/null && printf '%s\n' \"$conf\" >> $UD/old/postgresql.conf
      $OB/pg_ctl -D $UD/old -l $UD/old.log -w start >/dev/null"
  uq "create extension pg_connect" >/dev/null
  UPUB=$(uq "select pg_connect_public_key()")
  podman exec $HU /bin-h/pgc-harness ctl allow-key "$UPUB" >/dev/null
  uq "select pg_connect_configure('$UAUTH', '$UVPC')" >/dev/null
  uq "select pg_connect_allow('fd20:0:ff:a::/64')" >/dev/null
  uq "select pg_connect_start()" >/dev/null
  check "PostgreSQL $OLD_MAJOR: ready" 'waitfor 30 uready'
  [[ "$UPUB" =~ ^[0-9a-f]{64}$ ]] || UPUB=missing
  peers0=$(uq "select string_agg(prefix || '=' || source, ',') from pg_connect_peers()")
  ux "$OB/pg_ctl -D $UD/old -m fast -w stop >/dev/null"
  ux "$NB/initdb -U postgres -A trust -D $UD/new >/dev/null && printf '%s\n' \"$conf\" >> $UD/new/postgresql.conf"
  a0=$(admitted $HU)
  t0=$(now)
  if ux "$NB/pg_upgrade --retain -b $OB -B $NB -d $UD/old -D $UD/new -s /tmp > $UD/upgrade.out 2>&1"; then upg=ok; else upg=failed; fi
  measure "8 pg_upgrade run (s)" "$(secs "$t0" "$(now)")"
  check "pg_upgrade succeeds" '[ $upg = ok ]'
  [ $upg = ok ] || podman exec $U tail -20 $UD/upgrade.out
  podman exec $U sh -c "cat $UD/new/pg_upgrade_output.d/*/log/pg_upgrade_server.log" > "$W/pg_upgrade_server.log" 2>/dev/null
  info "helper starts during pg_upgrade's server runs: $(grep -c 'event=child_forked' "$W/pg_upgrade_server.log"); provider sessions +$(($(admitted $HU) - a0))"
  check "pg_upgrade's own server starts run no helper" '[ $upg = ok ] && ! grep -q "event=child_forked" "$W/pg_upgrade_server.log" && [ "$(admitted $HU)" = "$a0" ]'
  t0=$(now); ux "$NB/pg_ctl -D $UD/new -l $UD/new.log -w start >/dev/null"
  waitfor 30 '[ "$(ustate)" = ready ] || [ "$(ustate)" = held ]'
  ust=$(uq "select concat_ws('/', mode, state) from pg_connect_status()")
  info "PostgreSQL $PG_MAJOR after the upgrade: $ust ($(uq "select detail from pg_connect_status()")); timeline $(uq "select timeline_id from pg_control_checkpoint()")"
  measure "8 upgraded server: start to $ust (s)" "$(secs "$t0" "$(now)")"
  check "the key and the peers survive" \
    '[ "$(uq "select pg_connect_public_key()")" = "$UPUB" ] && [ "$(uq "select string_agg(prefix || '"'='"' || source, '"','"') from pg_connect_peers()")" = "$peers0" ]'
  info "extension version: $(uq "select extversion from pg_extension where extname = 'pg_connect'"), module $(uq "select pg_connect_version()")"
  if [ "$ust" != sql/ready ]; then
    uq "select pg_connect_start()" >/dev/null
  fi
  check "the upgraded server is ready" 'waitfor 30 uready'
  podman exec $U cat $UD/new.log > "$W/upgraded.log" 2>/dev/null
  podman rm -f -v -t 5 $U >/dev/null; podman rm -f -v -t 0 $HU >/dev/null
fi

if want 9; then
  echo; echo "== 9. pg_connect.max_connections changed live"
  lim() { q $P 5432 "select memory_limit_bytes from pg_connect_resources() where not stale"; }
  expect() { echo $((64 * 1048576 + $1 * 2621440)); }
  g0=$(gen $P 5432)
  info "resources: $(q $P 5432 "select format('memory %s MiB of %s MiB, files %s/%s, goroutines %s, threads %s, sandbox %s, landlock ABI %s', memory_bytes / 1048576, memory_limit_bytes / 1048576, open_files, open_files_limit, goroutines, threads, sandbox, landlock_abi) from pg_connect_resources()")"
  check "memory limit at the default 64 sessions: $(expect 64)" '[ "$(lim)" = "$(expect 64)" ]'
  q $P 5432 "alter system set pg_connect.max_connections = 16" >/dev/null; t0=$(now); q $P 5432 "select pg_reload_conf()" >/dev/null
  check "the limit follows 16 sessions: $(expect 16)" 'waitfor 10 "[ \"\$(lim)\" = $(expect 16) ]"'
  measure "9 reload to new memory limit in a sample (s)" "$(secs "$t0" "$(now)")"
  q $P 5432 "alter system set pg_connect.max_connections = 1024" >/dev/null; q $P 5432 "select pg_reload_conf()" >/dev/null
  check "the limit follows 1024 sessions: $(expect 1024)" 'waitfor 10 "[ \"\$(lim)\" = $(expect 1024) ]"'
  q $P 5432 "alter system reset pg_connect.max_connections" >/dev/null; q $P 5432 "select pg_reload_conf()" >/dev/null
  check "and back to 64; the same helper throughout" 'waitfor 10 "[ \"\$(lim)\" = $(expect 64) ]" && [ "$(gen $P 5432)" = "$g0" ]'
fi

if want 10; then
  echo; echo "== 10. stop and start: pg_connect_stop()/pg_connect_start(), and the server (suspend, resume)"
  t0=$(now); q $P 5432 "select pg_connect_stop()" >/dev/null
  check "pg_connect_stop(): stopped, no helper" 'waitfor 20 "is $P 5432 sql/stopped && [ -z \"\$(hpid $P)\" ]"'
  measure "10 pg_connect_stop() to no helper (s)" "$(secs "$t0" "$(now)")"
  podman restart -t 20 $P >/dev/null; pg_up $P 5432; sleep 2
  check "a stopped tunnel stays stopped across a restart" '[ "$(st $P 5432)" = sql/stopped ] && [ -z "$(hpid $P)" ]'
  t0=$(now); q $P 5432 "select pg_connect_start()" >/dev/null
  check "pg_connect_start(): ready" 'waitfor 30 "ready $P 5432"'
  measure "10 pg_connect_start() to ready (s)" "$(secs "$t0" "$(now)")"
  t0=$(now); podman stop -t 30 $P >/dev/null
  measure "10 server stop (podman stop, fast shutdown with the helper's drain) (s)" "$(secs "$t0" "$(now)")"
  check "the helper drained and was reaped at shutdown" 'podman logs $P 2>&1 | tail -40 | grep -q "helper reaped on shutdown"'
  t0=$(now); podman start $P >/dev/null; pg_up $P 5432; t1=$(now)
  check "after the server start: ready" 'waitfor 60 "ready $P 5432"'
  measure "10 server start: command to accepting connections / to ready (s)" "$(secs "$t0" "$t1") / $(secs "$t0" "$(now)")"
  measure "10 server start: postmaster start to listener_ready (s)" "$(pm_to_ready $P 5432)"
  check "peers reach the primary" '[ "$(holder)" = 5432 ]'
fi

if want 11; then
  echo; echo "== 11. version skew: the 0.2.0 helper under this worker"
  if [ -f "$REL" ]; then
    mkdir -p "$W/rel" && tar -xzf "$REL" -C "$W/rel" --strip-components=2 --wildcards '*/bin/pg-connect-helper'
    podman exec -u root $P mkdir -p /usr/local/lib/pgc-0.2.0
    podman cp "$W/rel/pg-connect-helper" $P:/usr/local/lib/pgc-0.2.0/pg-connect-helper
    podman exec -u root $P sh -c 'chown root:root /usr/local/lib/pgc-0.2.0/pg-connect-helper && chmod 0755 /usr/local/lib/pgc-0.2.0/pg-connect-helper'
    info "helper: $(podman exec $P /usr/local/lib/pgc-0.2.0/pg-connect-helper --version 2>&1)"
    q $P 5432 "alter system set pg_connect.helper_path = '/usr/local/lib/pgc-0.2.0/pg-connect-helper'" >/dev/null
    podman restart -t 20 $P >/dev/null; pg_up $P 5432
    sleep 15
    podman logs $P > "$W/skew.log" 2>&1
    sed -n "$(grep -n 'database system is ready to accept connections' "$W/skew.log" | tail -1 | cut -d: -f1),\$p" "$W/skew.log" > "$W/skew-last.log"
    info "status: $(st $P 5432) ($(detail $P 5432))"
    info "ready: $(q $P 5432 "select pg_connect_ready()"); stats: $(q $P 5432 "select generation, stale, state from pg_connect_stats()")"
    info "tunnel answered by port: $(holder || echo none)"
    info "helper exits in 15 s: $(grep -c 'event=helper_exit' "$W/skew-last.log")"
    grep -E 'event=(status_unavailable|helper_exit|child_forked)|level=ERROR|unknown|config' "$W/skew-last.log" | head -8 | cut -c1-260 | sed 's/^/      /'
    check "the worker reports the mismatch: status_unavailable bad_length" 'grep -q "event=status_unavailable .*reason=bad_length" "$W/skew-last.log"'
    check "pg_connect_ready() stays false" '[ "$(q $P 5432 "select pg_connect_ready()")" = f ]'
    check "pg_connect_status() says the status was rejected" '[[ "$(detail $P 5432)" == *"rejected (bad_length)"* ]]'
    q $P 5432 "alter system reset pg_connect.helper_path" >/dev/null
    podman restart -t 20 $P >/dev/null; pg_up $P 5432
    check "back on this release's helper: ready" 'waitfor 30 "ready $P 5432"'
  else
    echo "FAIL  no 0.2.0 tarball at $REL"; fails=$((fails + 1))
  fi
fi

echo; echo "== measurements"
column -t -s $'\t' "$W/measures.tsv" 2>/dev/null || cat "$W/measures.tsv"
echo; [ $fails = 0 ] && echo "ALL LIFECYCLE CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
