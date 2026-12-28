#!/bin/bash
# End to end, UNDER THE SUPERVISOR: address re-assignment mid-session (in-place).
# The real pg_connect extension (built from a snapshot copy of the tree) supervises the real helper
# inside PostgreSQL 18; the harness (helper/test/addr-harness) is the provider + remote client stack.
#   prerequisites: helper/scripts/addr-build.sh, image localhost/pgc-sup-pg18
#   env: E2E_CCCI=500ms|0   server client_connection_check_interval (default 500ms)
#        E2E_PEERKA=3:2:3|0 keepalive of the modelled remote client's TCP (idle:interval:count seconds; default 3:2:3)
# Output: helper/work/addr/out/e2e-assign.out
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
A="$ROOT/helper/work/addr"; BIN="$A/bin"; OUT="$A/out"; W="$A/run-e2e-assign"; mkdir -p "$OUT"; rm -rf "$W"; mkdir -p "$W"
SNAP="$A/snap-ext"; rm -rf "$SNAP"; mkdir -p "$SNAP"; cp -r "$ROOT/Makefile" "$ROOT/pg_connect.control" "$ROOT/src" "$ROOT/sql" "$SNAP/"   # a copy: src/ is owned by another agent
exec > >(tee "$OUT/e2e-assign.out") 2>&1
PG=pgc-addr-e2e-pg HARNESS=pgc-addr-e2e-harness IMG=localhost/pgc-sup-pg18 GOIMG=docker.io/library/golang:1.27-bookworm
ROW=$(head -c 2000 /dev/zero | tr "\0" x)
CCCI=${E2E_CCCI:-500ms}; PEERKA=${E2E_PEERKA:-3:2:3}
export PGPASSWORD=e2e
down() { podman rm -f -v -t 0 pgc-addr-e2e-cli >/dev/null 2>&1 || true; podman rm -f -v -t 5 $PG >/dev/null 2>&1 || true; podman rm -f -v -t 0 $HARNESS >/dev/null 2>&1 || true; }
CLI=pgc-addr-e2e-cli
trap down EXIT
: > "$W/events.log"
now() { date +%s.%N; }
epoch() { date -d "$1" +%s.%N; }
sql() { podman exec $PG psql -X -qAt -U postgres -c "$1"; }
fails=0; check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fails=$((fails+1)); fi; }
conn() { echo "host=db.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/var/lib/postgresql/certs/ca.crt channel_binding=require connect_timeout=10"; }
ev() { echo "$(now) $*" >> "$W/events.log"; }
snapshot='select generation, pg_connect_ready() as ready, state||'"'/'"'||transport as st, address, listener_bound as bound, sessions_open as open, sessions_accepted as acc, sessions_closed_address_change as closed_addr, reconnects, tunnel_packets_dropped as dropped, stale from pg_connect_stats()'

down
echo "### e2e (supervised) address change; server client_connection_check_interval=$CCCI; modelled client TCP keepalive=$PEERKA   $(date -u +%FT%TZ)"
sha256sum "$BIN/pg-connect-helper" "$BIN/pgc-addr-harness" | sed 's/^\(.\{16\}\).*bin\//\1.. /'
podman run -d --name $HARNESS --network=none -v "$BIN:/bin-h:ro" -v "$W:/work" $GOIMG \
  /bin-h/pgc-addr-harness --ca-out /work/provider-ca.pem --grant-out /work/grant.json --info-out /work/info \
  --bridge 6432=fd20:0:ff:a::1 >/dev/null
for i in $(seq 100); do [ -s "$W/info" ] && break; sleep 0.1; done
AUTH=$(sed -n 's/^authority=//p' "$W/info"); VPC=$(sed -n 's/^vpc=//p' "$W/info"); ENDP=$(sed -n 's/^endpoint=//p' "$W/info")
printf 'fd20:0:ff:a::/64 127.0.1.17\n' > "$W/policy"
ctl() { podman exec $HARNESS /bin-h/pgc-addr-harness ctl "$@"; }

