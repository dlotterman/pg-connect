#!/bin/bash
# End to end: the real pg_connect extension supervises the real pg-connect-helper inside
# PostgreSQL (18, or PG_MAJOR), against the test-only masquetest harness. Local only; no Datum provider.
#   prerequisites: helper/scripts/build.sh (helper/bin), image localhost/pgc-sup-pg<N>
#   (test/supervisor/run_matrix.sh builds it). Output: test/e2e/work/e2e.out (gitignored).
# IMG selects another image. If it already holds pg-connect, as images built from the
# Containerfile do, the test uses the installed extension and helper.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
W="$ROOT/test/e2e/work"; mkdir -p "$W"; rm -f "$W"/info "$W"/grant.json "$W"/provider-ca.pem
exec > >(tee "$W/e2e.out") 2>&1
PG_MAJOR=${PG_MAJOR:-18}
PG=pgc-e2e-pg HARNESS=pgc-e2e-harness IMG=${IMG:-localhost/pgc-sup-pg$PG_MAJOR:oauth} GOIMG=docker.io/library/golang:1.27-bookworm
export PGPASSWORD=e2e
fails=0
check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fails=$((fails+1)); fi; }
down() { podman rm -f -v -t 5 $PG >/dev/null 2>&1 || true; podman rm -f -v -t 0 $HARNESS >/dev/null 2>&1 || true; }
trap down EXIT
sql() { podman exec $PG psql -X -qAt -U postgres -c "$1"; }
plog() { podman logs $PG > "$W/pg.log" 2>&1 || true; cat "$W/pg.log"; }
wait_ready() { for i in $(seq 150); do [ "$(sql 'select pg_connect_ready()' 2>/dev/null)" = t ] && return 0; sleep 0.2; done; return 1; }
gen() { sql "select generation from pg_connect_stats()"; }
tpsql() { podman exec -e PGPASSWORD=e2e -e PGCONNECT_TIMEOUT=10 $PG psql -X -qAt -v ON_ERROR_STOP=1 \
  "host=db.test hostaddr=127.0.0.1 port=$1 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/var/lib/postgresql/certs/ca.crt channel_binding=require" -c "$2"; }

down
echo "== start the masquetest harness; PostgreSQL joins its network namespace (survives PG restarts)"
podman run -d --name $HARNESS --network=none -v "$ROOT/helper/bin:/bin-h:ro" -v "$W:/work" $GOIMG \
  /bin-h/pgc-harness --ca-out /work/provider-ca.pem --grant-out /work/grant.json --info-out /work/info \
  --bridge 6432=fd20:0:ff:a::1,6433=fd20:0:ff:b::1,6434=fd20:0:ff:c::1 >/dev/null
for i in $(seq 100); do [ -s "$W/info" ] && break; sleep 0.1; done
AUTH=$(sed -n 's/^authority=//p' "$W/info"); VPC=$(sed -n 's/^vpc=//p' "$W/info"); ENDP=$(sed -n 's/^endpoint=//p' "$W/info")
printf 'fd20:0:ff:a::/64 127.0.1.17\nfd20:0:ff:b::/64 127.0.1.18\n' > "$W/policy"

echo "== start PostgreSQL $PG_MAJOR ($IMG) with pg_connect and the helper"
podman run -d --name $PG --network container:$HARNESS -e POSTGRES_PASSWORD=e2e -v "$ROOT:/repo:ro" $IMG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done; sleep 1
podman exec -u root -e PG_MAJOR="$PG_MAJOR" $PG bash -ec '
  if [ ! -e /usr/lib/postgresql/$PG_MAJOR/bin/pg-connect-helper ]; then
    rm -rf /build && mkdir /build && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /build/
    cd /build && make -s -j1 with_llvm=no HELPER=/repo/helper/bin/pg-connect-helper install >/dev/null
  fi
  d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=e2e CA" -keyout ca.key -out ca.crt 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
  printf "subjectAltName=DNS:db.test\nextendedKeyUsage=serverAuth\n" > ext.cnf
  openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out server.crt 2>/dev/null
  chown postgres:postgres *; chmod 600 server.key ca.key
  install -d -o postgres -m 0700 /var/lib/postgresql/pgc'
for f in grant.json provider-ca.pem policy; do podman cp "$W/$f" $PG:/var/lib/postgresql/pgc/$f; done
podman exec -u root $PG sh -c 'cd /var/lib/postgresql/pgc && chown postgres:postgres * && chmod 600 grant.json && chmod 644 provider-ca.pem policy'

