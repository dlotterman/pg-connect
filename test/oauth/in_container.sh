#!/bin/bash
# Runs inside the pgc-oauth-pg<N> container (see run.sh): the pg_connect_oauth validator against the
# real helper (`oauth-serve`) and the fake issuer, through a real PostgreSQL 18/19 and a libpq client
# with the bearer-token hook. No network: the fake issuer listens on 127.0.0.1 inside the container.
#   usage: in_container.sh MAJOR
set -u
MAJOR=$1
W=/w; OUTDIR=/work; R=/repo; B=/bin-h
mkdir -p $W && chmod 1777 $W   # container-local: the /work bind mount cannot chown
trap 'cp -r $W/*.log $W/tok $OUTDIR/ 2>/dev/null' EXIT
PGD=/pgdata/d
ISS=https://127.0.0.1:8443
AUD=pgc-test-db
SOCK=$PGD/pg_connect_oauth.sock
export PATH=/usr/lib/postgresql/$MAJOR/bin:$PATH
fails=0; passes=0
check() { # description, shell condition
  if eval "$2"; then echo "PASS  $1"; passes=$((passes+1)); else echo "FAIL  $1"; fails=$((fails+1)); fi
}
pgu() { runuser -u postgres -- "$@"; }
section() { echo; echo "=== $* ==="; }
mark() { sleep 0.15; LOGMARK=$(stat -c %s $W/pg.log); }
newlog() { sleep 0.15; tail -c +$((LOGMARK+1)) $W/pg.log; }
ci() { echo "host=db.test hostaddr=127.0.0.1 port=5432 user=$1 dbname=postgres sslmode=verify-full sslrootcert=$W/pgca.crt oauth_issuer=$ISS oauth_client_id=pgc-test connect_timeout=20"; }
login() { # role tokfile -> OUT, RC, T (ms)
  local s e; s=$(date +%s%N)
  OUT=$(oauth-client "$(ci "$1")" "$2" 2>/dev/null); RC=$?
  e=$(date +%s%N); T=$(( (e - s) / 1000000 ))
}
tok() { # name [mint args...]  -> $W/tok/name
  local n=$1; shift
  pgu /bin-h/oauthfake mint --dir $W/issuer --issuer $ISS --aud $AUD --out $W/tok/$n "$@"
}
reject() { # description, role, tokfile, expected log text
  mark; login "$2" "$3"
  check "$1: refused" '[ $RC -ne 0 ] && ! echo "$OUT" | grep -q CONNECTED'
  check "$1: log says '$4'" "newlog | grep -q -- '$4'"
}
start_pg() { pgu pg_ctl -D $PGD -l $W/pg.log -w -t 30 start >/dev/null; }
stop_pg() { pgu pg_ctl -D $PGD -m fast -w stop >/dev/null 2>&1; }
helper_start() {
  pgu sh -c "exec /bin-h/pg-connect-helper oauth-serve --oauth-issuer $ISS --oauth-audience $AUD --oauth-socket $SOCK --oauth-ca-file $W/issuer-ca.pem --log-level debug 2>>$W/helper.log" >/dev/null </dev/null &
  HELPER=$!
  for i in $(seq 50); do [ -S $SOCK ] && break; sleep 0.1; done
}
helper_stop() { pkill -TERM -u postgres -f 'pg-connect-helper oauth-serve' 2>/dev/null; for i in $(seq 30); do pgrep -u postgres -f 'pg-connect-helper oauth-serve' >/dev/null || return 0; sleep 0.1; done; return 1; }
write_conf() { # preload|nopreload [extra lines]
  local mode=$1; shift
  cat > $PGD/postgresql.conf <<EOF
listen_addresses = '127.0.0.1'
port = 5432
ssl = on
ssl_cert_file = '$W/server.crt'
ssl_key_file = '$W/server.key'
oauth_validator_libraries = 'pg_connect_oauth'
log_connections = on
log_min_messages = log
$( [ "$mode" = preload ] && echo "shared_preload_libraries = 'pg_connect'" )
$(printf '%s\n' "$@")
EOF
}
unmapped_hba() {
  cat > $PGD/pg_hba.conf <<EOF
local all all trust
hostssl all all 127.0.0.1/32 oauth issuer="$ISS" scope="openid email" validator=pg_connect_oauth map=datum
host all all 0.0.0.0/0 reject
EOF
  cat > $PGD/pg_ident.conf <<EOF
datum alice@example.test alice
datum bob@example.test bob
datum "zeë&co😀@example.test" zoe
EOF
}