podman run -d --name $PG --network container:$HARNESS -e POSTGRES_PASSWORD=e2e -v "$SNAP:/repo:ro" -v "$BIN:/helper-bin:ro" $IMG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done; sleep 1
podman exec -u root $PG bash -ec '
  rm -rf /build && mkdir /build && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /build/
  cd /build && make -s -j1 PG_OAUTH=no with_llvm=no >/dev/null && make -s PG_OAUTH=no with_llvm=no install >/dev/null
  install -d -o root -m 0755 /usr/local/lib/pg-connect
  install -o root -m 0755 /helper-bin/pg-connect-helper /usr/local/lib/pg-connect/pg-connect-helper
  d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=e2e CA" -keyout ca.key -out ca.crt 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
  printf "subjectAltName=DNS:db.test\nextendedKeyUsage=serverAuth\n" > ext.cnf
  openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out server.crt 2>/dev/null
  chown postgres:postgres *; chmod 600 server.key ca.key
  install -d -o postgres -m 0700 /var/lib/postgresql/pgc' || { echo "FAIL: extension build/install failed (snapshot of src/ may be mid-edit)"; exit 1; }
for f in grant.json provider-ca.pem policy; do podman cp "$W/$f" $PG:/var/lib/postgresql/pgc/$f; done
podman exec -u root $PG sh -c 'cd /var/lib/postgresql/pgc && chown postgres:postgres * && chmod 600 grant.json && chmod 644 provider-ca.pem policy'
podman exec -u postgres $PG bash -ec 'cat > $PGDATA/pg_hba.conf <<HBA
local   all all                trust
hostssl all all 127.0.1.17/32  scram-sha-256
host    all all 0.0.0.0/0      reject
HBA'
sql "alter system set shared_preload_libraries = 'pg_connect'" >/dev/null
for kv in "enabled=on" "helper_path='/usr/local/lib/pg-connect/pg-connect-helper'" "authority='$AUTH'" "endpoint='$ENDP'" "vpc='$VPC'" \
  "ca_file='/var/lib/postgresql/pgc/provider-ca.pem'" "grant_file='/var/lib/postgresql/pgc/grant.json'" \
  "policy_file='/var/lib/postgresql/pgc/policy'" "drain_timeout_ms=3000" "keepalive_ms=5000" "max_connections_per_peer=16"; do sql "alter system set pg_connect.$kv" >/dev/null; done
sql "alter system set ssl=on" >/dev/null; sql "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'" >/dev/null
sql "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'" >/dev/null; sql "alter system set password_encryption='scram-sha-256'" >/dev/null
sql "alter system set client_connection_check_interval='$CCCI'" >/dev/null
sql "alter user postgres password 'e2e'" >/dev/null
podman restart -t 20 $PG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done
sql "create extension pg_connect" >/dev/null
for i in $(seq 150); do [ "$(sql 'select pg_connect_ready()' 2>/dev/null)" = t ] && break; sleep 0.2; done
# client container (a psql killed by `timeout` inside the postgres container is reparented to the postmaster, which then crash-restarts the server)
podman run -d --name $CLI --network container:$HARNESS docker.io/library/postgres:18 sleep infinity >/dev/null
podman exec -u root $CLI mkdir -p /var/lib/postgresql/certs
podman cp $PG:/var/lib/postgresql/certs/ca.crt $W/pg-ca.crt && podman cp $W/pg-ca.crt $CLI:/var/lib/postgresql/certs/ca.crt
sleep 2
sql "create unlogged table addr_copy(t text)" >/dev/null
echo "== before: $(sql "$snapshot")   (columns: generation|ready|state/transport|address|bound|open|accepted|closed_addr|reconnects|dropped|stale)"
G0=$(sql "select generation from pg_connect_stats()"); ADDR0=$(sql "select address from pg_connect_stats()")
check "ready and up before the change" '[ "$(sql "select pg_connect_ready() and state='"'up'"' from pg_connect_stats()")" = t ]'
ctl peer-opts ka=$PEERKA uto=0 >/dev/null