echo "== configure: preload, GUCs, TLS, pg_hba (127.0.1.17 allowed, 127.0.1.18 rejected)"
podman exec -u postgres $PG bash -ec 'cat > $PGDATA/pg_hba.conf <<HBA
local   all all                trust
hostssl all all 127.0.1.17/32  scram-sha-256
host    all all 0.0.0.0/0      reject
HBA'
sql "alter system set shared_preload_libraries = 'pg_connect'"
for kv in "enabled=on" "helper_path='/usr/lib/postgresql/$PG_MAJOR/bin/pg-connect-helper'" "authority='$AUTH'" "endpoint='$ENDP'" "vpc='$VPC'" \
  "ca_file='/var/lib/postgresql/pgc/provider-ca.pem'" "grant_file='/var/lib/postgresql/pgc/grant.json'" \
  "policy_file='/var/lib/postgresql/pgc/policy'" "drain_timeout_ms=3000"; do sql "alter system set pg_connect.$kv"; done
sql "alter system set ssl=on"; sql "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'"
sql "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'"; sql "alter system set password_encryption='scram-sha-256'"
sql "alter user postgres password 'e2e'"
podman restart -t 20 $PG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done
sql "create extension pg_connect"

echo; echo "== 1. supervisor launches the helper; readiness and stats reach SQL"
check "pg_connect_ready() becomes true" wait_ready
sleep 1.5
sql "select state, transport, address, listener_bound, policy_rules, stale from pg_connect_stats()"
check "stats: up over h3 with an address, 2 rules, fresh" '[ "$(sql "select state||transport||(address is not null)||policy_rules||stale from pg_connect_stats()")" = "uph3true2false" ]'
plog | grep -E "lifecycle event=(child_forked|helper_entered|listener_ready)" | tail -3

echo; echo "== 2. psql through the tunnel (verify-full + SCRAM channel binding)"
check "peer A reaches the database from 127.0.1.17" '[ "$(tpsql 6432 "select inet_client_addr()")" = "127.0.1.17" ]'
check "peer B is rejected by pg_hba" '! tpsql 6433 "select 1" 2>/dev/null'
check "peer C (no policy) is refused" '! tpsql 6434 "select 1" 2>/dev/null'
sleep 1.5
sql "select sessions_accepted, refused_no_policy, bytes_peer_to_backend > 0 from pg_connect_stats()"
check "stats count the refused unknown peer" '[ "$(sql "select refused_no_policy >= 1 from pg_connect_stats()")" = t ]'

echo; echo "== 3. pg_reload_conf() without a restart: policy reload maps peer B onto 127.0.1.17"
g0=$(gen); pg0=$(sql "select policy_generation from pg_connect_stats()")
printf 'fd20:0:ff:a::/64 127.0.1.17\nfd20:0:ff:b::/64 127.0.1.17\n' > "$W/policy"
podman cp "$W/policy" $PG:/var/lib/postgresql/pgc/policy; podman exec -u root $PG chown postgres:postgres /var/lib/postgresql/pgc/policy
sql "select pg_reload_conf()" >/dev/null; sleep 2
check "policy generation advanced, helper not restarted" '[ "$(sql "select policy_generation from pg_connect_stats()")" -gt "$pg0" ] && [ "$(gen)" = "$g0" ]'
check "peer B now allowed" '[ "$(tpsql 6433 "select inet_client_addr()")" = "127.0.1.17" ]'


echo; echo "== 3b. limits change under open sessions; other settings restart only the helper"
podman exec -d -e PGPASSWORD=e2e $PG psql -X -q "host=db.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres sslmode=require" -c "select pg_sleep(60)"
n_open() { sql "select count(*) from pg_stat_activity where client_addr = '127.0.1.17' and state = 'active'"; }
for i in $(seq 50); do [ "$(n_open)" = 1 ] && break; sleep 0.2; done
sql "alter system set pg_connect.max_connections = 1"; sql "select pg_reload_conf()" >/dev/null; sleep 1.5
check "the open session survives the lower limit, same helper" '[ "$(n_open)" = 1 ] && [ "$(gen)" = "$g0" ]'
check "a second session is refused" '! tpsql 6433 "select 1" 2>/dev/null'
sql "alter system reset pg_connect.max_connections"; sql "select pg_reload_conf()" >/dev/null; sleep 1.5
check "a second session is admitted again" '[ "$(tpsql 6433 "select 1")" = 1 ]'
started=$(sql "select pg_postmaster_start_time()")
sql "alter system set pg_connect.http = 'h2'"; sql "select pg_reload_conf()" >/dev/null; sleep 4
check "ready again over h2 with a new helper" 'wait_ready && sleep 1.5 && [ "$(sql "select transport from pg_connect_stats()")" = h2 ] && [ "$(gen)" -gt "$g0" ]'
check "PostgreSQL did not restart" '[ "$(sql "select pg_postmaster_start_time()")" = "$started" ]'
check "psql works over h2" '[ "$(tpsql 6432 "select 1")" = 1 ]'
sql "alter system reset pg_connect.http"; sql "select pg_reload_conf()" >/dev/null; sleep 4
check "back on h3" 'wait_ready && sleep 1.5 && [ "$(sql "select transport from pg_connect_stats()")" = h3 ]'
g0=$(gen)

