#!/bin/bash
# Soak test: a day of light, patterned load through the tunnel against the local test
# provider, with the helper sampled every 5 seconds. See test/soak/README.md.
#
#   test/soak/run.sh                                   # 24 hours, 60-minute cycles
#   SOAK_HOURS=1 SOAK_CYCLE_MINUTES=15 test/soak/run.sh  # a quick rehearsal
#
# Prerequisites: helper/scripts/build.sh (helper/bin) and the image localhost/pgc-sup-pg<N>:oauth
# (test/supervisor/run_matrix.sh builds it). Output: test/soak/work/<run>/ (ignored), with
# report.html and summary.json at the end. Run it detached for long runs:
#   nohup setsid test/soak/run.sh > /dev/null 2>&1 &
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
RUN=${SOAK_RUN:-$(date -u +%Y%m%dT%H%M%SZ)}
W="$ROOT/test/soak/work/$RUN"; mkdir -p "$W"; ln -sfn "$RUN" "$ROOT/test/soak/work/latest"
exec > >(tee -a "$W/run.log") 2>&1
export SOAK_HOURS=${SOAK_HOURS:-24} SOAK_CYCLE_MINUTES=${SOAK_CYCLE_MINUTES:-60}
PG_MAJOR=${PG_MAJOR:-18}
PG=pgc-soak-pg HARNESS=pgc-soak-harness IMG=${IMG:-localhost/pgc-sup-pg$PG_MAJOR:oauth} GOIMG=docker.io/library/golang:1.27-bookworm
down() {
  podman logs $PG > "$W/pg.log" 2>&1 || true
  podman logs $HARNESS > "$W/harness.log" 2>&1 || true
  if [ "${KEEP:-0}" != 1 ]; then
    podman rm -f -v -t 5 $PG >/dev/null 2>&1 || true; podman rm -f -v -t 0 $HARNESS >/dev/null 2>&1 || true
  fi
}
sql() { podman exec $PG psql -X -qAt -U postgres -v ON_ERROR_STOP=1 -c "$1"; }
ready() { for i in $(seq 300); do [ "$(sql 'select pg_connect_ready()' 2>/dev/null)" = t ] && return 0; sleep 0.2; done; return 1; }
pg_up() { for i in $(seq 120); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && return 0; sleep 0.5; done; return 1; }

podman rm -f -v -t 0 $PG $HARNESS >/dev/null 2>&1 || true
trap down EXIT
echo "== $(date -u +%FT%TZ) soak $RUN: $SOAK_HOURS h, $SOAK_CYCLE_MINUTES-minute cycles, PostgreSQL $PG_MAJOR"
echo "== the test provider, with peers A, B and C (allowed) and D (no rule)"
podman run -d --name $HARNESS --network=none -v "$ROOT/helper/bin:/bin-h:ro" -v "$W:/work" $GOIMG \
  /bin-h/pgc-harness --ca-out /work/provider-ca.pem --info-out /work/info \
  --bridge 6432=fd20:0:ff:a::1,6433=fd20:0:ff:b::1,6434=fd20:0:ff:c::1,6435=fd20:0:ff:d::1 >/dev/null
for i in $(seq 100); do [ -s "$W/info" ] && break; sleep 0.1; done
AUTH=$(sed -n 's/^authority=//p' "$W/info"); VPC=$(sed -n 's/^vpc=//p' "$W/info"); ENDP=$(sed -n 's/^endpoint=//p' "$W/info")

echo "== PostgreSQL $PG_MAJOR with pg_connect, set up from SQL"
# SYS_PTRACE lets the soak read the helper's descriptors from outside, to check what it
# reports about itself. It changes nothing for the helper.
podman run -d --name $PG --cap-add SYS_PTRACE --network container:$HARNESS -e POSTGRES_PASSWORD=soak \
  -v "$ROOT:/repo:ro" -v "$W:/work" $IMG >/dev/null