section "setup: build pg_connect + pg_connect_oauth, client, certs, issuer, cluster"
rm -rf /build && mkdir /build && cp -r $R/Makefile $R/pg_connect.control $R/src $R/sql /build/
( cd /build && make -s -j1 with_llvm=no 2>$W/build.err >/dev/null && make -s with_llvm=no install >/dev/null 2>>$W/build.err )
check "pg_connect and pg_connect_oauth built (no compiler warnings)" '[ -f $(pg_config --pkglibdir)/pg_connect_oauth.so ] && ! grep -qi warning $W/build.err'
gcc -O2 -Wall -Wextra -Werror -o /usr/local/bin/oauth-client $R/test/oauth/client.c -I$(pg_config --includedir) -lpq
check "libpq test client built ($(PQ=$(ls /usr/lib/x86_64-linux-gnu/libpq.so.5.* | head -1); basename $PQ))" '[ -x /usr/local/bin/oauth-client ]'
install -d -o postgres -g postgres $W/issuer $W/tok /pgdata
cd $W && openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=oauth test CA" -keyout ca.key -out pgca.crt 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.test" -keyout server.key -out server.csr 2>/dev/null
printf "subjectAltName=DNS:db.test\nextendedKeyUsage=serverAuth\n" > ext.cnf
openssl x509 -req -in server.csr -CA pgca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out server.crt 2>/dev/null
chown postgres:postgres server.key server.crt; chmod 600 server.key; chmod 644 pgca.crt
pgu initdb -D $PGD -A trust >/dev/null
unmapped_hba; chown postgres:postgres $PGD/pg_hba.conf $PGD/pg_ident.conf
pgu sh -c "exec /bin-h/oauthfake serve --listen 127.0.0.1:8443 --issuer $ISS --dir $W/issuer --ca-out $W/issuer-ca.pem --cache-control max-age=3600 >$W/issuer.log 2>&1" </dev/null &
for i in $(seq 50); do [ -s $W/issuer-ca.pem ] && break; sleep 0.1; done
pgu /bin-h/oauthfake newkey --dir $W/issuer --kid rs1 --alg RS256
pgu /bin-h/oauthfake newkey --dir $W/issuer --kid es1 --alg ES256
check "fake issuer is up with an RS256 and an ES256 key" 'curl -s --cacert $W/issuer-ca.pem $ISS/oauth/v2/keys 2>/dev/null | grep -q es1 || python3 -I - <<PY
import ssl,urllib.request,sys
c=ssl.create_default_context(cafile="$W/issuer-ca.pem")
sys.exit(0 if b"es1" in urllib.request.urlopen("$ISS/oauth/v2/keys",context=c).read() else 1)
PY'
write_conf preload "pg_connect.oauth_issuer = '$ISS'" "pg_connect.oauth_audience = '$AUD'" "pg_connect.oauth_ca_file = '$W/issuer-ca.pem'"
start_pg
pgu psql -X -q -d postgres -c "create role alice login" -c "create role bob login" -c "create role carol login" -c "create role zoe login"
helper_start
check "helper oauth-serve listens on \$PGDATA/pg_connect_oauth.sock, mode 0600, owned by postgres" '[ "$(stat -c "%a %U" $SOCK)" = "600 postgres" ]'