if [ "${BENCHMARK:-0}" = 1 ]; then
  echo; echo "== optional local performance checks"
  # Allow a direct TLS baseline only in this disposable benchmark cluster.
  podman exec -u postgres "$PG" sh -ec 'sed -i "1i hostssl postgres postgres 127.0.0.1/32 scram-sha-256" "$PGDATA/pg_hba.conf"'
  sql "select pg_reload_conf()" >/dev/null
  podman exec -u postgres -e PGPASSWORD "$PG" python3 -I -u /repo/test/e2e/bench.py
fi

echo; echo "== 4. helper killed with SIGKILL: supervisor restarts it, new generation"
hpid=$(podman exec $PG pgrep -f pg-connect-helper); podman exec -u root $PG kill -9 "$hpid"
sleep 0.5; check "readiness returns after restart" wait_ready
check "generation increased" '[ "$(gen)" -gt "$g0" ]'
plog | grep -E "helper_exit .*signal=9" | tail -1
check "psql works after restart" '[ "$(tpsql 6432 "select 1")" = 1 ]'

echo; echo "== 5. SIGINT to the supervisor restarts the helper"
g1=$(gen); wpid=$(podman exec $PG pgrep -f "pg_connect supervisor"); podman exec -u root $PG kill -INT "$wpid"
sleep 0.5; check "ready again after SIGINT" wait_ready
check "generation increased after SIGINT" '[ "$(gen)" -gt "$g1" ]'

echo; echo "== 6. provider ends the session: helper reconnects, no restart"
g2=$(gen); r0=$(sql "select reconnects from pg_connect_stats()")
podman exec $HARNESS /bin-h/pgc-harness ctl end-session >/dev/null; sleep 4
check "same generation, reconnects +1, state up" '[ "$(gen)" = "$g2" ] && [ "$(sql "select reconnects from pg_connect_stats()")" -gt "$r0" ] && [ "$(sql "select state from pg_connect_stats()")" = up ]'

echo; echo "== 7. server shutdown drains and reaps the helper"
podman stop -t 20 $PG >/dev/null
# Only the lines after the last shutdown request: an earlier helper restart also exits 0.
plog >/dev/null
sed -n "$(grep -n "received fast shutdown request" "$W/pg.log" | tail -1 | cut -d: -f1),\$p" "$W/pg.log" > "$W/shutdown.log"
grep -E "helper_stopping|helper_exit|helper reaped|database system is shut down" "$W/shutdown.log" || true
check "helper exited 0 (clean stop) and was reaped" 'grep -q "helper_exit .*exit_code=0" "$W/shutdown.log" && grep -q "helper reaped on shutdown" "$W/shutdown.log"'
check "PostgreSQL shut down cleanly" 'grep -q "database system is shut down" "$W/shutdown.log"'

echo; echo "== 8. SQL setup: no files, settings from the pg_connect functions"
podman start $PG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done
for k in authority vpc grant_file policy_file helper_path; do sql "alter system reset pg_connect.$k"; done
podman restart -t 20 $PG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done
st() { sql "select concat_ws('/', mode, state) from pg_connect_status()"; }
for i in $(seq 25); do [ "$(st)" = sql/not_configured ] && break; sleep 0.2; done
check "status: sql mode, not configured" '[ "$(st)" = sql/not_configured ]'
pub=$(sql "select pg_connect_public_key()")
check "the helper next to postgres made a key" '[[ "$pub" =~ ^[0-9a-f]{64}$ ]]'
podman exec $HARNESS /bin-h/pgc-harness ctl allow-key "$pub" >/dev/null
sql "select pg_connect_configure('$AUTH', '$VPC')" >/dev/null
check "peer A gets 127.0.1.17" '[ "$(sql "select pg_connect_allow('"'"'fd20:0:ff:a::/64'"'"')")" = 127.0.1.17 ]'
sql "select pg_connect_start()" >/dev/null
check "ready with the key from SQL" wait_ready
check "status: sql/ready" '[ "$(st)" = sql/ready ]'
check "peer A reaches the database over a dck1 key" '[ "$(tpsql 6432 "select inet_client_addr()")" = "127.0.1.17" ]'
# The TLS check, against real libpq: opts replace the TLS options of tpsql. A refused
# psql exits non-zero, so grep reads its output, not a pipe (pipefail).
cpsql() { podman exec -e PGPASSWORD=e2e -e PGCONNECT_TIMEOUT=10 $PG psql -X -qAt \
  "host=db.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres $1" -c "$2" 2>&1; }