pg_up
podman exec -u root -e PG_MAJOR="$PG_MAJOR" $PG bash -ec '
  if [ ! -e /usr/lib/postgresql/$PG_MAJOR/bin/pg-connect-helper ]; then
    rm -rf /build && mkdir /build && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /build/
    cd /build && make -s -j1 with_llvm=no HELPER=/repo/helper/bin/pg-connect-helper install >/dev/null
  fi
  d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 30 -subj "/CN=soak CA" -keyout ca.key -out ca.crt 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
  printf "subjectAltName=DNS:db.test\nextendedKeyUsage=serverAuth\n" > ext.cnf
  openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 30 -extfile ext.cnf -out server.crt 2>/dev/null
  chown postgres:postgres *; chmod 600 server.key ca.key; chmod 644 ca.crt
  install -d -o postgres -m 0700 /var/lib/postgresql/pgc
  install -o postgres -m 0644 /work/provider-ca.pem /var/lib/postgresql/pgc/provider-ca.pem'
podman exec -u postgres $PG bash -ec 'cat > $PGDATA/pg_hba.conf <<HBA
local   all all                trust
hostssl all all 127.0.1.0/24   scram-sha-256
host    all all 0.0.0.0/0      reject
HBA'
sql "alter system set shared_preload_libraries = 'pg_connect'"
for kv in "ca_file='/var/lib/postgresql/pgc/provider-ca.pem'" "endpoint='$ENDP'" "max_connections=48" "max_connections_per_peer=32" \
  "drain_timeout_ms=3000"; do sql "alter system set pg_connect.$kv"; done
sql "alter system set max_connections = 150"
sql "alter system set ssl=on"; sql "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'"
sql "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'"; sql "alter system set password_encryption='scram-sha-256'"
podman restart -t 20 $PG >/dev/null; pg_up
sql "create extension pg_connect"
sql "create role bench login password 'soak'"; sql "create database bench owner bench"
podman exec -u postgres $PG pgbench -q -i -s 10 -U bench bench >/dev/null 2>&1

pub=$(sql "select pg_connect_public_key()")
podman exec $HARNESS /bin-h/pgc-harness ctl allow-key "$pub" >/dev/null
sql "select pg_connect_configure('$AUTH', '$VPC')" >/dev/null
sql "select pg_connect_allow('fd20:0:ff:a::/64', '127.0.1.17')" >/dev/null
sql "select pg_connect_allow('fd20:0:ff:b::/64', '127.0.1.18')" >/dev/null
sql "select pg_connect_allow('fd20:0:ff:c::/64', '127.0.1.19')" >/dev/null
sql "select pg_connect_start()" >/dev/null
ready || { echo "the tunnel did not come up"; exit 1; }
sleep 2
sql "select state, transport, sandbox, memory_limit_bytes from pg_connect_stats(), pg_connect_resources()"

echo "== $(date -u +%FT%TZ) load starts; the scheduler logs to $W/soak.out"
podman exec -d -u root -e SOAK_HOURS -e SOAK_CYCLE_MINUTES -e SOAK_WORK=/work $PG \
  sh -c 'python3 -I -u /repo/test/soak/soak.py > /work/soak.out 2>&1'

# Relay what only the host can do. Freezing the provider stops its processes, as a
# live migration or a network that drops everything would. The cgroup freezer isn't
# available to rootless containers everywhere, so this stops the process itself.
mkdir -p "$W/requests"
hpid=$(podman inspect --format '{{.State.Pid}}' $HARNESS)
deadline=$(( $(date +%s) + $(python3 -c "print(int(float('$SOAK_HOURS') * 3600) + 1800)") ))
while [ ! -e "$W/done" ]; do
  for req in "$W"/requests/*.req; do
    [ -e "$req" ] || continue
    read -r action secs < "$req"; mv "$req" "$req.done"
    if [ "$action" = freeze ]; then
      echo "$(date -u +%FT%TZ) freeze the provider for ${secs}s"
      kill -STOP "$hpid"; sleep "$secs"; kill -CONT "$hpid"
    fi
  done
  if ! podman container exists $PG || [ "$(podman inspect --format '{{.State.Running}}' $PG)" != true ]; then
    echo "PostgreSQL container stopped"; break
  fi
  [ "$(date +%s)" -lt "$deadline" ] || { echo "the scheduler did not finish in time"; break; }
  sleep 1
done
kill -CONT "$hpid" 2>/dev/null || true
echo "== $(date -u +%FT%TZ) load done; writing the report"
down; trap - EXIT
python3 -I "$ROOT/test/soak/report.py" "$W"