section "1. accept paths (through pg_ident)"
tok alice-rs --key rs1 --claims '{"email":"alice@example.test"}'
tok bob-es --key es1 --claims '{"email":"bob@example.test"}'
mark; login alice $W/tok/alice-rs
echo "  $OUT  (${T} ms)"
check "RS256 token for alice@example.test: connected as role alice, method oauth, TLS" 'echo "$OUT" | grep -q "CONNECTED role=alice system_user=oauth:alice@example.test tls=TLSv1"'
login bob $W/tok/bob-es
check "ES256 token for bob@example.test: connected as role bob" 'echo "$OUT" | grep -q "CONNECTED role=bob system_user=oauth:bob@example.test"'
tok aud-str --key rs1 --claims '{"email":"alice@example.test","aud":"'$AUD'"}'
login alice $W/tok/aud-str
check "aud as a plain string accepted" 'echo "$OUT" | grep -q "CONNECTED role=alice"'
check "helper log has accepts with a jti hash and no token" 'grep -q "oauth: accepted\" jti=" $W/helper.log'

section "2. mapping: the validator said yes, pg_ident decides"
mark; login carol $W/tok/alice-rs
check "alice's token cannot become role carol (no map entry): refused" '[ $RC -ne 0 ]'
check "PG log: authenticated name does not match requested role" 'newlog | grep -q "alice@example.test.*do not match\|do not match.*alice@example.test\|no match in usermap"'
login postgres $W/tok/alice-rs
check "alice's token cannot become the superuser postgres: refused" '[ $RC -ne 0 ]'
tok carol-id --key rs1 --claims '{"email":"carol@example.test"}'
login carol $W/tok/carol-id
check "valid token whose identity has no map entry at all: refused" '[ $RC -ne 0 ]'

section "3. every reject path (the helper decides; PG logs the reason)"
tok bad-sig --key rs1 --tamper
reject "tampered signature (RS256)" alice $W/tok/bad-sig "reason=bad_signature"
tok bad-sig-es --key es1 --tamper
reject "tampered signature (ES256)" bob $W/tok/bad-sig-es "reason=bad_signature"
tok alg-none --key rs1 --alg none
reject "alg none" alice $W/tok/alg-none "reason=unsupported_alg"
tok hs256 --key rs1 --alg HS256 --hmac-public-key
reject "HS256 signed with the RSA public key" alice $W/tok/hs256 "reason=unsupported_alg"
tok wrong-iss --key rs1 --claims '{"iss":"https://evil.example"}'
reject "wrong issuer" alice $W/tok/wrong-iss "reason=issuer_mismatch"
tok wrong-aud --key rs1 --claims '{"aud":["datumctl-client-id","other"]}'
reject "wrong audience (a datumctl-style client id)" alice $W/tok/wrong-aud "reason=audience_mismatch"
tok expired --key rs1 --claims '{"exp":1700000000,"nbf":1699990000,"iat":1699990000}'
reject "expired" alice $W/tok/expired "reason=expired"
tok future --key rs1 --claims "{\"nbf\":$(( $(date +%s) + 3600 ))}"
reject "nbf in the future" alice $W/tok/future "reason=not_yet_valid"
tok no-email --key rs1 --claims '{"email":null}'
reject "missing identity claim" alice $W/tok/no-email "reason=missing_identity_claim"
tok unknown-kid --key rs1 --kid nope
reject "unknown kid" alice $W/tok/unknown-kid "reason=unknown_kid"
tok kid-mismatch --key rs1 --kid es1
reject "RS256 token naming the EC key's kid" alice $W/tok/kid-mismatch "reason=key_alg_mismatch"
python3 -I -c "print('a'*20000)" > $W/tok/huge
reject "20 KB token" alice $W/tok/huge "too large"
printf 'not.a.jwt\n' > $W/tok/junk
reject "junk token" alice $W/tok/junk "reason=malformed_token"
login alice $W/tok/alice-rs
check "the helper survived all of the above and still accepts a good token" 'echo "$OUT" | grep -q "CONNECTED role=alice"'