g_tls=$(gen)
check "require_tls: a session without TLS is refused with the helper's error" \
  'grep -q "pg-connect accepts only encrypted connections" <<<"$(cpsql "sslmode=disable" "select 1")"'
check "require_tls: sslmode=prefer gets TLS" '[ "$(cpsql "sslmode=prefer" "select ssl from pg_stat_ssl where pid = pg_backend_pid()")" = t ]'
check "require_tls: direct TLS (sslnegotiation=direct) passes" \
  '[ "$(cpsql "sslmode=require sslnegotiation=direct" "select ssl from pg_stat_ssl where pid = pg_backend_pid()")" = t ]'
sql "select pg_connect_configure(require_tls => false)" >/dev/null; sleep 1
check "require_tls => false: clear text reaches pg_hba.conf, same helper" \
  'grep -q "no encryption" <<<"$(cpsql "sslmode=disable" "select 1")" && [ "$(gen)" = "$g_tls" ]'
# A session admitted with the check off wasn't looked at, even with TLS: turning the
# check on closes it. The backend sees the client gone at its next connection check.
podman exec -d -e PGPASSWORD=e2e $PG psql -X -q "host=db.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres sslmode=require application_name=unchecked options=-cclient_connection_check_interval=200" -c "select pg_sleep(60)"
n_unchecked() { sql "select count(*) from pg_stat_activity where application_name = 'unchecked'"; }
for i in $(seq 50); do [ "$(n_unchecked)" = 1 ] && break; sleep 0.2; done
sql "select pg_connect_configure(require_tls => true)" >/dev/null; sleep 1
check "require_tls => true closes the session admitted without the check" \
  'for i in $(seq 50); do [ "$(n_unchecked)" = 0 ] && break; sleep 0.2; done; [ "$(n_unchecked)" = 0 ] && [ "$(gen)" = "$g_tls" ]'
check "require_tls => true: refused again" 'grep -q "pg-connect accepts only encrypted connections" <<<"$(cpsql "sslmode=disable" "select 1")"'
check "peer B (not allowed yet) is refused" '! tpsql 6433 "select 1" 2>/dev/null'
g3=$(gen)
sql "select pg_connect_allow('fd20:0:ff:b::/64', '127.0.1.17')" >/dev/null; sleep 1
check "pg_connect_allow() admits peer B without a new helper" '[ "$(tpsql 6433 "select inet_client_addr()")" = "127.0.1.17" ] && [ "$(gen)" = "$g3" ]'
sql "select pg_connect_deny('fd20:0:ff:b::/64')" >/dev/null; sleep 1
check "pg_connect_deny() refuses peer B again, same helper" '! tpsql 6433 "select 1" 2>/dev/null && [ "$(gen)" = "$g3" ]'
new=$(sql "select pg_connect_rotate_key()")
sleep 1; check "a new key alone changes nothing" '[ "$(gen)" = "$g3" ] && [ "$new" != "$pub" ]'
podman exec $HARNESS /bin-h/pgc-harness ctl allow-key "$new" >/dev/null
sql "select pg_connect_rotate_key(true)" >/dev/null; sleep 0.5
check "the switch starts a helper with the new key" 'wait_ready && [ "$(gen)" -gt "$g3" ] && [ "$(tpsql 6432 "select 1")" = 1 ]'
check "the old helper got a quick drain" 'plog | grep -q "helper_stopping .*signal=INT timeout_ms=3000"'
sql "select pg_connect_stop()" >/dev/null; sleep 1
check "pg_connect_stop() stops the tunnel" '[ "$(st)" = sql/stopped ] && ! podman exec $PG pgrep -f pg-connect-helper >/dev/null'
seed=$(sql "select private_key from pgconnect.settings")
plog >/dev/null
check "device key absent from server log" '[ ${#seed} = 64 ] && ! grep -qF "$seed" "$W/pg.log"'

echo; echo "== secrets: no grant token in the PostgreSQL log"
tok=$(python3 -I -c "import json,sys;print(json.load(open(sys.argv[1]))['credential'])" "$W/grant.json")
plog >/dev/null
check "grant token absent from server log" '! grep -qF "$tok" "$W/pg.log"'
echo; [ $fails = 0 ] && echo "ALL E2E CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
