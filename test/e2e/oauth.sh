#!/bin/bash
# End to end, OAuth: the real pg_connect extension supervises the real helper (tunnel via the masquetest
# harness) AND the helper's OAuth verifier; a libpq client with the bearer-token hook logs in both
# directly over loopback and THROUGH THE TUNNEL (hostssl ... oauth for the mapped source 127.0.1.17).
# Fake issuer only (no real tokens, no calls to auth.datum.net). Sibling of run.sh; leaves run.sh alone.
#   prerequisites: helper/scripts/build.sh, image localhost/pgc-sup-pg18:oauth (test/supervisor/run_matrix.sh builds it)
#   output: test/e2e/work-oauth/oauth.out (gitignored)
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
W="$ROOT/test/e2e/work-oauth"; mkdir -p "$W"; rm -f "$W"/info "$W"/grant.json "$W"/provider-ca.pem
exec > >(tee "$W/oauth.out") 2>&1
PG=pgc-oauth-e2e-pg HARNESS=pgc-oauth-e2e-harness IMG=localhost/pgc-sup-pg18:oauth GOIMG=docker.io/library/golang:1.27-bookworm
ISS=https://127.0.0.1:8443 AUD=pgc-e2e-db P=/var/lib/postgresql/pgc
fails=0
check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fails=$((fails+1)); fi; }
down() { podman rm -f -v -t 5 $PG >/dev/null 2>&1 || true; podman rm -f -v -t 0 $HARNESS >/dev/null 2>&1 || true; }
trap down EXIT
sql() { podman exec $PG psql -X -qAt -U postgres -c "$1"; }
plog() { podman logs $PG > "$W/pg.log" 2>&1 || true; }
wait_ready() { for i in $(seq 150); do [ "$(sql 'select pg_connect_ready()' 2>/dev/null)" = t ] && return 0; sleep 0.2; done; return 1; }
fake() { podman exec -u postgres $PG /repo/helper/bin/oauthfake "$@"; }
tok() { local n=$1; shift; fake mint --dir $P/issuer --issuer $ISS --aud $AUD --out $P/tok/$n "$@"; }
ci() { echo "host=db.test hostaddr=127.0.0.1 port=$2 user=$1 dbname=postgres sslmode=verify-full sslrootcert=$P/../certs/ca.crt oauth_issuer=$ISS oauth_client_id=pgc-e2e connect_timeout=20"; }
login() { podman exec $PG /usr/local/bin/oauth-client "$(ci "$1" "$2")" "$P/tok/$3" ${4:+"$4"} 2>/dev/null || true; }

down
echo "== harness (masquetest provider + peer netstack); PostgreSQL joins its network namespace"
podman run -d --name $HARNESS --network=none -v "$ROOT/helper/bin:/bin-h:ro" -v "$W:/work" $GOIMG \
  /bin-h/pgc-harness --ca-out /work/provider-ca.pem --grant-out /work/grant.json --info-out /work/info \
  --bridge 6432=fd20:0:ff:a::1,6433=fd20:0:ff:b::1 >/dev/null
for i in $(seq 100); do [ -s "$W/info" ] && break; sleep 0.1; done
AUTH=$(sed -n 's/^authority=//p' "$W/info"); VPC=$(sed -n 's/^vpc=//p' "$W/info"); ENDP=$(sed -n 's/^endpoint=//p' "$W/info")
printf 'fd20:0:ff:a::/64 127.0.1.17\nfd20:0:ff:b::/64 127.0.1.18\n' > "$W/policy"

echo "== PostgreSQL 18: build and install pg_connect + pg_connect_oauth, helper, test client, certs"
podman run -d --name $PG --network container:$HARNESS -e POSTGRES_PASSWORD=e2e -v "$ROOT:/repo:ro" $IMG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done; sleep 1
podman exec -u root $PG bash -ec '
  rm -rf /build && mkdir /build && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /build/
  cd /build && make -s -j1 with_llvm=no >/dev/null && make -s with_llvm=no install >/dev/null
  gcc -O2 -Wall -Wextra -Werror -o /usr/local/bin/oauth-client /repo/test/oauth/client.c -I$(pg_config --includedir) -lpq
  install -d -o root -m 0755 /usr/local/lib/pg-connect
  install -o root -m 0755 /repo/helper/bin/pg-connect-helper /usr/local/lib/pg-connect/pg-connect-helper
  d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=e2e CA" -keyout ca.key -out ca.crt 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
  printf "subjectAltName=DNS:db.test\nextendedKeyUsage=serverAuth\n" > ext.cnf
  openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out server.crt 2>/dev/null
  chown postgres:postgres *; chmod 600 server.key ca.key
  install -d -o postgres -m 0700 /var/lib/postgresql/pgc /var/lib/postgresql/pgc/issuer /var/lib/postgresql/pgc/tok'