section "4. helper not running: fails closed, fast"
helper_stop
check "helper stopped and its socket file removed" '[ ! -e $SOCK ]'
mark; login alice $W/tok/alice-rs
echo "  socket missing: ${T} ms"
check "socket missing: refused" '[ $RC -ne 0 ]'
check "socket missing: refused in under 1000 ms (timeout is 2000)" '[ $T -lt 1000 ]'
check "socket missing: LOG line names the failure" 'newlog | grep -q "pg_connect_oauth: the helper is unreachable at .*No such file or directory (failing closed)"'
pgu sh -c "python3 -I -c \"import socket;s=socket.socket(socket.AF_UNIX);s.bind('$SOCK')\""   # a socket file nobody listens on
mark; login alice $W/tok/alice-rs
echo "  stale socket file: ${T} ms"
check "stale socket (connection refused): refused in under 1000 ms" '[ $RC -ne 0 ] && [ $T -lt 1000 ] && newlog | grep -q "Connection refused (failing closed)"'
rm -f $SOCK

section "5. helper that accepts and never answers: the deadline holds (oauth_timeout_ms = 2000)"
stub() { # mode [authn]; the stub runs as postgres and owns the socket
  pgu sh -c "exec /bin-h/oauthfake stub --socket $SOCK --mode $1 ${2:+--authn '$2'} >>$W/stub.log 2>&1" </dev/null &
  STUB=$!
  for i in $(seq 50); do [ -S $SOCK ] && break; sleep 0.1; done
}
stub_stop() { pkill -TERM -u postgres -f 'oauthfake stub' 2>/dev/null; sleep 0.3; rm -f $SOCK; }
timed_reject() { # description mode expected-log-regex
  stub "$2"; mark; login alice $W/tok/alice-rs
  echo "  $1: ${T} ms"
  check "$1: refused" '[ $RC -ne 0 ]'
  check "$1: within the deadline plus margin (1900..3500 ms for a stalled helper)" '[ $T -ge 1900 ] && [ $T -le 3500 ]'
  check "$1: LOG line says why" "newlog | grep -q -- '$3'"
  stub_stop
}
timed_reject "helper accepts, never answers" blackhole "did not answer within 2000 ms (failing closed)"
timed_reject "helper answers half a line, then stalls" partial "did not answer within 2000 ms (failing closed)"
timed_reject "helper drips bytes forever (one every 100 ms)" drip "did not answer within 2000 ms (failing closed)"
fast_reject() { # description mode expected-log
  stub "$2"; mark; login alice $W/tok/alice-rs
  echo "  $1: ${T} ms"
  check "$1: refused quickly" '[ $RC -ne 0 ] && [ $T -lt 1500 ]'
  check "$1: LOG line says why" "newlog | grep -q -- '$3'"
  stub_stop
}
fast_reject "reply is not JSON" garbage "reply is malformed (failing closed)"
fast_reject "reply is truncated JSON" nojson "reply is malformed (failing closed)"
fast_reject "ok:true without authn_id" noauthn "reply is malformed (failing closed)"
fast_reject "reply longer than 4096 bytes, no newline" bigline "longer than 4096 bytes (failing closed)"