PSQL=(podman exec -i -e PGPASSWORD $CLI timeout -s KILL 60 psql -X -At); C="$(conn)"
( (echo "select 'first';"; sleep 30; echo "select 'second';"; sleep 1) | "${PSQL[@]}" "$C" >"$W/c-idle.out" 2>"$W/c-idle.err"; ev "idle exit=$?" ) &
( "${PSQL[@]}" "$C" -c "copy (select g, repeat('x',100) from generate_series(1,100000000) g where pg_sleep(0.002) is not null) to stdout" >/dev/null 2>"$W/c-copyout.err"; ev "copyout-trickle exit=$?" ) &
( (echo "copy addr_copy from stdin;"; while :; do echo "$ROW"; sleep 0.2; done) | "${PSQL[@]}" "$C" >/dev/null 2>"$W/c-copyin.err"; ev "copyin-trickle exit=$?" ) &
( "${PSQL[@]}" "$C" -c "copy (select g, repeat('x',100) from generate_series(1,40000000) g) to stdout" >/dev/null 2>"$W/c-bulk.err"; ev "copyout-bulk exit=$?" ) &
# sampler: pg_connect_stats() + pg_stat_activity twice a second
( while :; do echo "$(now) $(sql "$snapshot" | tr '|' ' ') backends=$(sql "select count(*) from pg_stat_activity where client_addr='127.0.1.17' and backend_type='client backend'")"; sleep 0.4; done ) > "$W/samples.log" 2>&1 &
SAMP=$!
sleep 7
echo "== sessions up: $(sql "select sessions_open from pg_connect_stats()") helper sessions; backends=$(sql "select count(*) from pg_stat_activity where client_addr='127.0.1.17'")"
echo "== helper pid before: $(podman exec $PG pgrep -f pg-connect-helper | tr '\n' ' ')"
ctl assign fd00:0:2::/96 >/dev/null
T0=$(epoch "$(podman logs -t $HARNESS 2>&1 | grep 'ASSIGN returned' | tail -1 | cut -d' ' -f1)")
echo "T_assign (harness log) = $(date -u -d @$T0 +%T.%N | cut -c1-12)   new prefix fd00:0:2::/96"
for i in $(seq 180); do [ "$(grep -c exit= "$W/events.log")" -ge 4 ] && break; sleep 0.5; done
sleep 2; kill $SAMP 2>/dev/null; wait $SAMP 2>/dev/null
echo "--- clients (s after T_assign; 137 = still blocked at the 60 s harness timeout):"
while read -r t what; do printf '  %+.2f  %s\n' "$(awk -v a=$t -v b=$T0 'BEGIN{print a-b}')" "$what"; done < "$W/events.log"
for f in idle copyout copyin bulk; do echo "  [$f] stderr: $(head -c 200 $W/c-$f.err | tr '\n' ' ')"; done
echo "--- modelled remote-client TCP endings (harness log):"
podman logs -t $HARNESS 2>&1 | grep 'bridge copy ended' | while read -r ts rest; do e=$(epoch "$ts"); awk -v e="$e" -v t="$T0" 'BEGIN{exit !(e>t-1)}' && printf '  %+.2f  %s\n' "$(awk -v a=$e -v b=$T0 'BEGIN{print a-b}')" "$(echo "$rest" | grep -o 'after=[^ ]* err=.*' | cut -c1-100)"; done
echo "--- pg_connect_stats() + backends, s after T_assign (generation|ready|state|address|bound|open|accepted|closed_addr|reconnects|dropped|stale):"
awk -v t="$T0" '{ts=$1; $1=""; if (ts>=t-1 && ts<=t+6) printf "  %+.1f %s\n", ts-t, $0}' "$W/samples.log" | head -24
z=$(awk -v t="$T0" '$1>=t { n=$NF; sub("backends=","",n); if (n==0) {printf "%.1f", $1-t; exit} }' "$W/samples.log")
echo "  => first sample with 0 tunnel backends: ${z:-never within the sampling window} s after T_assign"
G1=$(sql "select generation from pg_connect_stats()")
echo "--- after: $(sql "$snapshot")"
check "no helper restart: generation unchanged ($G0 -> $G1)" '[ "$G0" = "$G1" ]'
check "address changed ($ADDR0 -> $(sql "select address from pg_connect_stats()"))" '[ "$(sql "select host(address) from pg_connect_stats()")" = "fd00:0:2::1" ]'
check "sessions_closed_address_change = 4" '[ "$(sql "select sessions_closed_address_change from pg_connect_stats()")" = 4 ]'
check "reconnects still 0 (in-place, no tunnel reconnect)" '[ "$(sql "select reconnects from pg_connect_stats()")" = 0 ]'
check "readiness was true in every sample" '! awk "{print \$3}" "$W/samples.log" | grep -qv "^t$"'
check "state was up in every sample" '! awk "{print \$4}" "$W/samples.log" | grep -qv "^up/h3$"'
echo "  min/max generation in samples: $(awk '{print $2}' $W/samples.log | sort -u | tr '\n' ' ')"
check "new connection works on the new address" '[ "$(podman exec -e PGPASSWORD $PG psql -X -qAt "$(conn)" -c "select 1" 2>&1)" = 1 ]'
podman logs -t $PG > "$W/pg.log" 2>&1
echo "--- postgres server log: lifecycle events (full log: $W/pg.log)"
grep -E "pg_connect lifecycle|terminated|crash|restart" "$W/pg.log" | cut -c1-200
echo; [ $fails = 0 ] && echo "E2E ADDR CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