for f in grant.json provider-ca.pem policy; do podman cp "$W/$f" $PG:$P/$f; done
podman exec -u root $PG sh -c "cd $P && chown postgres:postgres grant.json provider-ca.pem policy && chmod 600 grant.json && chmod 644 provider-ca.pem policy"

echo "== configure: preload, tunnel GUCs, OAuth GUCs, TLS, pg_hba, pg_ident"
podman exec -u postgres $PG bash -ec 'cat > $PGDATA/pg_hba.conf <<HBA
local   all all trust
hostssl all all 127.0.1.17/32 oauth issuer="'$ISS'" scope="openid email" validator=pg_connect_oauth map=datum
hostssl all all 127.0.0.1/32  oauth issuer="'$ISS'" scope="openid email" validator=pg_connect_oauth map=datum
host    all all 0.0.0.0/0     reject
HBA
printf "datum alice@example.test alice\ndatum bob@example.test bob\n" > $PGDATA/pg_ident.conf'
sql "alter system set shared_preload_libraries = 'pg_connect'"
sql "alter system set oauth_validator_libraries = 'pg_connect_oauth'"
for kv in "enabled=on" "helper_path='/usr/local/lib/pg-connect/pg-connect-helper'" "authority='$AUTH'" "endpoint='$ENDP'" "vpc='$VPC'" \
  "ca_file='$P/provider-ca.pem'" "grant_file='$P/grant.json'" "policy_file='$P/policy'" "drain_timeout_ms=3000" \
  "oauth_issuer='$ISS'" "oauth_audience='$AUD'" "oauth_ca_file='$P/issuer-ca.pem'"; do sql "alter system set pg_connect.$kv"; done
sql "alter system set ssl=on"; sql "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'"
sql "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'"
podman restart -t 20 $PG >/dev/null
for i in $(seq 60); do podman exec $PG pg_isready -q -U postgres 2>/dev/null && break; sleep 0.5; done
sql "create extension pg_connect"; sql "create role alice login"; sql "create role bob login"
echo "== fake issuer inside the PostgreSQL container (loopback), keys; SIGINT makes the supervisor restart the helper so it reads the issuer CA"
podman exec -d -u postgres $PG sh -c "exec /repo/helper/bin/oauthfake serve --listen 127.0.0.1:8443 --issuer $ISS --dir $P/issuer --ca-out $P/issuer-ca.pem >$P/issuer.log 2>&1"
for i in $(seq 50); do podman exec $PG test -s $P/issuer-ca.pem && break; sleep 0.1; done
fake newkey --dir $P/issuer --kid rs1 --alg RS256; fake newkey --dir $P/issuer --kid es1 --alg ES256

podman exec -u root $PG kill -INT "$(podman exec $PG pgrep -f 'pg_connect supervisor')"; sleep 1

echo; echo "== 1. supervisor starts the helper; tunnel and verifier come up together"
check "pg_connect_ready() becomes true" wait_ready
SOCK=$(sql "show data_directory")/pg_connect_oauth.sock
check "the verifier socket exists under \$PGDATA, mode 600, owned by postgres" '[ "$(podman exec $PG stat -c "%a %U" $SOCK)" = "600 postgres" ]'
# Settings, OAuth ones included, travel over fd 4; the command line has only descriptors.
check "helper argv carries no settings" 'a=$(podman exec $PG sh -c "tr \\\\0 \" \" < /proc/\$(pgrep -x -o pg-connect-help)/cmdline"); [[ "$a" == *" pgc-supervised-v2 --status-fd 3 --config-fd 4 " && "$a" != *--oauth* ]]'
tok alice-rs --key rs1 --claims '{"email":"alice@example.test"}'
tok bob-es --key es1 --claims '{"email":"bob@example.test"}'
tok bad --key rs1 --tamper
tok wrongaud --key rs1 --claims '{"aud":"datumctl-client-id"}'