section "6. the validator trusts only a helper running as the server's user, and decodes JSON escapes"
stub okesc
mark; login zoe $W/tok/alice-rs
echo "  $OUT"
check "reply with \\u00eb \\u0026 and a surrogate pair decodes to the exact UTF-8 identity (mapped to role zoe)" 'echo "$OUT" | grep -q "CONNECTED role=zoe system_user=oauth:zeë&co😀@example.test"'
stub_stop
python3 -I - >/dev/null 2>&1 <<PY &
import os, socket, time
p = "$SOCK"
try: os.unlink(p)
except FileNotFoundError: pass
s = socket.socket(socket.AF_UNIX); s.bind(p); os.chmod(p, 0o666); s.listen(4)
c, _ = s.accept(); data = c.recv(65536)
open("$W/rootstub.got", "wb").write(data)
c.sendall(b'{"v":1,"ok":true,"authn_id":"alice@example.test"}\n'); time.sleep(1)
PY
for i in $(seq 50); do [ -S $SOCK ] && break; sleep 0.1; done
mark; login alice $W/tok/alice-rs
check "a socket owned by root (uid 0, mode 0666) is refused before any token is sent" '[ $RC -ne 0 ] && newlog | grep -q "is not owned by the server.s user; refusing to send a token"'
check "the root-owned stub received no token" '[ ! -s $W/rootstub.got ]'
wait %python3 2>/dev/null; pkill -f rootstub 2>/dev/null; rm -f $SOCK

section "7. recovery: helper restarts, logins work again"
helper_start
login alice $W/tok/alice-rs
check "after the real helper is back, alice connects" 'echo "$OUT" | grep -q "CONNECTED role=alice"'

section "8. settings: visible to backends with and without pg_connect preloaded"
for kv in oauth_socket oauth_timeout_ms oauth_issuer; do
  check "SHOW pg_connect.$kv works for the superuser (preloaded)" 'pgu psql -X -qAt -c "show pg_connect.$kv" >/dev/null'
done
pgu psql -X -q -c "create role plain login"
check "pg_connect.oauth_audience is superuser-only (an ordinary role is denied)" 'pgu psql -X -qAt -U plain -d postgres -c "show pg_connect.oauth_audience" 2>&1 | grep -q "permission denied"'
stop_pg
write_conf nopreload "pg_connect.oauth_socket = '$SOCK'" "pg_connect.oauth_timeout_ms = '2s'"
start_pg
login alice $W/tok/alice-rs
check "without pg_connect preloaded (placeholders only), the validator reads the same settings" 'echo "$OUT" | grep -q "CONNECTED role=alice"'
stop_pg
write_conf nopreload "pg_connect.oauth_socket = '$SOCK'" "pg_connect.oauth_timeout_ms = 'soon'"
start_pg; mark
login alice $W/tok/alice-rs
check "invalid oauth_timeout_ms (placeholder mode): fails closed with a LOG line" '[ $RC -ne 0 ] && newlog | grep -q "pg_connect.oauth_timeout_ms is invalid"'
stop_pg
write_conf nopreload
start_pg; mark
login alice $W/tok/alice-rs
check "no settings at all: default socket is \$PGDATA/pg_connect_oauth.sock (the helper's)" 'echo "$OUT" | grep -q "CONNECTED role=alice"'
stop_pg

section "9. no token in any log"
leaks=0
for f in $W/tok/*; do
  sig=$(cut -d. -f3 "$f" | tr -d '\n'); mid=$(cut -d. -f2 "$f" | tr -d '\n')
  for needle in "$sig" "$mid"; do
    [ ${#needle} -ge 16 ] || continue
    grep -qF -- "$needle" $W/pg.log $W/helper.log $W/issuer.log $W/stub.log 2>/dev/null && { echo "LEAK of a token part from $f"; leaks=$((leaks+1)); }
  done
done
check "no token signature or payload appears in the PostgreSQL, helper, issuer or stub logs ($(ls $W/tok | wc -l) tokens)" '[ $leaks = 0 ]'
check "helper log shows reasons only (no 'eyJ' JWT prefix anywhere)" '! grep -q "eyJ" $W/helper.log $W/pg.log'

stop_pg; helper_stop; pkill -u postgres -f oauthfake 2>/dev/null
echo; echo "RESULT pass=$passes fail=$fails"
[ $fails = 0 ]