echo; echo "== 2. OAuth login directly over loopback (127.0.0.1:5432)"
out=$(login alice 5432 alice-rs); echo "  $out"
check "direct: alice (RS256) connected, method oauth" 'echo "$out" | grep -q "CONNECTED role=alice system_user=oauth:alice@example.test"'

echo; echo "== 3. OAuth login THROUGH THE TUNNEL (bridge 6432 -> gVPC -> helper -> backend from 127.0.1.17)"
out=$(login alice 6432 alice-rs "select inet_client_addr()::text, system_user::text"); echo "  $out"
check "tunnel: alice connected (client address seen by PostgreSQL is the mapped source 127.0.1.17)" 'echo "$out" | grep -q "127.0.1.17/32\|127.0.1.17"'
out=$(login bob 6432 bob-es); echo "  $out"
check "tunnel: bob (ES256) connected as bob" 'echo "$out" | grep -q "CONNECTED role=bob system_user=oauth:bob@example.test"'
out=$(login alice 6432 bad); check "tunnel: tampered token refused" '! echo "$out" | grep -q CONNECTED'
out=$(login alice 6432 wrongaud); check "tunnel: wrong audience refused" '! echo "$out" | grep -q CONNECTED'
out=$(login bob 6432 alice-rs); check "tunnel: alice's token cannot become role bob (pg_ident)" '! echo "$out" | grep -q CONNECTED'
plog
check "PG log: rejection reasons logged" 'grep -q "reason=bad_signature" $W/pg.log && grep -q "reason=audience_mismatch" $W/pg.log'

echo; echo "== 4. helper SIGKILLed: supervisor restarts it, stale socket replaced, logins work again"
hpid=$(podman exec $PG pgrep -f "pg-connect-helper pgc"); podman exec -u root $PG kill -9 "$hpid"
sleep 0.5; check "readiness returns after restart" wait_ready
out=$(login alice 5432 alice-rs); check "direct login works after the helper restart" 'echo "$out" | grep -q "CONNECTED role=alice"'
out=$(login alice 6432 alice-rs); check "tunnel login works after the helper restart" 'echo "$out" | grep -q "CONNECTED role=alice"'

echo; echo "== 5. helper gone (SIGSTOP'd, never answers): fail closed within oauth_timeout_ms"
podman exec -u root $PG kill -STOP "$(podman exec $PG pgrep -f 'pg-connect-helper pgc' | head -1)"
s=$(date +%s%N); out=$(login alice 5432 alice-rs); ms=$(( ($(date +%s%N)-s)/1000000 ))
echo "  refused after ${ms} ms: ${out:0:80}"
check "stalled helper: login refused within 2000 ms + margin" '! echo "$out" | grep -q CONNECTED && [ $ms -ge 1900 ] && [ $ms -lt 3500 ]'
podman exec -u root $PG kill -CONT "$(podman exec $PG pgrep -f 'pg-connect-helper pgc' | head -1)"
sleep 1
out=$(login alice 5432 alice-rs); check "after SIGCONT the login works again" 'echo "$out" | grep -q "CONNECTED role=alice"'

rm -rf "$W/tok"; podman cp $PG:$P/tok "$W/tok"
echo; echo "== 6. shutdown removes the socket; no token in the log"
podman exec -u postgres $PG sh -c "pg_ctl stop -m fast -D \$PGDATA" >/dev/null 2>&1 || true
sleep 3; plog
check "helper exits 0 on clean stop (it unlinks its socket on exit: unit-tested, not asserted here)" 'grep -q "helper_exit .*exit_code=0" $W/pg.log'
leak=0
for t in alice-rs bob-es bad wrongaud; do
  s=$(cut -d. -f3 "$W/tok/$t"); m=$(cut -d. -f2 "$W/tok/$t")
  grep -qF "$s" "$W/pg.log" && leak=1; grep -qF "$m" "$W/pg.log" && leak=1
done
check "no token signature or payload in the PostgreSQL/helper log" '[ $leak = 0 ]'
echo; [ $fails = 0 ] && echo "ALL OAUTH E2E CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
